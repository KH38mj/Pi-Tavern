package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// Counter-example for Review Item 2b:
// Native route with defaultModel in Direct mode must reject unknown bare ID and full route ID overrides.
func TestP2Review2NativeRouteDirectRejectsUnknownOverrides(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"should-not-happen\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rNat, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion:  state.ConfigVersion,
		DisplayName:    "Native DS",
		Kind:           "native",
		NativeProvider: "deepseek",
		API:            "openai-completions",
		BaseURL:        srv.URL + "/v1",
		AuthMode:       store.AuthModeRequired,
		DefaultModel:   "deepseek-v4-pro",
		APIKey:         "sk-nat",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rNat.RouteID,
		ModelID:       "deepseek-v4-pro",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	for _, override := range []string{"no-such-bare-model", "pt-rt-" + rNat.RouteID + "/no-such-full-model"} {
		err := eng.RunTurn(ctx, sess.ID, override, false, func(StreamEvent) {})
		if !errors.Is(err, store.ErrModelNotFound) {
			t.Fatalf("override %q err = %v, want ErrModelNotFound", override, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits = %d, want 0", hits.Load())
	}
}

// Counter-example for Review Item 3:
// Historical image sent on vision Route B must NOT be resent when switched to text-only Route A.
func TestP2Review3HistoricalImageNotResentToTextOnlyRoute(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var mu sync.Mutex
	var capturedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok reply\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Text Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/a/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		Models:        []store.CustomModelSpec{{ID: "shared-model", Vision: false}},
		APIKey:        "sk-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Vision Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/b/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		Models:        []store.CustomModelSpec{{ID: "shared-model", Vision: true}},
		APIKey:        "sk-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}

	// Select B (vision) and send PNG turn.
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rB.RouteID,
		ModelID:       "shared-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute B: %v", err)
	}
	pngData := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	imgState, _ := json.Marshal(map[string]any{
		"images": []store.MediaAttachment{{MimeType: "image/png", Data: pngData}},
	})
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn with png", string(imgState)); err != nil {
		t.Fatalf("AppendTurn image: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn on B: %v", err)
	}

	// Switch to A (text-only) and send text-only turn.
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: selRes.ConfigVersion,
		RouteID:       rA.RouteID,
		ModelID:       "shared-model",
	}); err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "follow-up text only", ""); err != nil {
		t.Fatalf("AppendTurn text: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn on A: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 2 {
		t.Fatalf("capturedBodies len = %d, want 2", len(capturedBodies))
	}
	if !strings.Contains(capturedBodies[0], pngData) {
		t.Fatalf("Route B should have received PNG data")
	}
	bodyA := capturedBodies[1]
	if strings.Contains(bodyA, "image_url") || strings.Contains(bodyA, "data:image/") || strings.Contains(bodyA, pngData) {
		t.Fatalf("text-only Route A must NOT receive historical image payload, got: %s", bodyA)
	}

	// Verify archive still preserves original PNG on turn 1.
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	foundOrigPNG := false
	for _, turn := range turns {
		for _, im := range store.ExtractTurnImages(turn.StateJSON) {
			if im.Data == pngData {
				foundOrigPNG = true
			}
		}
	}
	if !foundOrigPNG {
		t.Fatalf("original PNG in archive was corrupted or lost")
	}
}

// Counter-example for Review Item 4:
// Direct HTTP must enforce model maxOutput (clamping 2048 -> 512) and model contextWindow (4096 vs 65536).
func TestP2Review4DirectEnforcesModelMaxOutputAndContextWindow(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var mu sync.Mutex
	var maxTokensSeen []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		maxTokensSeen = append(maxTokensSeen, body.MaxTokens)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	// Save two presets: max_tokens=256 and max_tokens=2048.
	v256, v2048 := 256, 2048
	if _, err := st.UpsertParsedPreset(ctx, &card.ParsedPreset{Name: "p256", Sampling: card.PresetSampling{MaxTokens: &v256}}); err != nil {
		t.Fatalf("UpsertParsedPreset 256: %v", err)
	}
	if _, err := st.UpsertParsedPreset(ctx, &card.ParsedPreset{Name: "p2048", Sampling: card.PresetSampling{MaxTokens: &v2048}}); err != nil {
		t.Fatalf("UpsertParsedPreset 2048: %v", err)
	}

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	cfg.ActivePresetName = "p256"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	state, _ := st.GetRoutesState(ctx)
	rCap, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Capped Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "small-win",
		Models: []store.CustomModelSpec{
			{ID: "small-win", ContextWindow: 4096, MaxOutput: 512},
			{ID: "large-win", ContextWindow: 65536, MaxOutput: 512},
		},
		APIKey: "sk-cap",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rCap.RouteID,
		ModelID:       "small-win",
	})
	if err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	// Part 4A: preset 256 -> sends 256; preset 2048 -> must clamp to 512!
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn 256: %v", err)
	}
	cfg.ActivePresetName = "p2048"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings p2048: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn 2048: %v", err)
	}

	mu.Lock()
	gotMax := append([]int(nil), maxTokensSeen...)
	mu.Unlock()
	if len(gotMax) != 2 || gotMax[0] != 256 || gotMax[1] != 512 {
		t.Fatalf("Direct max_tokens sent = %v, want [256 512]", gotMax)
	}

	// Part 4B: long input (~1450x " 195 692 847 935") must be rejected on 4096-window model with 0 extra packets,
	// and succeed on 65536-window model.
	longInput := strings.Repeat(" 195 692 847 935", 1450)
	if _, err := st.AppendTurn(ctx, sess.ID, "user", longInput, ""); err != nil {
		t.Fatalf("AppendTurn long: %v", err)
	}
	err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
	if !errors.Is(err, contextbudget.ErrLocal) {
		t.Fatalf("4096-window long input err = %v, want contextbudget.ErrLocal", err)
	}
	mu.Lock()
	afterSmall := len(maxTokensSeen)
	mu.Unlock()
	if afterSmall != 2 {
		t.Fatalf("4096-window overflow sent packet! count=%d want 2", afterSmall)
	}

	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: selRes.ConfigVersion,
		RouteID:       rCap.RouteID,
		ModelID:       "large-win",
	}); err != nil {
		t.Fatalf("SelectRoute large-win: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("65536-window long input should succeed, got: %v", err)
	}
}

