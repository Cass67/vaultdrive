package api

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const sessionCookieName = "vd_session"

type sessionRecord struct {
	id         string
	ip         string
	userAgent  string
	createdAt  time.Time
	lastActive time.Time
}

// SessionInfo is the safe public summary of an active unlocked session.
type SessionInfo struct {
	ID         string `json:"id"`
	IP         string `json:"ip"`
	UserAgent  string `json:"userAgent"`
	CreatedAt  string `json:"createdAt"`
	LastActive string `json:"lastActive"`
	IsCurrent  bool   `json:"isCurrent"`
}

type failBucket struct {
	count   int
	resetAt time.Time
}

// securityManager enforces per-browser HttpOnly sessions, auto-lock inactivity timeout,
// brute-force rate limiting on vault unlock, and optional Cloudflare Access JWT verification.
type securityManager struct {
	mu               sync.Mutex
	sessions         map[string]*sessionRecord
	failures         map[string]*failBucket
	autoLockDuration time.Duration

	// Optional Cloudflare Access JWT verification (ACCESS_TEAM_DOMAIN + ACCESS_AUD)
	cfTeamDomain string
	cfAud        string
	jwksMu       sync.RWMutex
	jwksKeys     map[string]*rsa.PublicKey
	jwksFetched  time.Time
}

func newSecurityManager() *securityManager {
	mins := 30
	if v := os.Getenv("AUTO_LOCK_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			mins = n
		}
	}
	return &securityManager{
		sessions:         make(map[string]*sessionRecord),
		failures:         make(map[string]*failBucket),
		autoLockDuration: time.Duration(mins) * time.Minute,
		cfTeamDomain:     strings.TrimSpace(os.Getenv("ACCESS_TEAM_DOMAIN")),
		cfAud:            strings.TrimSpace(os.Getenv("ACCESS_AUD")),
		jwksKeys:         make(map[string]*rsa.PublicKey),
	}
}

func (sm *securityManager) setAutoLockMinutes(mins int) {
	if mins < 5 {
		mins = 5
	}
	if mins > 1440 {
		mins = 1440
	}
	sm.mu.Lock()
	sm.autoLockDuration = time.Duration(mins) * time.Minute
	sm.mu.Unlock()
}

func (sm *securityManager) autoLockMinutes() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return int(sm.autoLockDuration.Minutes())
}

func (sm *securityManager) createSession(w http.ResponseWriter, r *http.Request) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := hex.EncodeToString(b)

	now := time.Now()
	sm.mu.Lock()
	sm.sessions[token] = &sessionRecord{
		id:         token[:12],
		ip:         clientIP(r),
		userAgent:  r.UserAgent(),
		createdAt:  now,
		lastActive: now,
	}
	maxAge := int(sm.autoLockDuration.Seconds())
	sm.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
	return token
}

func (sm *securityManager) listSessions(r *http.Request) []SessionInfo {
	curToken := ""
	if c, err := r.Cookie(sessionCookieName); err == nil {
		curToken = c.Value
	}
	now := time.Now()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	out := make([]SessionInfo, 0, len(sm.sessions))
	for tok, rec := range sm.sessions {
		if now.Sub(rec.lastActive) > sm.autoLockDuration {
			delete(sm.sessions, tok)
			continue
		}
		out = append(out, SessionInfo{
			ID:         rec.id,
			IP:         rec.ip,
			UserAgent:  rec.userAgent,
			CreatedAt:  rec.createdAt.UTC().Format(time.RFC3339),
			LastActive: rec.lastActive.UTC().Format(time.RFC3339),
			IsCurrent:  tok == curToken,
		})
	}
	return out
}

func (sm *securityManager) revokeSessionByID(id string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for tok, rec := range sm.sessions {
		if rec.id == id {
			delete(sm.sessions, tok)
			return true
		}
	}
	return false
}

func (sm *securityManager) hasValidSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	now := time.Now()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	rec, ok := sm.sessions[c.Value]
	if !ok {
		return false
	}
	if now.Sub(rec.lastActive) > sm.autoLockDuration {
		delete(sm.sessions, c.Value)
		return false
	}
	rec.lastActive = now
	return true
}

