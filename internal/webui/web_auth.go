package webui

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	webSessionCookieName = "pi_tavern_session"
	webSessionTTL        = 24 * time.Hour
	loginRateWindow      = 60 * time.Second
	loginMaxFailures     = 5
	loginMaxTrackedIPs   = 1024
	loginMaxBodyBytes    = 4096
)

type webAuth struct {
	token      string
	signingKey []byte
	now        func() time.Time

	mu       sync.Mutex
	failures map[string][]time.Time
	revoked  map[string]int64
}

func newWebAuth(token string) *webAuth {
	if token == "" {
		return nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// crypto/rand failure should never happen on supported platforms; fail closed.
		panic("webui: unable to generate session signing key: " + err.Error())
	}
	return &webAuth{
		token:      token,
		signingKey: key,
		now:        time.Now,
		failures:   make(map[string][]time.Time),
		revoked:    make(map[string]int64),
	}
}

func isAPIPath(rawPath string) bool {
	return strings.HasPrefix(rawPath, "/api/") || strings.HasPrefix(path.Clean(rawPath), "/api/")
}

func (a *webAuth) middleware(next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// Exact un-canonicalized path match for public exemptions so traversal
		// forms like /api/health/../settings are never exempted.
		if r.Method == http.MethodGet && r.URL.Path == "/api/health" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/login" {
			next.ServeHTTP(w, r)
			return
		}

		if a.isAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Set("WWW-Authenticate", `Bearer realm="Pi-Tavern"`)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
	})
}

func (a *webAuth) isAuthorized(r *http.Request) bool {
	if a == nil {
		return true
	}
	if a.validBearer(r) {
		return true
	}
	if _, ok := a.validSessionCookie(r); ok {
		return true
	}
	return false
}

func (a *webAuth) validBearer(r *http.Request) bool {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return false
	}
	scheme, creds, ok := strings.Cut(vals[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || creds == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(creds), []byte(a.token)) == 1
}

func (a *webAuth) signSessionPayload(payload string) string {
	mac := hmac.New(sha256.New, a.signingKey)
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *webAuth) mintSessionCookie() (string, error) {
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", err
	}
	sessionID := hex.EncodeToString(idBytes)
	exp := a.now().Add(webSessionTTL).Unix()
	payload := sessionID + "." + strconv.FormatInt(exp, 10)
	sig := a.signSessionPayload(payload)
	return payload + "." + sig, nil
}

func (a *webAuth) validSessionCookie(r *http.Request) (string, bool) {
	c, err := r.Cookie(webSessionCookieName)
	if err != nil || c == nil || c.Value == "" {
		return "", false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return "", false
	}
	sessionID, expStr, sigHex := parts[0], parts[1], parts[2]
	if len(sessionID) != 32 || expStr == "" || len(sigHex) != 64 {
		return "", false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || a.now().Unix() >= exp {
		return "", false
	}
	expectedSig := a.signSessionPayload(sessionID + "." + expStr)
	if subtle.ConstantTimeCompare([]byte(sigHex), []byte(expectedSig)) != 1 {
		return "", false
	}
	a.mu.Lock()
	_, isRevoked := a.revoked[sessionID]
	a.mu.Unlock()
	if isRevoked {
		return "", false
	}
	return sessionID, true
}

func (a *webAuth) revokeSessionCookie(r *http.Request) {
	c, err := r.Cookie(webSessionCookieName)
	if err != nil || c == nil || c.Value == "" {
		return
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return
	}
	sessionID, expStr, sigHex := parts[0], parts[1], parts[2]
	if len(sessionID) != 32 || len(sigHex) != 64 {
		return
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return
	}
	expectedSig := a.signSessionPayload(sessionID + "." + expStr)
	if subtle.ConstantTimeCompare([]byte(sigHex), []byte(expectedSig)) != 1 {
		return
	}
	nowUnix := a.now().Unix()
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, expAt := range a.revoked {
		if expAt <= nowUnix {
			delete(a.revoked, id)
		}
	}
	if exp > nowUnix {
		a.revoked[sessionID] = exp
	}
}

func clientIPKey(remoteAddr string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil || host == "" {
		return strings.TrimSpace(remoteAddr)
	}
	return host
}

func (a *webAuth) checkRateLimit(ip string) (bool, int) {
	now := a.now()
	cutoff := now.Add(-loginRateWindow)

	a.mu.Lock()
	defer a.mu.Unlock()

	attempts := a.failures[ip]
	kept := attempts[:0]
	for _, ts := range attempts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(a.failures, ip)
		return true, 0
	}
	a.failures[ip] = kept
	if len(kept) >= loginMaxFailures {
		retryAfter := int(kept[0].Add(loginRateWindow).Sub(now).Seconds()) + 1
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}
	return true, 0
}

func (a *webAuth) recordLoginFailure(ip string) {
	now := a.now()
	cutoff := now.Add(-loginRateWindow)

	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.failures) >= loginMaxTrackedIPs {
		for k, list := range a.failures {
			var fresh []time.Time
			for _, ts := range list {
				if ts.After(cutoff) {
					fresh = append(fresh, ts)
				}
			}
			if len(fresh) == 0 {
				delete(a.failures, k)
			} else {
				a.failures[k] = fresh
			}
		}
		if len(a.failures) >= loginMaxTrackedIPs {
			// Bound memory even under extreme unique-IP churn.
			for k := range a.failures {
				delete(a.failures, k)
				break
			}
		}
	}
	a.failures[ip] = append(a.failures[ip], now)
}

func (a *webAuth) clearLoginFailures(ip string) {
	a.mu.Lock()
	delete(a.failures, ip)
	a.mu.Unlock()
}

func (a *webAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if a == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	ip := clientIPKey(r.RemoteAddr)
	if allowed, retryAfter := a.checkRateLimit(ip); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": "too many login attempts, please try again later",
		})
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, loginMaxBodyBytes))
	if err := dec.Decode(&req); err != nil || req.Token == "" {
		a.recordLoginFailure(ip)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing token"})
		return
	}

	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(a.token)) != 1 {
		a.recordLoginFailure(ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid token"})
		return
	}

	cookieVal, err := a.mintSessionCookie()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session unavailable"})
		return
	}
	a.clearLoginFailures(ip)
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    cookieVal,
		Path:     "/api",
		MaxAge:   int(webSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *webAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if a != nil {
		a.revokeSessionCookie(r)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    "",
		Path:     "/api",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
