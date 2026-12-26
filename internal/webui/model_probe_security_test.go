package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestModelProbeBlocksSSRFRedirectsAndLeaks(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "probe-security.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const storedGeminiKey = "STORED-GEMINI-KEY-CANARY-67890"
	const internalCanary = "INTERNAL-SERVICE-CANARY-918"

	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		if r.URL.Path == "/redirect/models" {
			http.Redirect(w, r, "http://127.0.0.1:1/secret", http.StatusFound)
			return
		}
		http.Error(w, internalCanary, http.StatusInternalServerError)
	}))
	defer internalSrv.Close()

	// Closed loopback port to simulate connection refused with stored Gemini key.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedURL := "http://" + ln.Addr().String()
	_ = ln.Close()

	if _, err := st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "gemini",
		BaseURL:      closedURL,
		APIKey:       storedGeminiKey,
		DefaultModel: "gemini-2.5-pro",
	}); err != nil {
		t.Fatal(err)
	}

	// Default handler (e.g. --web mode without loopback opt-in): must block all loopback/private/link-local/non-HTTP URLs.
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp}))
	defer srv.Close()

	postProbe := func(baseURL, provider, apiKey string) (int, string) {
		t.Helper()
		payload := map[string]any{
			"providerType": provider,
			"baseUrl":      baseURL,
			"apiKey":       apiKey,
		}
		raw, _ := json.Marshal(payload)
		resp, err := http.Post(srv.URL+"/api/settings/models", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST /api/settings/models: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	// 1. Direct SSRF to internal loopback listener is blocked without contacting it or reflecting body.
	status, body := postProbe(internalSrv.URL+"/internal", "openai", "")
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for loopback SSRF, got %d body=%s", status, body)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal loopback server must not be contacted, got %d hits", internalHits.Load())
	}
	if strings.Contains(body, internalCanary) {
		t.Fatalf("response reflected internal body: %s", body)
	}

	// 2. Link-local, private, non-HTTP, and embedded userinfo URLs are rejected.
	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1:8080/v1",
		"http://192.168.1.1:8080/v1",
		"http://[fe80::1]:8080/v1",
		"file:///etc/passwd",
		"https://user:secret@api.openai.com/v1",
	} {
		status, body = postProbe(badURL, "openai", "")
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400 for %q, got %d body=%s", badURL, status, body)
		}
		if strings.Contains(body, "secret") {
			t.Fatalf("response leaked embedded credential for %q: %s", badURL, body)
		}
	}

	// 3. Stored Gemini API key must never leak on failed probe (default mode).
	status, body = postProbe("", "gemini", "")
	if status == http.StatusOK {
		t.Fatalf("expected failure for closed loopback stored Gemini URL, got 200: %s", body)
	}
	if strings.Contains(body, storedGeminiKey) || strings.Contains(body, "?key=") {
		t.Fatalf("response leaked stored Gemini API key: %s", body)
	}

	// 4. Even with explicit loopback opt-in enabled:
	//    - 302 redirect to another internal host is blocked.
	//    - Internal HTTP 500 body is NOT reflected.
	//    - Connection refused with stored Gemini key does NOT leak the key.
	loopSrv := httptest.NewServer(NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	}))
	defer loopSrv.Close()

	postLoopProbe := func(baseURL, provider string) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"providerType": provider,
			"baseUrl":      baseURL,
		})
		resp, err := http.Post(loopSrv.URL+"/api/settings/models", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST /api/settings/models: %v", err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	// 4a. 302 redirect blocked
	status, body = postLoopProbe(internalSrv.URL+"/redirect", "openai")
	if status != http.StatusBadGateway {
		t.Fatalf("expected 502 for blocked redirect, got %d body=%s", status, body)
	}
	if strings.Contains(body, internalCanary) || strings.Contains(body, "/secret") {
		t.Fatalf("redirect error leaked target or body: %s", body)
	}

	// 4b. Upstream HTTP 500 must not reflect raw body
	status, body = postLoopProbe(internalSrv.URL+"/internal", "openai")
	if status != http.StatusBadGateway {
		t.Fatalf("expected 502 for upstream 500, got %d body=%s", status, body)
	}
	if strings.Contains(body, internalCanary) {
		t.Fatalf("upstream 500 reflected internal body: %s", body)
	}

	// 4c. Closed loopback port with stored Gemini key must not leak key
	status, body = postLoopProbe("", "gemini")
	if status != http.StatusBadGateway {
		t.Fatalf("expected 502 for closed loopback port, got %d body=%s", status, body)
	}
	if strings.Contains(body, storedGeminiKey) || strings.Contains(body, "?key=") {
		t.Fatalf("closed port error leaked stored Gemini key: %s", body)
	}
}