func (sm *securityManager) clearAllSessions(w http.ResponseWriter) {
	sm.mu.Lock()
	sm.sessions = make(map[string]*sessionRecord)
	sm.mu.Unlock()

	if w != nil {
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
	}
}

func (sm *securityManager) checkIdleAndPrune() bool {
	now := time.Now()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for k, rec := range sm.sessions {
		if now.Sub(rec.lastActive) > sm.autoLockDuration {
			delete(sm.sessions, k)
		}
	}
	return len(sm.sessions) == 0
}

// checkUnlockRateLimit limits failed passphrase attempts to 5 per 15 minutes per client IP.
func (sm *securityManager) checkUnlockRateLimit(r *http.Request) error {
	ip := clientIP(r)
	now := time.Now()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if b, ok := sm.failures[ip]; ok {
		if now.After(b.resetAt) {
			delete(sm.failures, ip)
			return nil
		}
		if b.count >= 5 {
			return errors.New("too many failed unlock attempts; try again in 15 minutes")
		}
	}
	return nil
}

func (sm *securityManager) recordUnlockFailure(r *http.Request) {
	ip := clientIP(r)
	now := time.Now()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	b, ok := sm.failures[ip]
	if !ok || now.After(b.resetAt) {
		sm.failures[ip] = &failBucket{count: 1, resetAt: now.Add(15 * time.Minute)}
		return
	}
	b.count++
}

func (sm *securityManager) clearUnlockFailures(r *http.Request) {
	ip := clientIP(r)
	sm.mu.Lock()
	delete(sm.failures, ip)
	sm.mu.Unlock()
}

func clientIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return xff
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// verifyCloudflareAccess checks Cf-Access-Jwt-Assertion if ACCESS_TEAM_DOMAIN and ACCESS_AUD are configured.
func (sm *securityManager) verifyCloudflareAccess(r *http.Request) error {
	if sm.cfTeamDomain == "" || sm.cfAud == "" {
		return nil
	}
	token := r.Header.Get("Cf-Access-Jwt-Assertion")
	if token == "" {
		if c, err := r.Cookie("CF_Authorization"); err == nil {
			token = c.Value
		}
	}
	if token == "" {
		return errors.New("missing Cloudflare Access token")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("malformed Cloudflare Access JWT")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return errors.New("invalid JWT header")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.Alg != "RS256" || hdr.Kid == "" {
		return errors.New("unsupported JWT header")
	}

	pubKey, err := sm.getCFPublicKey(hdr.Kid)
	if err != nil {
		return err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return errors.New("invalid JWT signature encoding")
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, h[:], sig); err != nil {
		return errors.New("invalid Cloudflare Access JWT signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("invalid JWT payload")
	}
	var claims struct {
		Aud []string `json:"aud"`
		Exp int64    `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return errors.New("invalid JWT claims")
	}
	if time.Now().Unix() >= claims.Exp {
		return errors.New("cloudflare access JWT expired")
	}
	for _, a := range claims.Aud {
		if a == sm.cfAud {
			return nil
		}
	}
	return errors.New("cloudflare access JWT audience mismatch")
}

func (sm *securityManager) getCFPublicKey(kid string) (*rsa.PublicKey, error) {
	sm.jwksMu.RLock()
	if k, ok := sm.jwksKeys[kid]; ok && time.Since(sm.jwksFetched) < time.Hour {
		sm.jwksMu.RUnlock()
		return k, nil
	}
	sm.jwksMu.RUnlock()

	domain := strings.TrimPrefix(strings.TrimPrefix(sm.cfTeamDomain, "https://"), "http://")
	domain = strings.TrimRight(domain, "/")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("https://" + domain + "/cdn-cgi/access/certs")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return nil, err
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, k := range jwks.Keys {
		nBytes, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		e := 0
		for _, b := range eBytes {
			e = e<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: e,
		}
	}
	sm.jwksMu.Lock()
	sm.jwksKeys = keys
	sm.jwksFetched = time.Now()
	sm.jwksMu.Unlock()

	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("cloudflare access signing key not found")
}