// Counter-example for Review Item 5:
// Direct Chat 400 requiring /v1/responses -> fallback Responses 200 -> done.turnRoute.api must be "openai-responses".
func TestP2Review5DirectFallbackReportsActualProtocol(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"message":"This model requires /v1/responses endpoint"}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"from-responses\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Fallback Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "fb-model",
		APIKey:        "sk-fb",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "fb-model",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	var doneRoute *TurnRouteMeta
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "done" {
			doneRoute = ev.TurnRoute
		}
	}); err != nil {
		t.Fatalf("RunTurn fallback: %v", err)
	}
	if doneRoute == nil {
		t.Fatalf("expected done.turnRoute")
	}
	if doneRoute.API != "openai-responses" {
		t.Fatalf("done.turnRoute.api = %q, want %q", doneRoute.API, "openai-responses")
	}
	if doneRoute.ConfiguredAPI != "openai-completions" || !doneRoute.FallbackUsed {
		t.Fatalf("expected configuredApi=openai-completions fallbackUsed=true, got %+v", doneRoute)
	}
}

// Review Item 2c: Opaque slash model IDs, cross-route override, and legacy compat remain intact.
func TestP2Review2OpaqueSlashAndCrossRouteAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var mu sync.Mutex
	var gotModels []string
	var gotAuths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotModels = append(gotModels, body.Model)
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Opaque A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/a/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "openrouter/anthropic/claude-sonnet-4",
		Models:        []store.CustomModelSpec{{ID: "openrouter/anthropic/claude-sonnet-4"}},
		APIKey:        "sk-opaque-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Cross B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/b/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "vendor/model-b",
		Models:        []store.CustomModelSpec{{ID: "vendor/model-b"}},
		APIKey:        "sk-cross-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "openrouter/anthropic/claude-sonnet-4",
	}); err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}

	// 1) Bare opaque slash model ID on active Route A.
	if err := eng.RunTurn(ctx, sess.ID, "openrouter/anthropic/claude-sonnet-4", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("opaque slash bare model failed: %v", err)
	}
	// 2) Cross-route full override pt-rt-<rB>/vendor/model-b must use Route B's auth.
	if err := eng.RunTurn(ctx, sess.ID, "pt-rt-"+rB.RouteID+"/vendor/model-b", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("cross-route full override failed: %v", err)
	}
	// 3) Cross-route unknown model must be rejected with 0 extra packets.
	if err := eng.RunTurn(ctx, sess.ID, "pt-rt-"+rB.RouteID+"/no-such-b", false, func(StreamEvent) {}); !errors.Is(err, store.ErrModelNotFound) {
		t.Fatalf("cross-route unknown err = %v, want ErrModelNotFound", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotModels) != 2 || gotModels[0] != "openrouter/anthropic/claude-sonnet-4" || gotModels[1] != "vendor/model-b" {
		t.Fatalf("gotModels = %v", gotModels)
	}
	if len(gotAuths) != 2 || gotAuths[0] != "Bearer sk-opaque-a" || gotAuths[1] != "Bearer sk-cross-b" {
		t.Fatalf("gotAuths = %v", gotAuths)
	}
}

