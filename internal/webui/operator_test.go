package webui

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func operatorRequest(d *DesktopOperator, method, path string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	r.Host = "127.0.0.1:4329"
	r.RemoteAddr = "127.0.0.1:51000"
	r.Header.Set("Origin", "http://127.0.0.1:4329")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Content-Type", "application/json")
	if d != nil {
		r.Header.Set("X-PT-Operator", d.token)
	}
	return r
}

func TestDesktopOperatorCredentials(t *testing.T) {
	a, err := NewDesktopOperator("http://127.0.0.1:4329")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewDesktopOperator("http://127.0.0.1:4329")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := hex.DecodeString(a.token)
	if err != nil || len(decoded) != 32 || strings.ToLower(a.token) != a.token || len(a.token) != 64 {
		t.Fatalf("token must be 32 random bytes as lowercase hex, got len=%d err=%v", len(a.token), err)
	}
	if a.token == b.token {
		t.Fatal("independent instances must not share a credential")
	}
	if !a.Allows(operatorRequest(a, http.MethodPost, "/api/sessions/message-state")) {
		t.Fatal("valid top-level operator request rejected")
	}
}

func TestDesktopOperatorOriginValidation(t *testing.T) {
	for _, bad := range []string{
		"", "http://127.0.0.1:0", "https://127.0.0.1:4329", "http://localhost:4329",
		"http://127.0.0.1", "http://127.0.0.1:4329/", "http://127.0.0.1:4329/index.html",
		"http://127.0.0.1:04329", "http://127.0.0.1:70000", "http://user@127.0.0.1:4329",
		"http://127.0.0.1:4329?x=1", "http://127.0.0.1:4329#f", " http://127.0.0.1:4329",
		"http://127.0.0.2:4329", "http://[::1]:4329",
	} {
		d, err := NewDesktopOperator(bad)
		if err == nil || d != nil {
			t.Fatalf("origin %q must be rejected, got d=%v err=%v", bad, d, err)
		}
		if err.Error() != "invalid operator origin" {
			t.Fatalf("origin %q error must be fixed class, got %q", bad, err.Error())
		}
	}
}

func TestDesktopOperatorAllowsRejects(t *testing.T) {
	d, err := NewDesktopOperator("http://127.0.0.1:4329")
	if err != nil {
		t.Fatal(err)
	}
	var zero DesktopOperator
	if zero.Allows(operatorRequest(nil, http.MethodPost, "/api/sessions/message-state")) {
		t.Fatal("zero operator must reject")
	}
	var nilOp *DesktopOperator
	if nilOp.Allows(operatorRequest(d, http.MethodPost, "/api/sessions/message-state")) {
		t.Fatal("nil operator must reject")
	}
	if !d.Allows(operatorRequest(d, http.MethodPost, "/api/sessions/message-state")) {
		t.Fatal("baseline request must pass")
	}
	withCT := operatorRequest(d, http.MethodPost, "/api/sessions/message-state")
	withCT.Header.Set("Content-Type", "application/json; charset=utf-8")
	if !d.Allows(withCT) {
		t.Fatal("json with charset parameter must pass")
	}
	cases := []struct {
		name   string
		mutate func(r *http.Request)
	}{
		{"get", func(r *http.Request) { r.Method = http.MethodGet }},
		{"host", func(r *http.Request) { r.Host = "127.0.0.1:4330" }},
		{"empty host", func(r *http.Request) { r.Host = "" }},
		{"origin missing", func(r *http.Request) { r.Header.Del("Origin") }},
		{"origin foreign", func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:4330") }},
		{"origin dup", func(r *http.Request) { r.Header.Add("Origin", "http://127.0.0.1:4329") }},
		{"remote non-loopback", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:51000" }},
		{"remote hostname", func(r *http.Request) { r.RemoteAddr = "localhost:51000" }},
		{"remote no port", func(r *http.Request) { r.RemoteAddr = "127.0.0.1" }},
		{"site missing", func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") }},
		{"site cross-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"ct missing", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"ct plain", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"ct malformed", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; =") }},
		{"token missing", func(r *http.Request) { r.Header.Del("X-PT-Operator") }},
		{"token wrong", func(r *http.Request) { r.Header.Set("X-PT-Operator", strings.Repeat("0", 64)) }},
		{"token case", func(r *http.Request) { r.Header.Set("X-PT-Operator", strings.ToUpper(d.token)) }},
		{"token dup", func(r *http.Request) { r.Header.Add("X-PT-Operator", d.token) }},
		{"token dup second", func(r *http.Request) { r.Header.Add("X-PT-Operator", "x") }},
		{"token comma", func(r *http.Request) { r.Header.Set("X-PT-Operator", d.token+","+d.token) }},
	}
	for _, tc := range cases {
		r := operatorRequest(d, http.MethodPost, "/api/sessions/message-state")
		tc.mutate(r)
		if d.Allows(r) {
			t.Errorf("%s: must be rejected", tc.name)
		}
	}
}

func TestDesktopOperatorPreloadRouteRequestAllowlist(t *testing.T) {
	d, err := NewDesktopOperator("http://127.0.0.1:4329")
	if err != nil {
		t.Fatal(err)
	}
	script := d.Preload()
	for _, want := range []string{
		"routeRequest",
		"'/api/routes'",
		"'/api/routes/select'",
		"'/api/routes/credentials'",
		"'/api/routes/probe'",
		"'/api/settings/models'",
		"redirect:'error'",
		"credentials:'omit'",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("preload script missing %q", want)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if !d.AllowsMethod(operatorRequest(d, method, "/api/routes"), method, true) {
			t.Fatalf("AllowsMethod(%s) must accept valid operator request", method)
		}
	}
}
