package storage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"golang.org/x/oauth2"
)

type locBase struct {
	store *config.Store
	locID string

	mu          sync.RWMutex
	headerCache map[string][crypt.FileNonceSize]byte
	walkCache   map[string]cachedWalkEntry
}

type cachedWalkEntry struct {
	entries     []drive.VaultWalkEntry
	folderCount int
	expires     time.Time
}

func newLocBase(store *config.Store, locID string) locBase {
	return locBase{
		store:       store,
		locID:       locID,
		headerCache: make(map[string][crypt.FileNonceSize]byte),
		walkCache:   make(map[string]cachedWalkEntry),
	}
}

func (b *locBase) getCfg() (config.LocationConfig, bool) {
	for _, l := range b.store.Get().Locations {
		if l.ID == b.locID {
			return l, true
		}
	}
	return config.LocationConfig{}, false
}

func (b *locBase) updateCfg(fn func(*config.LocationConfig)) error {
	return b.store.Update(func(st *config.PersistedState) {
		for i := range st.Locations {
			if st.Locations[i].ID == b.locID {
				fn(&st.Locations[i])
				return
			}
		}
	})
}

func (b *locBase) ID() string { return b.locID }

func (b *locBase) Name() string {
	if cfg, ok := b.getCfg(); ok && cfg.Name != "" {
		return cfg.Name
	}
	return b.locID
}

func (b *locBase) fixedRedirectURI(kind string) string {
	base := strings.TrimRight(b.store.Env().BaseURL, "/")
	if kind == "gdrive" {
		return base + "/api/auth/google/callback"
	}
	return base + "/api/oauth/" + kind + "/callback"
}

func (b *locBase) InvalidateWalkCache() {
	b.mu.Lock()
	b.walkCache = make(map[string]cachedWalkEntry)
	b.mu.Unlock()
}

func (b *locBase) clearCaches() {
	b.mu.Lock()
	b.headerCache = make(map[string][crypt.FileNonceSize]byte)
	b.walkCache = make(map[string]cachedWalkEntry)
	b.mu.Unlock()
}

func (b *locBase) getNonce(ctx context.Context, fileID string, dl func(context.Context, string, int64, int64) (io.ReadCloser, error)) ([crypt.FileNonceSize]byte, error) {
	b.mu.RLock()
	if n, ok := b.headerCache[fileID]; ok {
		b.mu.RUnlock()
		return n, nil
	}
	b.mu.RUnlock()

	rc, err := dl(ctx, fileID, 0, crypt.FileHeaderSize-1)
	if err != nil {
		return [crypt.FileNonceSize]byte{}, err
	}
	defer func() { _ = rc.Close() }()

	hdr := make([]byte, crypt.FileHeaderSize)
	if _, err := io.ReadFull(rc, hdr); err != nil {
		return [crypt.FileNonceSize]byte{}, fmt.Errorf("read crypt header: %w", err)
	}
	nonce, err := crypt.ParseHeader(hdr)
	if err != nil {
		return [crypt.FileNonceSize]byte{}, err
	}

	b.mu.Lock()
	if len(b.headerCache) > 2000 {
		b.headerCache = make(map[string][crypt.FileNonceSize]byte)
	}
	b.headerCache[fileID] = nonce
	b.mu.Unlock()
	return nonce, nil
}

func (b *locBase) walkParallel(
	ctx context.Context,
	rootID string,
	maxFiles int,
	listFn func(context.Context, string) ([]drive.DriveFile, error),
) ([]drive.VaultWalkEntry, int, error) {
	if maxFiles <= 0 {
		maxFiles = 5000
	}
	b.mu.RLock()
	if cw, ok := b.walkCache[rootID]; ok && time.Now().Before(cw.expires) {
		entries := cw.entries
		if len(entries) > maxFiles {
			entries = entries[:maxFiles]
		}
		fc := cw.folderCount
		b.mu.RUnlock()
		return entries, fc, nil
	}
	b.mu.RUnlock()

	type task struct {
		id   string
		path []string
	}
	var (
		mu          sync.Mutex
		result      []drive.VaultWalkEntry
		folderCount int
		visited     = map[string]bool{rootID: true}
		firstErr    error
	)
	level := []task{{id: rootID}}
	sem := make(chan struct{}, 6)

	for len(level) > 0 {
		var next []task
		var wg sync.WaitGroup
		for _, t := range level {
			mu.Lock()
			over := len(result) >= maxFiles
			mu.Unlock()
			if over || ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(cur task) {
				defer wg.Done()
				defer func() { <-sem }()
				children, err := listFn(ctx, cur.id)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					return
				}
				for _, ch := range children {
					if ch.IsFolder() {
						if !visited[ch.ID] {
							visited[ch.ID] = true
							folderCount++
							np := make([]string, len(cur.path)+1)
							copy(np, cur.path)
							np[len(cur.path)] = ch.Name
							next = append(next, task{id: ch.ID, path: np})
						}
					} else if len(result) < maxFiles {
						result = append(result, drive.VaultWalkEntry{File: ch, EncParentNames: cur.path})
					}
				}
			}(t)
		}
		wg.Wait()
		if firstErr != nil {
			return result, folderCount, firstErr
		}
		level = next
	}

	b.mu.Lock()
	b.walkCache[rootID] = cachedWalkEntry{entries: result, folderCount: folderCount, expires: time.Now().Add(3 * time.Minute)}
	b.mu.Unlock()
	return result, folderCount, nil
}

type locTokenSource struct {
	mu   sync.Mutex
	base oauth2.TokenSource
	lb   *locBase
	last string
}

func (ts *locTokenSource) Token() (*oauth2.Token, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tok, err := ts.base.Token()
	if err != nil {
		return nil, err
	}
	if tok.AccessToken != ts.last {
		ts.last = tok.AccessToken
		_ = ts.lb.updateCfg(func(l *config.LocationConfig) { l.OAuthToken = tok })
	}
	return tok, nil
}

func checkHTTP(provider string, resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return fmt.Errorf("%s API %d: %s", provider, resp.StatusCode, strings.TrimSpace(string(body)))
}
