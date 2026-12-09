package api

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/crypt"
)

var sharePageTmpl = template.Must(template.New("share").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>{{.Name}} — VaultDrive Share</title>
  <style>
    body{margin:0;min-height:100vh;background:#0d1015;color:#f1f5f9;font-family:-apple-system,BlinkMacSystemFont,"Inter",sans-serif;display:flex;align-items:center;justify-content:center;padding:20px;box-sizing:border-box;}
    .card{width:100%;max-width:760px;background:#141922;border:1px solid #232c3b;border-radius:16px;padding:28px;box-shadow:0 16px 40px rgba(0,0,0,.5);text-align:center;}
    .tag{display:inline-block;font-size:11px;font-weight:700;color:#10b981;background:rgba(16,185,129,.14);padding:4px 10px;border-radius:999px;margin-bottom:12px;}
    h1{margin:0 0 8px;font-size:20px;word-break:break-word;}
    .meta{color:#94a3b8;font-size:13px;margin-bottom:20px;}
    .btn{display:inline-flex;align-items:center;gap:8px;background:#d9232e;color:#fff;text-decoration:none;font-weight:600;padding:12px 24px;border-radius:10px;font-size:14px;}
    .btn:hover{background:#ef333e;}
  </style>
</head>
<body>
  <div class="card">
    <div class="tag">🔒 VaultDrive Shared File</div>
    <h1>{{.Name}}</h1>
    <div class="meta">{{.SizeText}} · Expires {{.ExpiresText}}</div>
    {{if eq .Category "video"}}<video controls playsinline style="width:100%;max-height:65vh;border-radius:10px;background:#000;margin-bottom:18px;" src="{{.RawURL}}"></video>{{end}}
    {{if eq .Category "audio"}}<audio controls style="width:100%;margin-bottom:18px;" src="{{.RawURL}}"></audio>{{end}}
    {{if eq .Category "image"}}<img style="max-width:100%;max-height:65vh;border-radius:10px;margin-bottom:18px;" src="{{.RawURL}}" alt="{{.Name}}" />{{end}}
    <div><a class="btn" href="{{.DownloadURL}}" download>⬇️ Download File</a></div>
  </div>
</body>
</html>`))

const shareNotFoundHTML = `<!doctype html><html><body style="background:#0d1015;color:#f1f5f9;font-family:system-ui;display:flex;align-items:center;justify-content:center;height:100vh;margin:0;"><div style="text-align:center;max-width:420px;padding:32px;background:#141922;border:1px solid #232c3b;border-radius:14px;"><h2>🔗 Link Expired or Revoked</h2><p style="color:#94a3b8;">This VaultDrive share link is no longer available.</p></div></body></html>`

// ShareLink grants time-limited read-only access to a single decrypted file.
// No encryption keys are ever written to disk; shares work while the vault is unlocked.
type ShareLink struct {
	Token        string    `json:"token"`
	LocationID   string    `json:"locationId"`
	FileID       string    `json:"fileId"`
	Name         string    `json:"name"`
	Size         int64     `json:"size"`
	MimeType     string    `json:"mimeType"`
	Category     string    `json:"category"`
	CreatedAt    time.Time `json:"createdAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
	MaxDownloads int       `json:"maxDownloads"` // 0 = unlimited
	Downloads    int       `json:"downloads"`
	Plain        bool      `json:"plain,omitempty"`
}

type shareStore struct {
	mu    sync.RWMutex
	links map[string]*ShareLink
}

func newShareStore() *shareStore {
	return &shareStore{links: make(map[string]*ShareLink)}
}

func (st *shareStore) create(link *ShareLink) *ShareLink {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	link.Token = hex.EncodeToString(b)
	link.CreatedAt = time.Now().UTC()
	st.mu.Lock()
	st.links[link.Token] = link
	st.mu.Unlock()
	return link
}

func (st *shareStore) getValid(token string) (*ShareLink, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	l, ok := st.links[token]
	if !ok {
		return nil, false
	}
	if time.Now().After(l.ExpiresAt) {
		delete(st.links, token)
		return nil, false
	}
	if l.MaxDownloads > 0 && l.Downloads >= l.MaxDownloads {
		return nil, false
	}
	cp := *l
	return &cp, true
}

func (st *shareStore) recordDownload(token string) {
	st.mu.Lock()
	if l, ok := st.links[token]; ok {
		l.Downloads++
	}
	st.mu.Unlock()
}

func (st *shareStore) list() []ShareLink {
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]ShareLink, 0, len(st.links))
	for tok, l := range st.links {
		if now.After(l.ExpiresAt) {
			delete(st.links, tok)
			continue
		}
		out = append(out, *l)
	}
	return out
}

func (st *shareStore) revoke(token string) {
	st.mu.Lock()
	delete(st.links, token)
	st.mu.Unlock()
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	var body struct {
		FileID       string `json:"fileId"`
		LocationID   string `json:"locationId"`
		TTLHours     int    `json:"ttlHours"`
		MaxDownloads int    `json:"maxDownloads"`
		Plain        bool   `json:"plain"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.FileID) == "" {
		writeError(w, http.StatusBadRequest, "fileId is required")
		return
	}
	if body.LocationID != "" {
		if p, found := s.mesh.Get(body.LocationID); found && p.IsConnected() {
			prov = p
		}
	}
	if body.TTLHours <= 0 {
		body.TTLHours = 24
	}
	if body.TTLHours > 24*30 {
		body.TTLHours = 24 * 30
	}

	meta, err := prov.GetFile(r.Context(), body.FileID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if meta.IsFolder() {
		writeError(w, http.StatusBadRequest, "only individual files can be shared")
		return
	}
	plain := body.Plain || s.isPlainReq(r, prov.ID())
	if !plain {
		if _, nonceErr := prov.GetFileNonce(r.Context(), meta.ID); nonceErr != nil {
			plain = true
		}
	}
	plainName := meta.Name
	if !plain && c.NameMode() == crypt.NameModeStandard {
		if dec, err := c.DecryptSegment(meta.Name); err == nil {
			plainName = dec
		}
	}
	plainSize := meta.Size
	if !plain {
		if ps, err := crypt.DecryptedSize(meta.Size); err == nil {
			plainSize = ps
		} else {
			plain = true
		}
	}
	mimeType, cat := detectMimeAndCategory(plainName)

	link := s.shares.create(&ShareLink{
		LocationID:   prov.ID(),
		FileID:       meta.ID,
		Name:         plainName,
		Size:         plainSize,
		MimeType:     mimeType,
		Category:     cat,
		ExpiresAt:    time.Now().UTC().Add(time.Duration(body.TTLHours) * time.Hour),
		MaxDownloads: body.MaxDownloads,
		Plain:        plain,
	})
	baseURL := strings.TrimRight(s.store.Env().BaseURL, "/")
	writeJSON(w, http.StatusCreated, map[string]any{
		"share": link,
		"url":   baseURL + "/s/" + link.Token,
	})
}

func (s *Server) handleListShares(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	baseURL := strings.TrimRight(s.store.Env().BaseURL, "/")
	writeJSON(w, http.StatusOK, map[string]any{
		"baseUrl": baseURL,
		"shares":  s.shares.list(),
	})
}

func (s *Server) handleRevokeShare(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	s.shares.revoke(r.PathValue("token"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePublicSharePage serves a standalone MEGA-style download/preview page for /s/{token}.
func (s *Server) handlePublicSharePage(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	link, ok := s.shares.getValid(tok)
	if !ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(shareNotFoundHTML))
		return
	}

	rawURL := "/s/" + tok + "/raw"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = sharePageTmpl.Execute(w, struct {
		Name        string
		SizeText    string
		ExpiresText string
		Category    string
		RawURL      string
		DownloadURL string
	}{
		Name:        link.Name,
		SizeText:    humanSize(link.Size),
		ExpiresText: link.ExpiresAt.Format("Jan 2, 15:04 UTC"),
		Category:    link.Category,
		RawURL:      rawURL,
		DownloadURL: rawURL + "?download=1",
	})
}

// handlePublicShareStream streams/downloads the shared decrypted file with full HTTP 206 Range support.
func (s *Server) handlePublicShareStream(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	link, ok := s.shares.getValid(tok)
	if !ok {
		writeError(w, http.StatusNotFound, "share link expired or revoked")
		return
	}
	c := s.getCipher()
	if c == nil {
		writeError(w, http.StatusServiceUnavailable, "vault is currently locked by owner")
		return
	}
	prov, ok := s.mesh.Get(link.LocationID)
	if !ok || !prov.IsConnected() {
		writeError(w, http.StatusServiceUnavailable, "storage location unavailable")
		return
	}
	meta, err := prov.GetFile(r.Context(), link.FileID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	plainSize := meta.Size
	if !link.Plain {
		var decErr error
		plainSize, decErr = crypt.DecryptedSize(meta.Size)
		if decErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid encrypted file")
			return
		}
	}

	w.Header().Set("Content-Type", link.MimeType)
	w.Header().Set("Accept-Ranges", "bytes")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": link.Name}))
		s.shares.recordDownload(tok)
	} else {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": link.Name}))
	}

	if plainSize == 0 {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}

	start, end := int64(0), plainSize-1
	isRange := false
	if rangeHdr := r.Header.Get("Range"); rangeHdr != "" {
		sVal, eVal, valid := parseSingleRange(rangeHdr, plainSize)
		if !valid {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", plainSize))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, end = sVal, eVal
		isRange = true
	}

	if link.Plain {
		rawStream, err := prov.DownloadRange(r.Context(), link.FileID, start, end)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		defer func() { _ = rawStream.Close() }()
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if isRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, plainSize))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = io.Copy(w, rawStream)
		return
	}

	nonce, err := prov.GetFileNonce(r.Context(), link.FileID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	plan, err := crypt.PlanRange(start, end, meta.Size)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	encStream, err := prov.DownloadRange(r.Context(), link.FileID, plan.EncStart, plan.EncEnd)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = encStream.Close() }()

	w.Header().Set("Content-Length", strconv.FormatInt(plan.PlainLength, 10))
	if isRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, plainSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(w, c.DecryptRangeReader(nonce, plan, encStream))
}

func humanSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
