package api

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"github.com/Cass67/vaultdrive/internal/storage"
)

const vaultCheckPlaintext = "VAULTDRIVE_KEY_VERIFICATION_V1"

// Server wires together HTTP endpoints, multi-cloud storage mesh, and the unlocked vault cipher.
type Server struct {
	store       *config.Store
	driveClient *drive.Client
	mesh        *storage.Mesh
	webFS       fs.FS
	sec         *securityManager
	shares      *shareStore

	mu        sync.RWMutex
	cipher    *crypt.Cipher
	oauthCSRF map[string]string // state -> locationID
	uploads   map[string]*uploadSession
}

func NewServer(store *config.Store, dc *drive.Client, webFS fs.FS) *Server {
	sec := newSecurityManager()
	if mins := store.Get().AutoLockMinutes; mins > 0 {
		sec.setAutoLockMinutes(mins)
	}
	s := &Server{
		store:       store,
		driveClient: dc,
		mesh:        storage.NewMesh(store, dc),
		webFS:       webFS,
		sec:         sec,
		shares:      newShareStore(),
		oauthCSRF:   make(map[string]string),
		uploads:     make(map[string]*uploadSession),
	}
	// Background auto-lock reaper: wipes in-memory cipher once all sessions expire
	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if s.sec.checkIdleAndPrune() && s.getCipher() != nil {
				s.setCipher(nil)
			}
		}
	}()
	// Background mesh replication loop (runs every 6 hours while vault is unlocked)
	go func() {
		repTicker := time.NewTicker(6 * time.Hour)
		defer repTicker.Stop()
		for range repTicker.C {
			if c := s.getCipher(); c != nil {
				s.mesh.ReplicateAll(context.Background(), c)
			}
		}
	}()
	return s
}

func (s *Server) getCipher() *crypt.Cipher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cipher
}

func (s *Server) setCipher(c *crypt.Cipher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cipher = c
}

