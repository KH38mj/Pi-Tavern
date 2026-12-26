package webui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func newTestWebAuthHandler(t *testing.T, token string) http.Handler {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "pi-tavern.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewHandlerWithOptions(st, Options{
		DataDir:      dir,
		WebAuthToken: token,
	})
}

func TestWebAuthRejectsUnauthenticatedAndAllowsExemptions(t *testing.T) {
	const secret = "test-operator-secret-token-2026"
	h := newTestWebAuthHandler(t, secret)

	// Public static root and GET /api/health remain accessible without credentials.
	for _, path := range []string{"/", "/api/health"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
	}

	// Unauthenticated API reads and writes must return 401.
	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/api/settings?startup=1", ""},
		{http.MethodPost, "/api/settings", `{"defaultModel":"unauth-lan-proof-marker"}`},
		{http.MethodGet, "/api/cards", ""},
		{http.MethodGet, "/api/sessions", ""},
		{http.MethodPost, "/api/auth/logout", ""},
		// Query-string credentials must never be accepted.
		{http.MethodGet, "/api/settings?token=" + secret, ""},
		// Path traversal tricks around /api/health must not bypass auth.
		{http.MethodGet, "/api/health/../settings", ""},
		{http.MethodGet, "/foo/../api/settings", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401 (body=%q)", tc.method, tc.target, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s %s missing WWW-Authenticate header", tc.method, tc.target)
		}
	}
}

func TestWebAuthBearerTokenAccessAndNonLeakage(t *testing.T) {
	const secret = "bearer-operator-secret-token-2026"
	h := newTestWebAuthHandler(t, secret)

	// Invalid bearer token is rejected.
	badReq := httptest.NewRequest(http.MethodGet, "/api/settings?startup=1", nil)
	badReq.Header.Set("Authorization", "Bearer wrong-token-value-123456")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d, want 401", badRec.Code)
	}

	// Valid bearer token accesses GET and POST /api/settings.
	getReq := httptest.NewRequest(http.MethodGet, "/api/settings?startup=1", nil)
	getReq.Header.Set("Authorization", "Bearer "+secret)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("valid bearer GET /api/settings = %d, want 200 (body=%q)", getRec.Code, getRec.Body.String())
	}
	if strings.Contains(getRec.Body.String(), secret) {
		t.Fatalf("GET /api/settings must never echo web auth token")
	}

	postReq := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(`{"defaultModel":"gpt-test"}`))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Authorization", "Bearer "+secret)
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("valid bearer POST /api/settings = %d, want 200 (body=%q)", postRec.Code, postRec.Body.String())
	}
	if strings.Contains(postRec.Body.String(), secret) {
		t.Fatalf("POST /api/settings must never echo web auth token")
	}
}

func TestWebAuthLoginCookieAndLogoutRevocation(t *testing.T) {
	const secret = "cookie-operator-secret-token-2026"
	h := newTestWebAuthHandler(t, secret)

	// Login with valid token issues HttpOnly, SameSite=Strict cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"`+secret+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.RemoteAddr = "192.168.1.20:54321"
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/login = %d, want 200 (body=%q)", loginRec.Code, loginRec.Body.String())
	}

	cookies := loginRec.Result().Cookies()
	var sessionCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == webSessionCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" {
		t.Fatalf("expected %s cookie on login", webSessionCookieName)
	}
	if !sessionCookie.HttpOnly {
		t.Errorf("session cookie must be HttpOnly")
	}
	if sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie SameSite = %v, want Strict", sessionCookie.SameSite)
	}
	if strings.Contains(sessionCookie.Value, secret) {
		t.Errorf("session cookie must not contain raw operator token")
	}

	// Authenticated API call with session cookie succeeds.
	apiReq := httptest.NewRequest(http.MethodGet, "/api/settings?startup=1", nil)
	apiReq.AddCookie(sessionCookie)
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("cookie GET /api/settings = %d, want 200", apiRec.Code)
	}

	// Tampered cookie is rejected.
	tampered := *sessionCookie
	tampered.Value = sessionCookie.Value[:len(sessionCookie.Value)-1] + "0"
	if tampered.Value == sessionCookie.Value {
		tampered.Value = sessionCookie.Value[:len(sessionCookie.Value)-1] + "1"
	}
	tamperReq := httptest.NewRequest(http.MethodGet, "/api/settings?startup=1", nil)
	tamperReq.AddCookie(&tampered)
	tamperRec := httptest.NewRecorder()
	h.ServeHTTP(tamperRec, tamperReq)
	if tamperRec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered cookie GET /api/settings = %d, want 401", tamperRec.Code)
	}

	// Logout clears cookie and revokes session server-side.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/logout = %d, want 200", logoutRec.Code)
	}

	// Replaying the revoked cookie must fail with 401.
	replayReq := httptest.NewRequest(http.MethodGet, "/api/settings?startup=1", nil)
	replayReq.AddCookie(sessionCookie)
	replayRec := httptest.NewRecorder()
	h.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed revoked cookie = %d, want 401", replayRec.Code)
	}
}

