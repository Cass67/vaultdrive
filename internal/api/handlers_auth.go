package api

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

func (s *Server) isAuthenticated(r *http.Request) bool {
	return s.getCipher() != nil && s.sec.hasValidSession(r)
}

func (s *Server) requireSetupOrAuth(w http.ResponseWriter, r *http.Request) bool {
	st := s.store.Get()
	if st.VaultCheckToken == "" {
		// Initial onboarding before vault is created
		return true
	}
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked; unlock first")
		return false
	}
	return true
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.store.Get()
	clientID, clientSecret := s.store.GoogleCredentials()
	googleConfigured := clientID != "" && clientSecret != ""
	googleConnected := s.driveClient.IsConnected()
	vaultInitialized := st.VaultCheckToken != ""
	authed := s.isAuthenticated(r)

	// Never leak Drive email or quota to unauthenticated browsers!
	if vaultInitialized && !authed {
		writeJSON(w, http.StatusOK, map[string]any{
			"googleConfigured":    googleConfigured,
			"googleConnected":     googleConnected,
			"driveRootFolderName": st.DriveRootFolderName,
			"vaultInitialized":    true,
			"vaultUnlocked":       false,
			"nameEncryptionMode":  st.NameEncryptionMode,
		})
		return
	}

	var about *drive.DriveAbout
	if googleConnected && (authed || !vaultInitialized) {
		if a, err := s.driveClient.About(r.Context()); err == nil {
			about = a
		}
	}

	locs, meshUsage, meshLimit := s.mesh.Summaries(r.Context())
	baseURL := strings.TrimRight(s.store.Env().BaseURL, "/")
	odID, odSec := s.store.ProviderOAuthCredentials("onedrive")
	dbxID, dbxSec := s.store.ProviderOAuthCredentials("dropbox")

	writeJSON(w, http.StatusOK, map[string]any{
		"googleConfigured":    googleConfigured,
		"googleConnected":     googleConnected,
		"googleRedirectUri":   baseURL + "/api/auth/google/callback",
		"driveAbout":          about,
		"driveRootFolderName": st.DriveRootFolderName,
		"vaultInitialized":    vaultInitialized,
		"vaultUnlocked":       authed,
		"nameEncryptionMode":  st.NameEncryptionMode,
		"favoriteIds":         st.FavoriteIDs,
		"replications":        st.Replications,
		"autoLockMinutes":     s.sec.autoLockMinutes(),
		"locations":           locs,
		"meshUsage":           meshUsage,
		"meshLimit":           meshLimit,
		"providerOAuthReady": map[string]bool{
			"gdrive":   googleConfigured,
			"onedrive": odID != "" && odSec != "",
			"dropbox":  dbxID != "" && dbxSec != "",
		},
		"providerRedirectUris": map[string]string{
			"gdrive":   baseURL + "/api/auth/google/callback",
			"onedrive": baseURL + "/api/oauth/onedrive/callback",
			"dropbox":  baseURL + "/api/oauth/dropbox/callback",
		},
	})
}

