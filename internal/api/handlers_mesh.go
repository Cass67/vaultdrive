package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/storage"
)

// providerFor resolves the requested ?loc=<id> provider (defaulting to primary).
func (s *Server) providerFor(r *http.Request) (storage.Provider, string, bool) {
	locID := strings.TrimSpace(r.URL.Query().Get("loc"))
	if locID == "" {
		locID = storage.PrimaryLocationID
	}
	p, ok := s.mesh.Get(locID)
	return p, locID, ok
}

func (s *Server) handleListLocations(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	locs, usage, limit := s.mesh.Summaries(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"locations":  locs,
		"totalUsage": usage,
		"totalLimit": limit,
	})
}

func (s *Server) handleAddLocation(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	var body config.LocationConfig
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	loc, err := s.mesh.AddLocation(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	baseURL := strings.TrimRight(s.store.Env().BaseURL, "/")
	resp := map[string]any{
		"id":         loc.ID,
		"name":       loc.Name,
		"kind":       loc.Kind,
		"rootFolder": loc.RootFolder,
	}
	switch loc.Kind {
	case "gdrive":
		resp["redirectUri"] = baseURL + "/api/auth/google/callback"
		resp["oauthStartUrl"] = "/api/locations/" + loc.ID + "/oauth/start"
	case "onedrive", "dropbox":
		resp["redirectUri"] = baseURL + "/api/oauth/" + loc.Kind + "/callback"
		resp["oauthStartUrl"] = "/api/locations/" + loc.ID + "/oauth/start"
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleRemoveLocation(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	id := r.PathValue("id")
	if err := s.mesh.RemoveLocation(id); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLocationOAuthStart(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	id := r.PathValue("id")
	prov, ok := s.mesh.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "storage location not found")
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	state := hex.EncodeToString(b)

	s.mu.Lock()
	if len(s.oauthCSRF) > 100 {
		s.oauthCSRF = make(map[string]string)
	}
	s.oauthCSRF[state] = id
	s.mu.Unlock()

	authURL, err := prov.AuthURL(state)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleFixedOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("error") != "" {
		http.Redirect(w, r, "/?authError=oauth_denied", http.StatusFound)
		return
	}
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")

	s.mu.Lock()
	locID, valid := s.oauthCSRF[state]
	delete(s.oauthCSRF, state)
	s.mu.Unlock()

	if !valid || code == "" || locID == "" {
		http.Redirect(w, r, "/?authError=invalid_state", http.StatusFound)
		return
	}
	prov, ok := s.mesh.Get(locID)
	if !ok {
		http.Redirect(w, r, "/?authError=unknown_location", http.StatusFound)
		return
	}
	if err := prov.ExchangeCode(r.Context(), code); err != nil {
		http.Redirect(w, r, "/?authError=token_exchange_failed", http.StatusFound)
		return
	}
	_, _ = prov.EnsureRootFolder(r.Context())
	http.Redirect(w, r, "/?connected=1", http.StatusFound)
}

func (s *Server) handleLocationOAuthCallback(w http.ResponseWriter, r *http.Request) {
	s.handleFixedOAuthCallback(w, r)
}

func (s *Server) handleMeshTransfer(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	var body struct {
		SrcLoc      string   `json:"srcLoc"`
		DstLoc      string   `json:"dstLoc"`
		DstFolderID string   `json:"dstFolderId"`
		IDs         []string `json:"ids"`
		Move        bool     `json:"move"`
		SrcPlain    *bool    `json:"srcPlain,omitempty"`
		DstPlain    *bool    `json:"dstPlain,omitempty"`
	}
	if err := decodeJSON(r, &body); err != nil || len(body.IDs) == 0 || body.DstLoc == "" {
		writeError(w, http.StatusBadRequest, "dstLoc and ids are required")
		return
	}
	if body.SrcLoc == "" {
		body.SrcLoc = storage.PrimaryLocationID
	}
	srcPlain := s.mesh.IsPlain(body.SrcLoc)
	if body.SrcPlain != nil {
		srcPlain = *body.SrcPlain
	}
	dstPlain := s.mesh.IsPlain(body.DstLoc)
	if body.DstPlain != nil {
		dstPlain = *body.DstPlain
	}
	if body.SrcLoc == body.DstLoc && srcPlain == dstPlain {
		writeError(w, http.StatusBadRequest, "source and destination locations/modes must differ")
		return
	}
	transferred := 0
	for _, id := range body.IDs {
		if err := s.mesh.CopyBetween(r.Context(), c, body.SrcLoc, id, body.DstLoc, body.DstFolderID, body.Move, srcPlain, dstPlain); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		transferred++
	}
	writeJSON(w, http.StatusOK, map[string]any{"transferred": transferred})
}

func (s *Server) handleListReplications(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	reps := s.store.Get().Replications
	if reps == nil {
		reps = []config.ReplicationRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"replications": reps})
}

func (s *Server) handleAddReplication(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	var body struct {
		SrcLoc     string `json:"srcLoc"`
		FolderID   string `json:"folderId"`
		FolderName string `json:"folderName"`
		Plain      bool   `json:"plain"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.FolderID) == "" {
		writeError(w, http.StatusBadRequest, "folderId and folderName are required")
		return
	}
	rule, created, err := s.mesh.AddReplication(body.SrcLoc, body.FolderID, body.FolderName, body.Plain)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Kick off an immediate background sync to all other connected drives with available space
	go s.mesh.ReplicateRule(context.Background(), c, rule)
	writeJSON(w, http.StatusCreated, map[string]any{"rule": rule, "created": created})
}

func (s *Server) handleRemoveReplication(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	if err := s.mesh.RemoveReplication(r.PathValue("id")); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRunReplications(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	go s.mesh.ReplicateAll(context.Background(), c)
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}
