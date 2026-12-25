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