// Handler builds the full HTTP handler with API routes and embedded PWA static serving.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health check for container orchestrators (rocky / docker / k8s)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Status, Google OAuth, and Vault Lock/Unlock
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/auth/google/config", s.handleGoogleConfig)
	mux.HandleFunc("GET /api/auth/google/start", s.handleGoogleStart)
	mux.HandleFunc("GET /api/auth/google/callback", s.handleGoogleCallback)
	mux.HandleFunc("POST /api/auth/google/disconnect", s.handleGoogleDisconnect)
	mux.HandleFunc("POST /api/vault/unlock", s.handleVaultUnlock)
	mux.HandleFunc("POST /api/vault/lock", s.handleVaultLock)
	mux.HandleFunc("POST /api/vault/rclone-config", s.handleRcloneConfig)
	mux.HandleFunc("GET /api/vault/sessions", s.handleListSessions)
	mux.HandleFunc("DELETE /api/vault/sessions/{id}", s.handleRevokeSession)
	mux.HandleFunc("POST /api/vault/autolock", s.handleSetAutoLock)

	// Encrypted Files, Streaming, Subtitles, Move, ZIP, Favorites, Editor, Insights & Rubbish Bin
	mux.HandleFunc("GET /api/files", s.handleListFiles)
	mux.HandleFunc("POST /api/folders", s.handleCreateFolder)
	mux.HandleFunc("POST /api/folders/ensure", s.handleEnsureFolderPath)
	mux.HandleFunc("POST /api/upload", s.handleUpload)
	mux.HandleFunc("POST /api/upload/session", s.handleUploadSessionStart)
	mux.HandleFunc("POST /api/upload/session/{id}", s.handleUploadSessionChunk)
	mux.HandleFunc("POST /api/upload/session/{id}/finish", s.handleUploadSessionFinish)
	mux.HandleFunc("GET /api/stream/{id}", s.handleStreamFile)
	mux.HandleFunc("GET /api/hls/{id}/index.m3u8", s.handleHLSPlaylist)
	mux.HandleFunc("GET /api/subtitles/{id}", s.handleSubtitles)
	mux.HandleFunc("PUT /api/files/{id}/content", s.handleUpdateFileContent)
	mux.HandleFunc("POST /api/download/zip", s.handleDownloadZip)
	mux.HandleFunc("GET /api/insights", s.handleInsights)
	mux.HandleFunc("GET /api/favorites", s.handleListFavorites)
	mux.HandleFunc("POST /api/favorites/{id}", s.handleAddFavorite)
	mux.HandleFunc("DELETE /api/favorites/{id}", s.handleRemoveFavorite)
	mux.HandleFunc("POST /api/shares", s.handleCreateShare)
	mux.HandleFunc("GET /api/shares", s.handleListShares)
	mux.HandleFunc("DELETE /api/shares/{token}", s.handleRevokeShare)

	// Public expiring share links (authenticated by 256-bit unguessable token)
	mux.HandleFunc("GET /s/{token}", s.handlePublicSharePage)
	mux.HandleFunc("GET /s/{token}/raw", s.handlePublicShareStream)
	mux.HandleFunc("PATCH /api/files/{id}", s.handleRenameFile)
	mux.HandleFunc("POST /api/files/{id}/move", s.handleMoveFile)
	mux.HandleFunc("DELETE /api/files/{id}", s.handleDeleteFile)
	mux.HandleFunc("GET /api/trash", s.handleListTrash)
	mux.HandleFunc("POST /api/trash/{id}/restore", s.handleRestoreTrash)
	mux.HandleFunc("DELETE /api/trash/{id}", s.handleDeleteTrashPermanent)

	// Multi-Cloud Storage Mesh Locations & Cross-Cloud Transfers
	mux.HandleFunc("GET /api/locations", s.handleListLocations)
	mux.HandleFunc("POST /api/locations", s.handleAddLocation)
	mux.HandleFunc("DELETE /api/locations/{id}", s.handleRemoveLocation)
	mux.HandleFunc("GET /api/locations/{id}/oauth/start", s.handleLocationOAuthStart)
	mux.HandleFunc("GET /api/locations/{id}/oauth/callback", s.handleLocationOAuthCallback)
	mux.HandleFunc("GET /api/oauth/{kind}/callback", s.handleFixedOAuthCallback)
	mux.HandleFunc("POST /api/mesh/transfer", s.handleMeshTransfer)
	mux.HandleFunc("GET /api/replications", s.handleListReplications)
	mux.HandleFunc("POST /api/replications", s.handleAddReplication)
	mux.HandleFunc("DELETE /api/replications/{id}", s.handleRemoveReplication)
	mux.HandleFunc("POST /api/replications/run", s.handleRunReplications)

	// Embedded Web PWA + SPA fallback
	if s.webFS != nil {
		fileServer := http.FileServer(http.FS(s.webFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "API endpoint not found")
				return
			}
			clean := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(r.URL.Path, "/")), "/")
			if clean == "" || clean == "." {
				clean = "index.html"
			}
			if _, err := fs.Stat(s.webFS, clean); err != nil {
				// SPA fallback
				w.Header().Set("Cache-Control", "no-cache")
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/"
				fileServer.ServeHTTP(w, r2)
				return
			}
			if strings.HasSuffix(clean, ".html") || strings.HasSuffix(clean, ".js") || strings.HasSuffix(clean, ".css") {
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
		})
	}

	return s.withSecurity(s.withCORS(mux))
}

func (s *Server) withSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/s/") {
			next.ServeHTTP(w, r)
			return
		}
		if err := s.sec.verifyCloudflareAccess(r); err != nil {
			writeError(w, http.StatusUnauthorized, "Cloudflare Access required: "+err.Error())
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) allowedOrigins() map[string]struct{} {
	allowed := make(map[string]struct{})
	if u, err := url.Parse(s.store.Env().BaseURL); err == nil && u.Scheme != "" && u.Host != "" {
		allowed[u.Scheme+"://"+u.Host] = struct{}{}
	}
	if extra := strings.TrimSpace(os.Getenv("ALLOWED_ORIGINS")); extra != "" {
		for _, o := range strings.Split(extra, ",") {
			o = strings.TrimRight(strings.TrimSpace(o), "/")
			if o != "" {
				allowed[o] = struct{}{}
			}
		}
	}
	return allowed
}

func (s *Server) withCORS(next http.Handler) http.Handler {
	allowed := s.allowedOrigins()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := strings.TrimRight(r.Header.Get("Origin"), "/"); origin != "" {
			if _, ok := allowed[origin]; ok {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Range")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length, Content-Disposition")
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	// Cloudflare replaces 502 Bad Gateway JSON bodies with an HTML error page.
	// Use 424 Failed Dependency so the web UI always receives the real upstream error.
	if status == http.StatusBadGateway {
		status = http.StatusFailedDependency
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	return dec.Decode(dst)
}
