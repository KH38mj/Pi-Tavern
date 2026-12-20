//go:build windows && amd64

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWebViewRegistrationFallback(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "159.0.4402.55")
	makePair := func(version string) string {
		dir := filepath.Join(root, version)
		for _, file := range webViewFiles(dir) {
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("unsigned"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	allow := func(string, string) bool { return true }
	find := func(reg string) string { return replacementWebView(root, reg, allow) }
	for _, name := range []string{"159.0.4402.54", "159.0.4402.072", "159.0.4402.99-temp", "159.0.4402.71.5"} {
		makePair(name)
	}
	if find(stale) != "" {
		t.Fatal("downgrade or malformed version")
	}
	dir := makePair("159.0.4402.72")
	if find(stale) != dir {
		t.Fatal("did not recover stale registration")
	}
	for _, bad := range []string{"", dir, filepath.Join(filepath.Dir(root), filepath.Base(stale)), filepath.Join(root, "temp")} {
		if find(bad) != "" {
			t.Fatalf("unexpected replacement: %s", bad)
		}
	}
	if replacementWebView(root, stale, verifiedComponent) != "" {
		t.Fatal("unsigned files accepted")
	}
	if replacementWebView(root, stale, func(p, v string) bool { return filepath.Ext(p) == ".exe" }) != "" {
		t.Fatal("unverified DLL accepted")
	}
	newer := makePair("159.0.4402.100")
	if find(stale) != newer {
		t.Fatal("version order")
	}
	if replacementWebView(root, stale, func(p, v string) bool { return v != "159.0.4402.100" }) != "" {
		t.Fatal("downgraded after verification failure")
	}
	if err := os.Remove(webViewFiles(newer)[1]); err != nil {
		t.Fatal(err)
	}
	if find(stale) != "" {
		t.Fatal("incomplete update")
	}
}

func TestInstalledWebViewPair(t *testing.T) {
	if os.Getenv("PI_TAVERN_TEST_WEBVIEW") != "1" {
		t.Skip("set PI_TAVERN_TEST_WEBVIEW=1 to inspect installed system WebView2")
	}
	pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX86, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := replacementWebView(filepath.Join(pf, webViewRoot), filepath.Join(pf, webViewRoot, "1.0.0.0"), func(p, v string) bool {
		ok := verifiedComponent(p, v) && !verifiedComponent(p, "1.0.0.0")
		t.Log(filepath.Base(p), v, ok)
		return ok
	})
	if dir == "" {
		t.Fatal("no verified system WebView2 pair")
	}
}

func TestPreserveExplicitWebView(t *testing.T) {
	t.Setenv(webViewOverride, "explicit-choice")
	restore := prepareWebView()
	if os.Getenv(webViewOverride) != "explicit-choice" {
		t.Fatal("overrode explicit runtime")
	}
	restore()
	if os.Getenv(webViewOverride) != "explicit-choice" {
		t.Fatal("cleared explicit runtime")
	}
}