// Review Item 3b: Incompatible current user image on send/retry/regenerate is rejected with
// ErrCapabilityUnsupported (0 packets, archive intact), while tool continuation strips historical images.
func TestP2Review3IncompatibleImageRejectAndToolContinuationStrip(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var mu sync.Mutex
	var capturedBodies []string
	var step int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		curStep := step
		step++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "/a/") && curStep == 1 {
			// Tool call on Route A step 1 -> forces continuation packet on Route A step 2.
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"recall_history\",\"arguments\":\"{\\\"start_floor\\\":1,\\\"end_floor\\\":2}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok reply\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Text Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/a/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		Models:        []store.CustomModelSpec{{ID: "shared-model", Vision: false}},
		APIKey:        "sk-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Vision Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/b/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		Models:        []store.CustomModelSpec{{ID: "shared-model", Vision: true}},
		APIKey:        "sk-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}

	// Turn 1 on vision Route B with PNG.
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rB.RouteID,
		ModelID:       "shared-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute B: %v", err)
	}
	pngData := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	imgState, _ := json.Marshal(map[string]any{
		"images": []store.MediaAttachment{{MimeType: "image/png", Data: pngData}},
	})
	imgTurn, err := st.AppendTurn(ctx, sess.ID, "user", "vision turn with png", string(imgState))
	if err != nil {
		t.Fatalf("AppendTurn image: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn B: %v", err)
	}

	// Switch to text-only Route A.
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: selRes.ConfigVersion,
		RouteID:       rA.RouteID,
		ModelID:       "shared-model",
	}); err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}

	// 1) Text-only turn triggering tool continuation: both step 1 & step 2 must strip historical PNG.
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "text follow-up with tool", ""); err != nil {
		t.Fatalf("AppendTurn text: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn A tool continuation: %v", err)
	}

	// 2) Incompatible current user turn with PNG on text-only Route A -> must reject with store.ErrCapabilityUnsupported and 0 new packets.
	badImgTurn, err := st.AppendTurn(ctx, sess.ID, "user", "bad image on text-only", string(imgState))
	if err != nil {
		t.Fatalf("AppendTurn bad image: %v", err)
	}
	mu.Lock()
	beforeReject := len(capturedBodies)
	mu.Unlock()
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); !errors.Is(err, store.ErrCapabilityUnsupported) {
		t.Fatalf("incompatible image on text-only err = %v, want store.ErrCapabilityUnsupported", err)
	}
	// Retry (reuseTurnId) on incompatible image user turn -> also rejected with 0 packets.
	reuseCtx := WithTurnReuse(ctx, TurnReuseTarget{
		SessionID: sess.ID,
		TurnID:    badImgTurn.ID,
		Version:   TurnReuseVersion(*badImgTurn),
	})
	if err := eng.RunTurn(reuseCtx, sess.ID, "", false, func(StreamEvent) {}); !errors.Is(err, store.ErrCapabilityUnsupported) {
		t.Fatalf("retry (reuseTurnId) image turn on text-only err = %v, want store.ErrCapabilityUnsupported", err)
	}
	// Regenerate on incompatible image user turn -> also rejected with 0 packets.
	if err := eng.RunTurn(ctx, sess.ID, "", true, func(StreamEvent) {}); !errors.Is(err, store.ErrCapabilityUnsupported) {
		t.Fatalf("regenerate image turn on text-only err = %v, want store.ErrCapabilityUnsupported", err)
	}
	_ = imgTurn

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != beforeReject || beforeReject != 3 {
		t.Fatalf("capturedBodies len = %d (beforeReject=%d), want 3 (1 on B + 2 on A tool loop)", len(capturedBodies), beforeReject)
	}
	for i := 1; i < 3; i++ {
		if strings.Contains(capturedBodies[i], "image_url") || strings.Contains(capturedBodies[i], "data:image/") || strings.Contains(capturedBodies[i], pngData) {
			t.Fatalf("Route A packet %d leaked historical image: %s", i, capturedBodies[i])
		}
	}
}

// Review Item 5b: Normal (no fallback) and failure controls for done.turnRoute protocol receipt.
func TestP2Review5ProtocolReceiptNormalAndFailureControls(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var failBoth atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failBoth.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"message":"both endpoints failed"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"direct-chat-ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Normal Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "norm-model",
		APIKey:        "sk-norm",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "norm-model",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	// Normal control: no fallback.
	var doneRoute *TurnRouteMeta
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "done" {
			doneRoute = ev.TurnRoute
		}
	}); err != nil {
		t.Fatalf("normal RunTurn: %v", err)
	}
	if doneRoute == nil || doneRoute.API != "openai-completions" || doneRoute.ConfiguredAPI != "openai-completions" || doneRoute.FallbackUsed {
		t.Fatalf("normal control done.turnRoute mismatch: %+v", doneRoute)
	}

	// Failure control: both endpoints fail -> error, no done event, 0 new assistant commits.
	beforeTurns, _ := st.ListTurns(ctx, sess.ID)
	failBoth.Store(true)
	gotDone := false
	err = eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "done" {
			gotDone = true
		}
	})
	if err == nil {
		t.Fatalf("expected failure control to return error")
	}
	if gotDone {
		t.Fatalf("failure control must not emit done event")
	}
	afterTurns, _ := st.ListTurns(ctx, sess.ID)
	if len(afterTurns) != len(beforeTurns) {
		t.Fatalf("failure control committed turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
	}
}
