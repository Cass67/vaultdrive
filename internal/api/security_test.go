package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/drive"
	"github.com/Cass67/vaultdrive/internal/mega"
)

func newTestServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	store, err := config.NewStore(config.EnvConfig{
		Port:            "8080",
		DataDir:         t.TempDir(),
		BaseURL:         "https://vault.example.com",
		DriveRootFolder: "VaultDrive",
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	dc := drive.NewClient(store)
	mc := mega.NewClient()
	mig := mega.NewMigrator(mc, dc)
	srv := NewServer(store, dc, mc, mig, nil)
	return srv, srv.Handler()
}

func TestCORSRejectsUntrustedOrigin(t *testing.T) {
	_, h := newTestServer(t)

	// Untrusted origin must NOT be reflected
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Origin", "https://evil.attacker.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("untrusted origin was reflected: %q", got)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing X-Content-Type-Options: nosniff")
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("missing Referrer-Policy: no-referrer")
	}

	// Configured BaseURL origin IS allowed
	req2 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req2.Header.Set("Origin", "https://vault.example.com")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)

	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "https://vault.example.com" {
		t.Fatalf("expected allowed origin, got %q", got)
	}
}

func TestUnlockSessionIsolationAndRateLimit(t *testing.T) {
	_, h := newTestServer(t)

	// Initialize vault
	initBody, _ := json.Marshal(map[string]any{"password": "correct-passphrase", "nameMode": "standard"})
	req := httptest.NewRequest(http.MethodPost, "/api/vault/unlock", bytes.NewReader(initBody))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("init unlock status = %d, want 200", rec.Code)
	}

	// Second browser WITHOUT cookie must still see vaultUnlocked=false
	req2 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	var st map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &st)
	if st["vaultUnlocked"] != false {
		t.Fatalf("unauthenticated browser saw vaultUnlocked=%v, want false", st["vaultUnlocked"])
	}

	// 5 failed attempts from same IP must trigger 429 on 6th attempt
	badBody, _ := json.Marshal(map[string]any{"password": "wrong-passphrase"})
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/vault/unlock", bytes.NewReader(badBody))
		r.RemoteAddr = "203.0.113.42:12345"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, w.Code)
		}
	}
	r6 := httptest.NewRequest(http.MethodPost, "/api/vault/unlock", bytes.NewReader(badBody))
	r6.RemoteAddr = "203.0.113.42:12345"
	w6 := httptest.NewRecorder()
	h.ServeHTTP(w6, r6)
	if w6.Code != http.StatusTooManyRequests {
		t.Fatalf("6th attempt: got %d, want 429", w6.Code)
	}
}
