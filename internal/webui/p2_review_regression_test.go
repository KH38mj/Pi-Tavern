package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func ensureDeepSeekNativeCatalogForTest(t *testing.T) {
	t.Helper()
	if defs := pirpc.LoadNativeProviderModels(pirpc.SourcePolicy{}, "deepseek"); len(defs) >= 2 {
		return
	}
	pirpc.SetNativeCatalogForTest(map[string][]pirpc.NativeModelDef{
		"deepseek": {
			{
				ID:            "deepseek-flash",
				Name:          "DeepSeek Flash",
				API:           "openai-completions",
				Reasoning:     true,
				Input:         []string{"text"},
				ContextWindow: 1000000,
				MaxTokens:     384000,
			},
			{
				ID:            "deepseek-v4-pro",
				Name:          "DeepSeek V4 Pro",
				API:           "openai-completions",
				Reasoning:     true,
				Input:         []string{"text"},
				ContextWindow: 1000000,
				MaxTokens:     384000,
			},
		},
	})
	t.Cleanup(func() { pirpc.SetNativeCatalogForTest(nil) })
}

// Counter-example for Review Item 1:
// Creating a native deepseek route with only defaultModel=deepseek-v4-pro (or empty model list)
// must inherit locked Pi catalog (deepseek-flash + deepseek-v4-pro with text-only, reasoning=true,
// contextWindow=1000000, maxOutput=384000) and isolate dual-account credentials.
func TestP2Review1NativeProjectionMustNotSynthesizeDefaultModelStub(t *testing.T) {
	ensureDeepSeekNativeCatalogForTest(t)
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r1.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	state, _ := st.GetRoutesState(ctx)
	rDS1, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion:  state.ConfigVersion,
		DisplayName:    "DeepSeek Native DefaultOnly",
		Kind:           "native",
		NativeProvider: "deepseek",
		API:            "openai-completions",
		BaseURL:        "http://127.0.0.1:18080/v1",
		AuthMode:       store.AuthModeRequired,
		DefaultModel:   "deepseek-v4-pro",
		APIKey:         "sk-ds-acct-1",
	})
	if err != nil {
		t.Fatalf("CreateRoute 1: %v", err)
	}
	rDS2, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion:  cfgVer,
		DisplayName:    "DeepSeek Native EmptyList",
		Kind:           "native",
		NativeProvider: "deepseek",
		API:            "openai-completions",
		BaseURL:        "http://127.0.0.1:18081/v1",
		AuthMode:       store.AuthModeRequired,
		APIKey:         "sk-ds-acct-2",
	})
	if err != nil {
		t.Fatalf("CreateRoute 2: %v", err)
	}

	recs, _, cfgVer, err := st.ListRoutesForProjection(ctx)
	if err != nil {
		t.Fatalf("ListRoutesForProjection: %v", err)
	}
	bundle, err := BuildManagedPiProjection(recs, cfgVer)
	if err != nil {
		t.Fatalf("BuildManagedPiProjection: %v", err)
	}

	var doc struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			Models  []struct {
				ID            string   `json:"id"`
				Input         []string `json:"input"`
				Reasoning     bool     `json:"reasoning"`
				ContextWindow int      `json:"contextWindow"`
				MaxTokens     int      `json:"maxTokens"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(bundle.ModelsBytes, &doc); err != nil {
		t.Fatalf("unmarshal models.json: %v", err)
	}
	var authDoc map[string]struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(bundle.AuthBytes, &authDoc); err != nil {
		t.Fatalf("unmarshal auth.json: %v", err)
	}

	for _, tc := range []struct {
		routeID string
		wantKey string
		wantURL string
	}{
		{rDS1.RouteID, "sk-ds-acct-1", "http://127.0.0.1:18080/v1"},
		{rDS2.RouteID, "sk-ds-acct-2", "http://127.0.0.1:18081/v1"},
	} {
		provName := "pt-rt-" + tc.routeID
		prov, ok := doc.Providers[provName]
		if !ok {
			t.Fatalf("missing projected provider %s", provName)
		}
		if prov.BaseURL != tc.wantURL {
			t.Fatalf("%s baseUrl = %q, want %q", provName, prov.BaseURL, tc.wantURL)
		}
		if authDoc[provName].Key != tc.wantKey {
			t.Fatalf("%s auth key = %q, want %q", provName, authDoc[provName].Key, tc.wantKey)
		}
		if len(prov.Models) < 2 {
			t.Fatalf("%s projected native deepseek models count = %d, want >= 2", provName, len(prov.Models))
		}
		var foundV4, foundFlash bool
		for _, m := range prov.Models {
			if m.ID == "deepseek-v4-pro" {
				foundV4 = true
				if !m.Reasoning || m.ContextWindow != 1000000 || m.MaxTokens != 384000 {
					t.Fatalf("%s deepseek-v4-pro capabilities wrong: %+v", provName, m)
				}
				for _, inp := range m.Input {
					if inp == "image" {
						t.Fatalf("%s deepseek-v4-pro must be text-only, got input=%v", provName, m.Input)
					}
				}
			}
			if m.ID == "deepseek-flash" {
				foundFlash = true
			}
		}
		if !foundV4 || !foundFlash {
			t.Fatalf("%s expected both deepseek-v4-pro and deepseek-flash, got foundV4=%v foundFlash=%v", provName, foundV4, foundFlash)
		}
	}
}

// Counter-example for Review Item 2a:
// Empty-catalog native route MUST NOT allow selecting "no-such-model" on POST /api/routes/select.
func TestP2Review2EmptyNativeCatalogRejectsUnknownModelSelect(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r2.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	state, _ := st.GetRoutesState(ctx)
	rNative, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion:  state.ConfigVersion,
		DisplayName:    "Empty Native",
		Kind:           "native",
		NativeProvider: "unknown-empty-native-provider",
		API:            "openai-completions",
		BaseURL:        "http://127.0.0.1:18080/v1",
		AuthMode:       store.AuthModeRequired,
		APIKey:         "sk-empty-native",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}

	h := NewHandlerWithOptions(st, Options{AllowLoopbackUpstream: true})
	if closer, ok := h.(interface{ Close() error }); ok {
		t.Cleanup(func() { _ = closer.Close() })
	}

	body, _ := json.Marshal(map[string]any{
		"configVersion": cfgVer,
		"routeId":       rNative.RouteID,
		"modelId":       "no-such-model",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/routes/select", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/routes/select empty native unknown model status = %d body=%s, want 400 model_not_found", rec.Code, rec.Body.String())
	}
}
