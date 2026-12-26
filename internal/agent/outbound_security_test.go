package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

// newLoopbackTestEngine creates an Engine with loopback upstreams explicitly enabled
// for existing unit tests that run local httptest.NewServer mock LLM upstreams.
func newLoopbackTestEngine(st *store.Store) *Engine {
	e := NewEngine(st)
	e.SetAllowLoopbackUpstream(true)
	return e
}

func TestValidateOutboundURLAndIPPolicy(t *testing.T) {
	e := NewEngine(nil)

	blockedCases := []struct {
		name    string
		url     string
		wantErr error
	}{
		{"empty", "", ErrInvalidOutboundURL},
		{"file_scheme", "file:///etc/passwd", ErrInvalidOutboundURL},
		{"ftp_scheme", "ftp://example.com/v1", ErrInvalidOutboundURL},
		{"gopher_scheme", "gopher://127.0.0.1:6379/_INFO", ErrInvalidOutboundURL},
		{"javascript_scheme", "javascript:alert(1)", ErrInvalidOutboundURL},
		{"opaque_http", "http:example.com/v1", ErrInvalidOutboundURL},
		{"missing_host", "https:///v1", ErrInvalidOutboundURL},
		{"embedded_userinfo", "https://user:pass@api.openai.com/v1", ErrInvalidOutboundURL},
		{"embedded_user_only", "https://secret@api.openai.com/v1", ErrInvalidOutboundURL},
		{"loopback_v4", "http://127.0.0.1:11434/v1", ErrOutboundBlocked},
		{"loopback_v4_alt", "http://127.0.0.2:8080/v1", ErrOutboundBlocked},
		{"loopback_v6", "http://[::1]:11434/v1", ErrOutboundBlocked},
		{"localhost", "http://localhost:11434/v1", ErrOutboundBlocked},
		{"localhost_sub", "http://ollama.localhost:11434/v1", ErrOutboundBlocked},
		{"localhost_dot", "http://localhost.:11434/v1", ErrOutboundBlocked},
		{"unspecified_v4", "http://0.0.0.0:8080/v1", ErrOutboundBlocked},
		{"unspecified_v6", "http://[::]:8080/v1", ErrOutboundBlocked},
		{"link_local_metadata", "http://169.254.169.254/latest/meta-data", ErrOutboundBlocked},
		{"link_local_v6", "http://[fe80::1]:8080/v1", ErrOutboundBlocked},
		{"private_10", "http://10.0.0.1:8080/v1", ErrOutboundBlocked},
		{"private_172", "http://172.16.0.1:8080/v1", ErrOutboundBlocked},
		{"private_192", "http://192.168.1.1:8080/v1", ErrOutboundBlocked},
		{"private_ula_v6", "http://[fc00::1]:8080/v1", ErrOutboundBlocked},
		{"multicast_v4", "http://224.0.0.1:8080/v1", ErrOutboundBlocked},
		{"multicast_v6", "http://[ff02::1]:8080/v1", ErrOutboundBlocked},
		{"cgnat", "http://100.64.0.1:8080/v1", ErrOutboundBlocked},
		{"ipv4_mapped_loopback", "http://[::ffff:127.0.0.1]:8080/v1", ErrOutboundBlocked},
		{"ipv4_mapped_metadata", "http://[::ffff:169.254.169.254]/latest", ErrOutboundBlocked},
		{"ipv4_mapped_private", "http://[::ffff:10.0.0.1]:8080/v1", ErrOutboundBlocked},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.validateOutboundURL(tc.url); !errors.Is(err, tc.wantErr) {
				t.Fatalf("validateOutboundURL(%q) err=%v, want %v", tc.url, err, tc.wantErr)
			}
		})
	}

	// Valid public HTTPS/HTTP URLs pass URL validation.
	for _, okURL := range []string{
		"https://api.openai.com/v1",
		"https://generativelanguage.googleapis.com",
		"http://93.184.216.34/v1",
	} {
		if _, err := e.validateOutboundURL(okURL); err != nil {
			t.Fatalf("expected %q to pass validation, got %v", okURL, err)
		}
	}

	// Explicit loopback-only opt-in permits 127.0.0.1 / ::1 / localhost,
	// while still rejecting private, link-local, unspecified, and multicast targets.
	eLoop := newLoopbackTestEngine(nil)
	for _, okURL := range []string{
		"http://127.0.0.1:11434/v1",
		"http://[::1]:11434/v1",
		"http://localhost:11434/v1",
	} {
		if _, err := eLoop.validateOutboundURL(okURL); err != nil {
			t.Fatalf("loopback opt-in should allow %q, got %v", okURL, err)
		}
	}
	for _, stillBlocked := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1:8080/v1",
		"http://192.168.1.1:8080/v1",
		"http://0.0.0.0:8080/v1",
		"http://[fe80::1]:8080/v1",
		"http://224.0.0.1:8080/v1",
		"file:///etc/passwd",
		"https://user:pass@127.0.0.1:11434/v1",
	} {
		if _, err := eLoop.validateOutboundURL(stillBlocked); err == nil {
			t.Fatalf("loopback opt-in must still block %q", stillBlocked)
		}
	}
}

