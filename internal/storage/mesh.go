package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/drive"
)

const PrimaryLocationID = "primary"

// LocationSummary is the safe public summary of a storage location returned to the UI.
type LocationSummary struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	RootFolder  string            `json:"rootFolder"`
	Connected   bool              `json:"connected"`
	Configured  bool              `json:"configured"`
	RedirectURI string            `json:"redirectUri,omitempty"`
	MaxBytes    int64             `json:"maxBytes,omitempty"`
	About       *drive.DriveAbout `json:"about,omitempty"`
}

// Mesh manages all connected cloud storage providers as a unified encrypted storage mesh.
type Mesh struct {
	store     *config.Store
	primaryGD *drive.Client

	mu        sync.RWMutex
	providers map[string]Provider
	order     []string
}

// NewMesh initializes the storage mesh, preserving the existing primary Google Drive client
// for 100% backwards compatibility with existing deployments.
func NewMesh(store *config.Store, primaryGD *drive.Client) *Mesh {
	m := &Mesh{
		store:     store,
		primaryGD: primaryGD,
		providers: make(map[string]Provider),
	}
	m.Reload()
	return m
}

// Reload rebuilds provider instances from persisted config.
func (m *Mesh) Reload() {
	st := m.store.Get()
	m.mu.Lock()
	defer m.mu.Unlock()

	next := make(map[string]Provider)
	var order []string

	// Primary Google Drive location is always registered as "primary"
	rootName := st.DriveRootFolderName
	if rootName == "" {
		rootName = "VaultDrive"
	}
	next[PrimaryLocationID] = &gdriveAdapter{
		id:     PrimaryLocationID,
		name:   "Google Drive (" + rootName + ")",
		client: m.primaryGD,
	}
	order = append(order, PrimaryLocationID)

	for _, loc := range st.Locations {
		if loc.ID == "" || loc.ID == PrimaryLocationID {
			continue
		}
		// Reuse existing provider instance if present to preserve caches
		if existing, ok := m.providers[loc.ID]; ok && existing.Kind() == loc.Kind {
			next[loc.ID] = existing
			order = append(order, loc.ID)
			continue
		}
		if p := m.buildProvider(loc); p != nil {
			next[loc.ID] = p
			order = append(order, loc.ID)
		}
	}

	m.providers = next
	m.order = order
}

func (m *Mesh) buildProvider(loc config.LocationConfig) Provider {
	switch loc.Kind {
	case "onedrive":
		return NewOneDriveProvider(m.store, loc.ID)
	case "dropbox":
		return NewDropboxProvider(m.store, loc.ID)
	case "s3":
		return NewS3Provider(m.store, loc.ID)
	case "webdav":
		return NewWebDAVProvider(m.store, loc.ID)
	case "gdrive":
		return NewSecondaryGDriveProvider(m.store, loc.ID)
	default:
		return nil
	}
}

// Primary returns the default primary provider.
func (m *Mesh) Primary() Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.providers[PrimaryLocationID]
}

// Get returns a provider by location ID (empty or "primary" returns the primary provider).
func (m *Mesh) Get(id string) (Provider, bool) {
	if id == "" {
		id = PrimaryLocationID
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.providers[id]
	return p, ok
}

// All returns all registered providers in display order.
func (m *Mesh) All() []Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Provider, 0, len(m.order))
	for _, id := range m.order {
		if p, ok := m.providers[id]; ok {
			out = append(out, p)
		}
	}
	return out
}

// Connected returns only currently connected providers.
func (m *Mesh) Connected() []Provider {
	all := m.All()
	out := make([]Provider, 0, len(all))
	for _, p := range all {
		if p.IsConnected() {
			out = append(out, p)
		}
	}
	return out
}