func (s *Server) handleGoogleConfig(w http.ResponseWriter, r *http.Request) {
	if !s.requireSetupOrAuth(w, r) {
		return
	}
	var body struct {
		ClientID            string `json:"clientId"`
		ClientSecret        string `json:"clientSecret"`
		DriveRootFolderName string `json:"driveRootFolderName"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	body.ClientID = strings.TrimSpace(body.ClientID)
	body.ClientSecret = strings.TrimSpace(body.ClientSecret)
	body.DriveRootFolderName = strings.TrimSpace(body.DriveRootFolderName)

	if err := s.store.Update(func(st *config.PersistedState) {
		if body.ClientID != "" {
			st.GoogleClientID = body.ClientID
		}
		if body.ClientSecret != "" {
			st.GoogleClientSecret = body.ClientSecret
		}
		if body.DriveRootFolderName != "" && body.DriveRootFolderName != st.DriveRootFolderName {
			st.DriveRootFolderName = body.DriveRootFolderName
			st.DriveRootFolderID = ""
		}
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	if !s.requireSetupOrAuth(w, r) {
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	state := hex.EncodeToString(b)

	s.mu.Lock()
	if len(s.oauthCSRF) > 100 {
		s.oauthCSRF = make(map[string]string)
	}
	s.oauthCSRF[state] = "primary"
	s.mu.Unlock()

	authURL, err := s.driveClient.AuthURL(state)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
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

	if !valid || code == "" {
		http.Redirect(w, r, "/?authError=invalid_state", http.StatusFound)
		return
	}
	if locID != "" && locID != "primary" {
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
		return
	}
	if err := s.driveClient.ExchangeCode(r.Context(), code); err != nil {
		http.Redirect(w, r, "/?authError=token_exchange_failed", http.StatusFound)
		return
	}
	_, _ = s.driveClient.EnsureRootFolder(r.Context())
	http.Redirect(w, r, "/?connected=1", http.StatusFound)
}

func (s *Server) handleGoogleDisconnect(w http.ResponseWriter, r *http.Request) {
	if !s.requireSetupOrAuth(w, r) {
		return
	}
	if err := s.driveClient.Disconnect(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleVaultUnlock(w http.ResponseWriter, r *http.Request) {
	if err := s.sec.checkUnlockRateLimit(r); err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	var body struct {
		Password string                   `json:"password"`
		Salt     string                   `json:"salt"`
		NameMode crypt.NameEncryptionMode `json:"nameMode"`
		Reset    bool                     `json:"reset"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Password == "" {
		writeError(w, http.StatusBadRequest, "passphrase is required")
		return
	}

	st := s.store.Get()
	nameMode := st.NameEncryptionMode
	// Only allow reset if vault is not yet initialized or caller already has an authenticated session
	allowReset := body.Reset && (st.VaultCheckToken == "" || s.isAuthenticated(r))
	if st.VaultCheckToken == "" || allowReset {
		if body.NameMode == crypt.NameModeStandard || body.NameMode == crypt.NameModeOff {
			nameMode = body.NameMode
		}
	}

	c, err := crypt.NewCipher(body.Password, body.Salt, nameMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Verify passphrase if vault was already initialized
	if st.VaultCheckToken != "" && !allowReset {
		checkCipher, _ := crypt.NewCipher(body.Password, body.Salt, crypt.NameModeStandard)
		dec, err := checkCipher.DecryptSegment(st.VaultCheckToken)
		if err != nil || dec != vaultCheckPlaintext {
			s.sec.recordUnlockFailure(r)
			writeError(w, http.StatusUnauthorized, "incorrect vault passphrase or salt")
			return
		}
	} else {
		checkCipher, _ := crypt.NewCipher(body.Password, body.Salt, crypt.NameModeStandard)
		token := checkCipher.EncryptSegment(vaultCheckPlaintext)
		if err := s.store.Update(func(ps *config.PersistedState) {
			ps.VaultCheckToken = token
			ps.NameEncryptionMode = nameMode
		}); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	s.sec.clearUnlockFailures(r)
	s.setCipher(c)
	s.sec.createSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"unlocked": true,
		"nameMode": c.NameMode(),
	})
}

func (s *Server) handleVaultLock(w http.ResponseWriter, r *http.Request) {
	s.setCipher(nil)
	s.sec.clearAllSessions(w)
	writeJSON(w, http.StatusOK, map[string]bool{"locked": true})
}

func (s *Server) handleRcloneConfig(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	var body struct {
		Password string `json:"password"`
		Salt     string `json:"salt"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Password == "" {
		writeError(w, http.StatusBadRequest, "passphrase is required to generate rclone.conf")
		return
	}
	st := s.store.Get()
	snippet, err := crypt.ExportRcloneConfig(st.DriveRootFolderName, body.Password, body.Salt, st.NameEncryptionMode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"config": snippet})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"autoLockMinutes": s.sec.autoLockMinutes(),
		"sessions":        s.sec.listSessions(r),
	})
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	id := r.PathValue("id")
	if id == "all" {
		s.setCipher(nil)
		s.sec.clearAllSessions(w)
		writeJSON(w, http.StatusOK, map[string]bool{"locked": true})
		return
	}
	s.sec.revokeSessionByID(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSetAutoLock(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "vault is locked")
		return
	}
	var body struct {
		Minutes int `json:"minutes"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Minutes < 5 {
		writeError(w, http.StatusBadRequest, "minutes must be >= 5")
		return
	}
	s.sec.setAutoLockMinutes(body.Minutes)
	_ = s.store.Update(func(st *config.PersistedState) {
		st.AutoLockMinutes = s.sec.autoLockMinutes()
	})
	writeJSON(w, http.StatusOK, map[string]int{"autoLockMinutes": s.sec.autoLockMinutes()})
}