func TestSafeDialContextBlocksDNSRebinding(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		ips  []netip.Addr
	}{
		{"rebind_loopback", []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"rebind_metadata", []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
		{"rebind_private", []netip.Addr{netip.MustParseAddr("10.0.0.5")}},
		{"rebind_mixed_public_and_private", []netip.Addr{
			netip.MustParseAddr("93.184.216.34"),
			netip.MustParseAddr("192.168.1.10"),
		}},
		{"rebind_ipv4_mapped_loopback", []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngine(nil)
			e.lookupIP = func(context.Context, string, string) ([]netip.Addr, error) {
				return tc.ips, nil
			}
			_, err := e.FetchModels(ctx, store.AppSettings{
				ProviderType: "openai",
				BaseURL:      "http://rebind.example.test/v1",
				APIKey:       "SECRET-REBIND-KEY-12345",
			})
			if !errors.Is(err, ErrOutboundBlocked) {
				t.Fatalf("expected ErrOutboundBlocked for %s, got %v", tc.name, err)
			}
			if strings.Contains(err.Error(), "SECRET-REBIND-KEY-12345") {
				t.Fatalf("error leaked API key: %v", err)
			}
		})
	}
}

func TestDirectStreamingCallersValidateBaseURL(t *testing.T) {
	ctx := context.Background()
	e := NewEngine(nil)
	badURLs := []string{
		"file:///etc/passwd",
		"https://user:pass@api.example.com/v1",
		"http://169.254.169.254/latest",
		"http://127.0.0.1:11434/v1",
	}
	msgs := []chatMsg{{Role: "user", Content: "hi"}}
	for _, u := range badURLs {
		cfg := store.AppSettings{BaseURL: u, APIKey: "sk-secret"}
		if _, _, _, err := e.streamOpenAIOnce(ctx, cfg, "m", msgs, false, func(string) {}, nil); err == nil {
			t.Fatalf("streamOpenAIOnce should reject %q", u)
		}
		if _, _, _, err := e.streamGeminiOnce(ctx, cfg, "m", msgs, false, func(string) {}, nil); err == nil {
			t.Fatalf("streamGeminiOnce should reject %q", u)
		}
		if _, _, _, err := e.streamOpenAIResponsesOnce(ctx, cfg, "m", msgs, false, func(string) {}, nil); err == nil {
			t.Fatalf("streamOpenAIResponsesOnce should reject %q", u)
		}
	}
}

func TestFetchModelsBlocks302RedirectToInternalHost(t *testing.T) {
	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		http.Error(w, "INTERNAL-SERVICE-CANARY-918", http.StatusInternalServerError)
	}))
	defer internalSrv.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalSrv.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()

	// Even when loopback opt-in is enabled, CheckRedirect must block 302 redirects.
	e := newLoopbackTestEngine(nil)
	_, err := e.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      redirector.URL + "/v1",
		APIKey:       "REDIRECT-SECRET-KEY-999",
	})
	if !errors.Is(err, ErrOutboundRedirectBlocked) {
		t.Fatalf("expected ErrOutboundRedirectBlocked, got %v", err)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("redirect target should never be contacted, got %d hits", internalHits.Load())
	}
	if strings.Contains(err.Error(), "INTERNAL-SERVICE-CANARY-918") || strings.Contains(err.Error(), "REDIRECT-SECRET-KEY-999") {
		t.Fatalf("redirect error leaked sensitive data: %v", err)
	}
}

func TestFetchModelsGeminiHeaderOnlyAuthAndNoErrorLeak(t *testing.T) {
	const geminiKey = "STORED-GEMINI-KEY-CANARY-67890"
	var gotQuery, gotGoogHeader, gotAuthHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotGoogHeader = r.Header.Get("x-goog-api-key")
		gotAuthHeader = r.Header.Get("Authorization")
		if strings.Contains(r.URL.Path, "/fail") {
			http.Error(w, "INTERNAL-SERVICE-CANARY-918", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-pro"}]}`)
	}))
	defer srv.Close()

	e := newLoopbackTestEngine(nil)
	models, err := e.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "gemini",
		BaseURL:      srv.URL,
		APIKey:       geminiKey,
	})
	if err != nil || len(models) != 1 || models[0] != "gemini-2.5-pro" {
		t.Fatalf("unexpected gemini FetchModels result: models=%v err=%v", models, err)
	}
	if gotQuery != "" || strings.Contains(gotQuery, geminiKey) {
		t.Fatalf("gemini FetchModels must not send ?key= query param, got RawQuery=%q", gotQuery)
	}
	if gotGoogHeader != geminiKey || gotAuthHeader != "Bearer "+geminiKey {
		t.Fatalf("gemini FetchModels missing header auth: x-goog-api-key=%q Authorization=%q", gotGoogHeader, gotAuthHeader)
	}

	// Non-2xx response must not reflect raw internal body.
	_, err = e.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "gemini",
		BaseURL:      srv.URL + "/fail",
		APIKey:       geminiKey,
	})
	if err == nil {
		t.Fatal("expected error for HTTP 500 response")
	}
	if strings.Contains(err.Error(), "INTERNAL-SERVICE-CANARY-918") {
		t.Fatalf("FetchModels reflected raw upstream body: %v", err)
	}
	if strings.Contains(err.Error(), geminiKey) {
		t.Fatalf("FetchModels leaked API key: %v", err)
	}

	// Connection refused to a closed loopback port must not leak API key or ?key=.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	_, err = e.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "gemini",
		BaseURL:      "http://" + closedAddr,
		APIKey:       geminiKey,
	})
	if err == nil {
		t.Fatal("expected error for closed port")
	}
	if strings.Contains(err.Error(), geminiKey) || strings.Contains(err.Error(), "?key=") {
		t.Fatalf("connection error leaked gemini key or query string: %v", err)
	}
}