// Summaries returns UI-ready metadata and pooled storage quota across all locations.
func (m *Mesh) Summaries(ctx context.Context) ([]LocationSummary, int64, int64) {
	baseURL := strings.TrimRight(m.store.Env().BaseURL, "/")
	st := m.store.Get()
	locByID := make(map[string]config.LocationConfig, len(st.Locations))
	for _, l := range st.Locations {
		locByID[l.ID] = l
	}

	all := m.All()
	summaries := make([]LocationSummary, len(all))
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		totalUsage int64
		totalLimit int64
	)

	for i, p := range all {
		wg.Add(1)
		go func(idx int, prov Provider) {
			defer wg.Done()
			sum := LocationSummary{
				ID:        prov.ID(),
				Name:      prov.Name(),
				Kind:      prov.Kind(),
				Connected: prov.IsConnected(),
			}
			if prov.ID() == PrimaryLocationID {
				cid, csec := m.store.GoogleCredentials()
				sum.Configured = cid != "" && csec != ""
				sum.RootFolder = st.DriveRootFolderName
				sum.RedirectURI = baseURL + "/api/auth/google/callback"
			} else if cfg, ok := locByID[prov.ID()]; ok {
				sum.RootFolder = cfg.RootFolder
				sum.MaxBytes = cfg.MaxBytes
				switch cfg.Kind {
				case "onedrive", "dropbox", "gdrive":
					cid, csec := cfg.ClientID, cfg.ClientSecret
					if cid == "" || csec == "" {
						cid, csec = m.store.ProviderOAuthCredentials(cfg.Kind)
					}
					sum.Configured = cid != "" && csec != ""
					if cfg.Kind == "gdrive" {
						sum.RedirectURI = baseURL + "/api/auth/google/callback"
					} else {
						sum.RedirectURI = baseURL + "/api/oauth/" + cfg.Kind + "/callback"
					}
				case "s3":
					sum.Configured = cfg.Endpoint != "" && cfg.Bucket != "" && cfg.AccessKey != "" && cfg.SecretKey != ""
				case "webdav":
					sum.Configured = cfg.Endpoint != "" && cfg.Username != ""
				}
			}
			if prov.IsConnected() {
				if about, err := prov.About(ctx); err == nil && about != nil {
					if sum.MaxBytes > 0 && (about.StorageLimit == 0 || sum.MaxBytes < about.StorageLimit) {
						about.StorageLimit = sum.MaxBytes
					}
					sum.About = about
					mu.Lock()
					totalUsage += about.StorageUsage
					totalLimit += about.StorageLimit
					mu.Unlock()
				}
			}
			summaries[idx] = sum
		}(i, p)
	}
	wg.Wait()
	return summaries, totalUsage, totalLimit
}

