package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsLoopbackBindAddr(t *testing.T) {
	tests := []struct {
		addr     string
		loopback bool
		wantErr  bool
	}{
		{"127.0.0.1:4329", true, false},
		{"127.0.0.2:4329", true, false},
		{"[::1]:4329", true, false},
		{"localhost:4329", true, false},
		{"LOCALHOST:4329", true, false},
		{":4329", false, false},
		{"0.0.0.0:4329", false, false},
		{"[::]:4329", false, false},
		{"192.168.1.50:4329", false, false},
		{"10.0.0.2:4329", false, false},
		{"[fe80::1%eth0]:4329", false, false},
		{"my-lan-host.local:4329", false, false},
		{"127.0.0.1", false, true},
		{"127.0.0.1:", false, true},
		{"", false, true},
	}

	for _, tc := range tests {
		got, err := isLoopbackBindAddr(tc.addr)
		if (err != nil) != tc.wantErr {
			t.Errorf("isLoopbackBindAddr(%q) error = %v, wantErr %v", tc.addr, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.loopback {
			t.Errorf("isLoopbackBindAddr(%q) = %v, want %v", tc.addr, got, tc.loopback)
		}
	}
}

func TestResolveWebAuthTokenLoopbackDefault(t *testing.T) {
	var stderr bytes.Buffer
	tok, err := resolveWebAuthToken("127.0.0.1:4329", "", func(string) (string, bool) { return "", false }, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tok != "" {
		t.Fatalf("expected empty token on loopback without explicit config, got %q", tok)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected no stderr output on loopback, got %q", stderr.String())
	}
}

func TestResolveWebAuthTokenNonLoopbackAutoGeneratesOnce(t *testing.T) {
	var stderr bytes.Buffer
	tok, err := resolveWebAuthToken("0.0.0.0:4329", "", func(string) (string, bool) { return "", false }, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tok) < 40 {
		t.Fatalf("expected 32-byte base64url random token (>=40 chars), got len=%d", len(tok))
	}
	out := stderr.String()
	if strings.Count(out, tok) != 1 {
		t.Fatalf("expected generated token printed exactly once to stderr, got %q", out)
	}

	// Second generation should produce a distinct random token.
	var stderr2 bytes.Buffer
	tok2, err := resolveWebAuthToken(":4329", "", func(string) (string, bool) { return "", false }, &stderr2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tok2 == tok {
		t.Fatalf("expected distinct random tokens across calls")
	}
}

func TestResolveWebAuthTokenFromEnvAndValidation(t *testing.T) {
	validEnv := func(k string) (string, bool) {
		if k == envWebAuthToken {
			return "super-secret-lan-token-2026", true
		}
		return "", false
	}
	var stderr bytes.Buffer
	tok, err := resolveWebAuthToken("0.0.0.0:4329", "", validEnv, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tok != "super-secret-lan-token-2026" {
		t.Fatalf("got token %q, want env token", tok)
	}
	if stderr.Len() != 0 {
		t.Fatalf("explicit env token must not be printed to stderr, got %q", stderr.String())
	}

	// Explicitly empty or weak tokens must be rejected even on loopback.
	for _, bad := range []string{"", "   ", "short", "123456789012345", "has space inside token"} {
		badEnv := func(k string) (string, bool) {
			if k == envWebAuthToken {
				return bad, true
			}
			return "", false
		}
		for _, addr := range []string{"0.0.0.0:4329", "127.0.0.1:4329"} {
			if _, err := resolveWebAuthToken(addr, "", badEnv, &stderr); err == nil {
				t.Errorf("expected error for weak/empty env token %q on %s", bad, addr)
			}
		}
	}
}

func TestResolveWebAuthTokenFromFile(t *testing.T) {
	dir := t.TempDir()
	goodFile := filepath.Join(dir, "token.txt")
	if err := os.WriteFile(goodFile, []byte("file-based-operator-token-2026\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	tok, err := resolveWebAuthToken("0.0.0.0:4329", goodFile, func(string) (string, bool) { return "", false }, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tok != "file-based-operator-token-2026" {
		t.Fatalf("got %q, want trimmed token", tok)
	}
	if stderr.Len() != 0 {
		t.Fatalf("token file secret must not be printed to stderr")
	}

	weakFile := filepath.Join(dir, "weak.txt")
	if err := os.WriteFile(weakFile, []byte("too-short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWebAuthToken("0.0.0.0:4329", weakFile, nil, &stderr); err == nil {
		t.Fatalf("expected error for weak token in file")
	}

	if _, err := resolveWebAuthToken("0.0.0.0:4329", filepath.Join(dir, "missing.txt"), nil, &stderr); err == nil {
		t.Fatalf("expected error for missing token file")
	}
}