func TestWebAuthLoginRateLimiting(t *testing.T) {
	const secret = "ratelimit-operator-secret-2026"
	h := newTestWebAuthHandler(t, secret)

	// Trigger loginMaxFailures failed attempts from one LAN IP.
	for i := 0; i < loginMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"wrong-token-attempt"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "192.168.1.99:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, rec.Code)
		}
	}

	// Next attempt from same IP is rate limited with 429 even if token is valid.
	blockedReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"`+secret+`"}`))
	blockedReq.Header.Set("Content-Type", "application/json")
	blockedReq.RemoteAddr = "192.168.1.99:40001"
	blockedRec := httptest.NewRecorder()
	h.ServeHTTP(blockedRec, blockedReq)
	if blockedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited login = %d, want 429", blockedRec.Code)
	}
	if blockedRec.Header().Get("Retry-After") == "" {
		t.Errorf("expected Retry-After header on 429 response")
	}

	// A different LAN IP is still able to log in.
	otherReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"`+secret+`"}`))
	otherReq.Header.Set("Content-Type", "application/json")
	otherReq.RemoteAddr = "192.168.1.100:40002"
	otherRec := httptest.NewRecorder()
	h.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Fatalf("other IP login = %d, want 200", otherRec.Code)
	}
}

func TestWebAuthKeepsProtectBrowserAPIActiveAndPreservesLoopback(t *testing.T) {
	const secret = "browser-guard-secret-token-2026"
	h := newTestWebAuthHandler(t, secret)

	// Even with a valid Bearer token, cross-origin / opaque-origin requests must be rejected with 403.
	crossReq := httptest.NewRequest(http.MethodGet, "http://192.168.1.10:4329/api/settings?startup=1", nil)
	crossReq.Header.Set("Authorization", "Bearer "+secret)
	crossReq.Header.Set("Origin", "null")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("opaque-origin with bearer = %d, want 403", crossRec.Code)
	}

	// Loopback handler (empty WebAuthToken) continues to work without login while keeping protectBrowserAPI active.
	loopbackH := newTestWebAuthHandler(t, "")
	okReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4329/api/settings?startup=1", nil)
	okRec := httptest.NewRecorder()
	loopbackH.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("loopback GET /api/settings = %d, want 200", okRec.Code)
	}

	lbCross := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4329/api/settings?startup=1", nil)
	lbCross.Header.Set("Sec-Fetch-Site", "cross-site")
	lbCrossRec := httptest.NewRecorder()
	loopbackH.ServeHTTP(lbCrossRec, lbCross)
	if lbCrossRec.Code != http.StatusForbidden {
		t.Fatalf("loopback cross-site GET /api/settings = %d, want 403", lbCrossRec.Code)
	}
}
