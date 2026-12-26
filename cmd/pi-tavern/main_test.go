package main

import "testing"

func TestIsLoopbackListenAddr(t *testing.T) {
	allowed := []string{
		"127.0.0.1:4329",
		"127.0.0.2:4329",
		"[::1]:4329",
		"localhost:4329",
		"LOCALHOST.:4329",
	}
	for _, addr := range allowed {
		if !isLoopbackListenAddr(addr) {
			t.Errorf("isLoopbackListenAddr(%q) = false, want true", addr)
		}
	}

	blocked := []string{
		":4329",
		"0.0.0.0:4329",
		"[::]:4329",
		"192.168.1.10:4329",
		"10.0.0.5:4329",
		"example.com:4329",
		"not-an-addr",
		"",
	}
	for _, addr := range blocked {
		if isLoopbackListenAddr(addr) {
			t.Errorf("isLoopbackListenAddr(%q) = true, want false", addr)
		}
	}
}

func TestResolveAllowLoopbackUpstreamDefaults(t *testing.T) {
	// Desktop mode and loopback-bound --web dev servers keep explicitly configured
	// local LLM endpoints (Ollama/LM Studio) usable without extra flags.
	for _, addr := range []string{"", "127.0.0.1:4329", "[::1]:4329", "localhost:4329"} {
		if !resolveAllowLoopbackUpstream(addr, false) {
			t.Errorf("resolveAllowLoopbackUpstream(%q, false) = false, want true", addr)
		}
	}
	// Non-loopback binds stay blocked by default and honor the explicit operator flag.
	for _, addr := range []string{"0.0.0.0:4329", ":4329", "192.168.1.50:4329", "[::]:4329"} {
		if resolveAllowLoopbackUpstream(addr, false) {
			t.Errorf("resolveAllowLoopbackUpstream(%q, false) = true, want false", addr)
		}
		if !resolveAllowLoopbackUpstream(addr, true) {
			t.Errorf("resolveAllowLoopbackUpstream(%q, true) = false, want true (explicit flag)", addr)
		}
	}
}