// AddLocation persists a new storage location and registers it in the mesh.
func (m *Mesh) AddLocation(loc config.LocationConfig) (config.LocationConfig, error) {
	loc.Kind = strings.ToLower(strings.TrimSpace(loc.Kind))
	loc.Name = strings.TrimSpace(loc.Name)
	loc.RootFolder = strings.TrimSpace(loc.RootFolder)
	if loc.RootFolder == "" {
		loc.RootFolder = "VaultDrive"
	}
	switch loc.Kind {
	case "gdrive", "onedrive", "dropbox", "s3", "webdav":
	default:
		return loc, fmt.Errorf("unsupported provider kind %q", loc.Kind)
	}
	if loc.Name == "" {
		loc.Name = strings.ToUpper(loc.Kind) + " (" + loc.RootFolder + ")"
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	loc.ID = loc.Kind + "-" + hex.EncodeToString(b)

	if err := m.store.Update(func(st *config.PersistedState) {
		// Save reusable OAuth app credentials per provider kind so future accounts are 1-click!
		if (loc.Kind == "onedrive" || loc.Kind == "dropbox") && loc.ClientID != "" && loc.ClientSecret != "" {
			if st.ProviderOAuth == nil {
				st.ProviderOAuth = make(map[string]config.OAuthAppCreds)
			}
			st.ProviderOAuth[loc.Kind] = config.OAuthAppCreds{
				ClientID:     loc.ClientID,
				ClientSecret: loc.ClientSecret,
			}
		}
		st.Locations = append(st.Locations, loc)
	}); err != nil {
		return loc, err
	}
	m.Reload()
	return loc, nil
}

// RemoveLocation deletes a non-primary location from the mesh config (remote files remain untouched).
func (m *Mesh) RemoveLocation(id string) error {
	if id == "" || id == PrimaryLocationID {
		return errors.New("cannot remove the primary location")
	}
	if err := m.store.Update(func(st *config.PersistedState) {
		next := make([]config.LocationConfig, 0, len(st.Locations))
		for _, l := range st.Locations {
			if l.ID != id {
				next = append(next, l)
			}
		}
		st.Locations = next
	}); err != nil {
		return err
	}
	m.Reload()
	return nil
}

// CopyBetween streams an already-encrypted file or folder directly from srcLoc to dstLoc
// without decrypting or touching disk! If deleteSource is true, trashes the source after copy.
func (m *Mesh) CopyBetween(ctx context.Context, srcLocID, srcFileID, dstLocID, dstFolderID string, deleteSource bool) error {
	src, ok := m.Get(srcLocID)
	if !ok || !src.IsConnected() {
		return errors.New("source storage location is not connected")
	}
	dst, ok := m.Get(dstLocID)
	if !ok || !dst.IsConnected() {
		return errors.New("destination storage location is not connected")
	}
	if dstFolderID == "" || dstFolderID == "root" {
		rootID, err := dst.EnsureRootFolder(ctx)
		if err != nil {
			return err
		}
		dstFolderID = rootID
	}

	var copyRec func(fID, targetParent string) error
	copyRec = func(fID, targetParent string) error {
		meta, err := src.GetFile(ctx, fID)
		if err != nil {
			return err
		}
		if meta.IsFolder() {
			existing, err := dst.FindChildByName(ctx, targetParent, meta.Name, true)
			if err != nil {
				return err
			}
			var nextParent string
			if existing != nil {
				nextParent = existing.ID
			} else {
				created, err := dst.CreateFolder(ctx, targetParent, meta.Name)
				if err != nil {
					return err
				}
				nextParent = created.ID
			}
			children, err := src.ListChildren(ctx, meta.ID)
			if err != nil {
				return err
			}
			for _, ch := range children {
				if err := copyRec(ch.ID, nextParent); err != nil {
					return err
				}
			}
			return nil
		}

		// Enforce destination hard storage cap before transferring any bytes
		if err := m.CheckQuota(ctx, dstLocID, meta.Size); err != nil {
			return err
		}

		// Stream raw rclone-crypt ciphertext directly from source provider -> destination provider
		rc, err := src.DownloadRange(ctx, meta.ID, 0, -1)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()

		_, err = dst.UploadFile(ctx, targetParent, meta.Name, rc, meta.Size)
		return err
	}

	if err := copyRec(srcFileID, dstFolderID); err != nil {
		return err
	}
	if deleteSource {
		_ = src.Trash(ctx, srcFileID)
	}
	return nil
}

// CheckQuota verifies that writing incomingEncBytes to locID will not exceed
// either the user-configured MaxBytes cap or the provider's own storage limit.
func (m *Mesh) CheckQuota(ctx context.Context, locID string, incomingEncBytes int64) error {
	if incomingEncBytes <= 0 {
		return nil
	}
	prov, ok := m.Get(locID)
	if !ok {
		return nil
	}
	var capBytes int64
	if locID != "" && locID != PrimaryLocationID {
		for _, l := range m.store.Get().Locations {
			if l.ID == locID {
				capBytes = l.MaxBytes
				break
			}
		}
	}
	about, err := prov.About(ctx)
	if err != nil || about == nil {
		// If a hard cap is configured but we cannot verify usage, fail closed if upload alone exceeds cap.
		if capBytes > 0 && incomingEncBytes > capBytes {
			return fmt.Errorf("storage cap reached for %s: upload (%s) exceeds hard limit (%s)", prov.Name(), fmtBytes(incomingEncBytes), fmtBytes(capBytes))
		}
		return nil
	}
	limit := about.StorageLimit
	if capBytes > 0 && (limit == 0 || capBytes < limit) {
		limit = capBytes
	}
	if limit > 0 && about.StorageUsage+incomingEncBytes > limit {
		return fmt.Errorf("storage cap reached for %s: %s used + %s upload exceeds %s hard limit (blocked to prevent overage)",
			prov.Name(), fmtBytes(about.StorageUsage), fmtBytes(incomingEncBytes), fmtBytes(limit))
	}
	return nil
}

func fmtBytes(b int64) string {
	const (
		kb = 1000
		mb = 1000 * kb
		gb = 1000 * mb
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// gdriveAdapter adapts the existing primary *drive.Client to storage.Provider.
type gdriveAdapter struct {
	id     string
	name   string
	client *drive.Client
}

func (g *gdriveAdapter) ID() string                           { return g.id }
func (g *gdriveAdapter) Name() string                         { return g.name }
func (g *gdriveAdapter) Kind() string                         { return "gdrive" }
func (g *gdriveAdapter) IsConnected() bool                    { return g.client.IsConnected() }
func (g *gdriveAdapter) AuthURL(state string) (string, error) { return g.client.AuthURL(state) }
func (g *gdriveAdapter) ExchangeCode(ctx context.Context, c string) error {
	return g.client.ExchangeCode(ctx, c)
}
func (g *gdriveAdapter) Disconnect() error { return g.client.Disconnect() }
func (g *gdriveAdapter) About(ctx context.Context) (*drive.DriveAbout, error) {
	return g.client.About(ctx)
}
func (g *gdriveAdapter) EnsureRootFolder(ctx context.Context) (string, error) {
	return g.client.EnsureRootFolder(ctx)
}
func (g *gdriveAdapter) GetFile(ctx context.Context, id string) (*drive.DriveFile, error) {
	return g.client.GetFile(ctx, id)
}
func (g *gdriveAdapter) ListChildren(ctx context.Context, p string) ([]drive.DriveFile, error) {
	return g.client.ListChildren(ctx, p)
}
func (g *gdriveAdapter) FindChildByName(ctx context.Context, p, n string, f bool) (*drive.DriveFile, error) {
	return g.client.FindChildByName(ctx, p, n, f)
}
func (g *gdriveAdapter) CreateFolder(ctx context.Context, p, n string) (*drive.DriveFile, error) {
	return g.client.CreateFolder(ctx, p, n)
}
func (g *gdriveAdapter) UploadFile(ctx context.Context, p, n string, r io.Reader, sz int64) (*drive.DriveFile, error) {
	return g.client.UploadFile(ctx, p, n, r, sz)
}
func (g *gdriveAdapter) UpdateFileContent(ctx context.Context, id string, r io.Reader) (*drive.DriveFile, error) {
	return g.client.UpdateFileContent(ctx, id, r)
}
func (g *gdriveAdapter) DownloadRange(ctx context.Context, id string, s, e int64) (io.ReadCloser, error) {
	return g.client.DownloadRange(ctx, id, s, e)
}
func (g *gdriveAdapter) GetFileNonce(ctx context.Context, id string) ([24]byte, error) {
	return g.client.GetFileNonce(ctx, id)
}
func (g *gdriveAdapter) Rename(ctx context.Context, id, n string) error {
	return g.client.Rename(ctx, id, n)
}
func (g *gdriveAdapter) Move(ctx context.Context, id, np string) error {
	return g.client.Move(ctx, id, np)
}
func (g *gdriveAdapter) Trash(ctx context.Context, id string) error { return g.client.Trash(ctx, id) }
func (g *gdriveAdapter) Restore(ctx context.Context, id string) error {
	return g.client.Restore(ctx, id)
}
func (g *gdriveAdapter) DeletePermanent(ctx context.Context, id string) error {
	return g.client.DeletePermanent(ctx, id)
}
func (g *gdriveAdapter) ListTrashed(ctx context.Context) ([]drive.DriveFile, error) {
	return g.client.ListTrashed(ctx)
}
func (g *gdriveAdapter) WalkVaultRecursive(ctx context.Context, r string, m int) ([]drive.VaultWalkEntry, int, error) {
	return g.client.WalkVaultRecursive(ctx, r, m)
}
func (g *gdriveAdapter) InvalidateWalkCache() { g.client.InvalidateWalkCache() }
