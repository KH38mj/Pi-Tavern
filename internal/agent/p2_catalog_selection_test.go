package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func TestP2UnknownModelRejectedWithZeroOutboundRequests(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "declared-m1",
		APIKey:        "sk-route-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "declared-m1",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	err = eng.RunTurn(ctx, sess.ID, "pt-"+rA.RouteID+"/undeclared-model", false, func(StreamEvent) {})
	if !errors.Is(err, store.ErrModelNotFound) {
		t.Fatalf("RunTurn unknown model err = %v, want ErrModelNotFound", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits = %d, want 0", hits.Load())
	}
}

func TestP2DirectModeRejectsImageWhenModelDeclaresNoVision(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Text Only Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "text-only",
		Models:        []store.CustomModelSpec{{ID: "text-only", Vision: false}},
		APIKey:        "sk-text-only",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "text-only",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	imgState, _ := json.Marshal(map[string]any{
		"images": []store.MediaAttachment{{
			MimeType: "image/png",
			Data:     "iVBORw0KGgo=",
		}},
	})
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "look at this image", string(imgState)); err != nil {
		t.Fatalf("AppendTurn image: %v", err)
	}

	err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
	if !errors.Is(err, store.ErrCapabilityUnsupported) {
		t.Fatalf("RunTurn vision unsupported err = %v, want ErrCapabilityUnsupported", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits = %d, want 0", hits.Load())
	}
}

func TestP2StreamEmitsTurnRouteMetaOnRunStartedAndDone(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Route meta confirmed.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Alpha Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-alpha",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "shared-model",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	var startedMeta, doneMeta *TurnRouteMeta
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "run_started" {
			startedMeta = ev.TurnRoute
		}
		if ev.Type == "done" {
			doneMeta = ev.TurnRoute
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	for label, meta := range map[string]*TurnRouteMeta{"run_started": startedMeta, "done": doneMeta} {
		if meta == nil {
			t.Fatalf("%s missing TurnRoute metadata", label)
		}
		if meta.RouteID != rA.RouteID || meta.RouteName != "Alpha Route" || meta.ModelID != "shared-model" || meta.API != "openai-completions" || meta.RuntimeMode != "direct" {
			t.Fatalf("%s TurnRoute mismatch: %+v", label, *meta)
		}
	}
}

func TestP2DualSessionInterleavingFreezesRoutePerTurn(t *testing.T) {
	ctx := context.Background()
	st, eng, sess1 := newAgentRouteTestEnv(t)

	sess2, err := st.CreateSession(ctx, "sess-p2-second", "p1-card", "Second Session", "Hello traveler", `{"hp":10}`)
	if err != nil {
		t.Fatalf("CreateSession sess2: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess2.ID, "user", "second session turn", ""); err != nil {
		t.Fatalf("AppendTurn sess2: %v", err)
	}

	aStep1Done := make(chan struct{})
	releaseAStep2 := make(chan struct{})
	var hitsA, hitsB atomic.Int32
	var badAuthA, badAuthB atomic.Bool

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-route-a" {
			badAuthA.Store(true)
		}
		n := hitsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a1\",\"type\":\"function\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"ops\\\":[{\\\"op\\\":\\\"set\\\",\\\"path\\\":\\\"hp\\\",\\\"value\\\":25}]}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			close(aStep1Done)
			return
		}
		<-releaseAStep2
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Reply from Route A.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-route-b" {
			badAuthB.Store(true)
		}
		hitsB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Reply from Route B.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srvB.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srvA.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-route-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srvB.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-route-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "shared-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	var wg sync.WaitGroup
	var err1 error
	wg.Add(1)
	go func() {
		defer wg.Done()
		err1 = eng.RunTurn(ctx, sess1.ID, "", false, func(StreamEvent) {})
	}()

	// Wait for Session 1 to complete step 1 on Route A and pause on step 2.
	<-aStep1Done

	// Switch active selection to Route B while Session 1 is mid-turn.
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rB.RouteID,
		ModelID:       "shared-model",
	}); err != nil {
		t.Fatalf("SelectRoute B: %v", err)
	}

	// Run Session 2 to completion on Route B.
	if err := eng.RunTurn(ctx, sess2.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn sess2: %v", err)
	}

	// Release Session 1 step 2 and verify it stays frozen on Route A.
	close(releaseAStep2)
	wg.Wait()
	if err1 != nil {
		t.Fatalf("RunTurnStream sess1: %v", err1)
	}

	if hitsA.Load() != 2 || badAuthA.Load() {
		t.Fatalf("Route A hits=%d badAuth=%v, want 2/false", hitsA.Load(), badAuthA.Load())
	}
	if hitsB.Load() != 1 || badAuthB.Load() {
		t.Fatalf("Route B hits=%d badAuth=%v, want 1/false", hitsB.Load(), badAuthB.Load())
	}
}

func TestP2DirectNoPresetEnforcesModelMaxOutputAcrossProtocolsFallbackAndContinuation(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var (
		mu       sync.Mutex
		mode     = "tool_once" // tool_once | fallback_responses | gemini
		toolSent = false
		captured []map[string]any
		paths    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		captured = append(captured, body)
		paths = append(paths, r.URL.Path)
		curMode := mode
		emitTool := false
		if curMode == "tool_once" && !toolSent {
			toolSent = true
			emitTool = true
		}
		mu.Unlock()

		if curMode == "fallback_responses" && r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model requires /v1/responses"}}`))
			return
		}
		if r.URL.Path == "/v1/responses" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"RESP_OK\"}\n\n")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			return
		}
		if curMode == "gemini" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"GEM_OK\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if emitTool {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_cap_1\",\"type\":\"function\",\"function\":{\"name\":\"recall_history\",\"arguments\":\"{\\\"start_floor\\\":1,\\\"end_floor\\\":2}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"CHAT_OK\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	cfg.ActivePresetName = ""
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	state, _ := st.GetRoutesState(ctx)
	cfgVer := state.ConfigVersion

	rChat, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Direct Cap Chat",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "cap-512",
		Models: []store.CustomModelSpec{
			{ID: "cap-512", ContextWindow: 65536, MaxOutput: 512},
			{ID: "cap-260k", ContextWindow: 262144, MaxOutput: 260000},
		},
		APIKey: "sk-cap-chat",
	})
	if err != nil {
		t.Fatalf("CreateRoute chat: %v", err)
	}
	rGem, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Direct Cap Gemini",
		Kind:          "custom",
		API:           "google-generative-ai",
		BaseURL:       srv.URL + "/v1beta",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "gemini-cap-512",
		Models:        []store.CustomModelSpec{{ID: "gemini-cap-512", ContextWindow: 65536, MaxOutput: 512}},
		APIKey:        "sk-cap-gem",
	})
	if err != nil {
		t.Fatalf("CreateRoute gemini: %v", err)
	}
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rChat.RouteID,
		ModelID:       "cap-512",
	})
	if err != nil {
		t.Fatalf("SelectRoute chat: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	// 1. No preset, OpenAI Chat + tool continuation: BOTH step 1 & step 2 must send max_tokens=512.
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn no preset tool continuation: %v", err)
	}
	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 chat packets (initial + continuation), got %d", len(captured))
	}
	for i, reqBody := range captured {
		if got, ok := reqBody["max_tokens"].(float64); !ok || int(got) != 512 {
			mu.Unlock()
			t.Fatalf("chat step %d without preset: max_tokens=%v, want 512", i+1, reqBody["max_tokens"])
		}
	}
	captured = nil
	paths = nil
	mode = "fallback_responses"
	mu.Unlock()

	// 2. No preset, fallback /chat/completions -> /responses: /responses must send max_output_tokens=512.
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "fallback test", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn fallback responses: %v", err)
	}
	mu.Lock()
	var respBody map[string]any
	for i, p := range paths {
		if p == "/v1/responses" {
			respBody = captured[i]
		}
	}
	mu.Unlock()
	if respBody == nil {
		t.Fatalf("expected /v1/responses fallback request")
	}
	if got, ok := respBody["max_output_tokens"].(float64); !ok || int(got) != 512 {
		t.Fatalf("fallback /responses without preset: max_output_tokens=%v, want 512", respBody["max_output_tokens"])
	}

	// 3. No preset, Gemini Direct: generationConfig.maxOutputTokens must be 512.
	selGem, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rGem.RouteID,
		ModelID:       "gemini-cap-512",
	})
	if err != nil {
		t.Fatalf("SelectRoute gemini: %v", err)
	}
	cfgVer = selGem.ConfigVersion
	mu.Lock()
	captured = nil
	paths = nil
	mode = "gemini"
	mu.Unlock()
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "gemini test", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn gemini: %v", err)
	}
	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 gemini packet, got %d", len(captured))
	}
	genCfg, _ := captured[0]["generationConfig"].(map[string]any)
	mu.Unlock()
	if got, ok := genCfg["maxOutputTokens"].(float64); !ok || int(got) != 512 {
		t.Fatalf("gemini without preset: generationConfig.maxOutputTokens=%v, want 512", genCfg["maxOutputTokens"])
	}

	// 4. Custom model window=262144, maxOutput=260000, no preset: short message succeeds with max_tokens clamped to available window.
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rChat.RouteID,
		ModelID:       "cap-260k",
	}); err != nil {
		t.Fatalf("SelectRoute cap-260k: %v", err)
	}
	mu.Lock()
	captured = nil
	paths = nil
	mode = "ok"
	mu.Unlock()
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "Hi!", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn cap-260k without preset should succeed via available-window clamp: %v", err)
	}
	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 cap-260k packet, got %d", len(captured))
	}
	got260k, _ := captured[0]["max_tokens"].(float64)
	mu.Unlock()
	if got260k <= 0 || got260k >= 260000 {
		t.Fatalf("cap-260k without preset: expected max_tokens clamped to available window (<260000), got %v", got260k)
	}

	// 5. Explicit presets (p256 -> 256, p2048 -> 512) across Chat+continuation, direct Responses, fallback Responses, and Gemini.
	v256, v2048 := 256, 2048
	if _, err := st.UpsertParsedPreset(ctx, &card.ParsedPreset{Name: "p256", Sampling: card.PresetSampling{MaxTokens: &v256}}); err != nil {
		t.Fatalf("UpsertParsedPreset p256: %v", err)
	}
	if _, err := st.UpsertParsedPreset(ctx, &card.ParsedPreset{Name: "p2048", Sampling: card.PresetSampling{MaxTokens: &v2048}}); err != nil {
		t.Fatalf("UpsertParsedPreset p2048: %v", err)
	}
	state, _ = st.GetRoutesState(ctx)
	rResp, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Direct Cap Responses",
		Kind:          "custom",
		API:           "openai-responses",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "resp-cap-512",
		Models:        []store.CustomModelSpec{{ID: "resp-cap-512", ContextWindow: 65536, MaxOutput: 512}},
		APIKey:        "sk-cap-resp",
	})
	if err != nil {
		t.Fatalf("CreateRoute responses: %v", err)
	}
	setPreset := func(name string) {
		cur, err := st.GetSettings(ctx, false)
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		cur.RuntimeMode = "direct"
		cur.ActivePresetName = name
		if _, err := st.SaveSettings(ctx, cur); err != nil {
			t.Fatalf("SaveSettings(%q): %v", name, err)
		}
	}

	// 5a. Direct openai-responses: none -> 512, p256 -> 256, p2048 -> 512
	selResp, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rResp.RouteID,
		ModelID:       "resp-cap-512",
	})
	if err != nil {
		t.Fatalf("SelectRoute responses: %v", err)
	}
	cfgVer = selResp.ConfigVersion
	for _, tc := range []struct {
		preset string
		want   int
	}{{"", 512}, {"p256", 256}, {"p2048", 512}} {
		setPreset(tc.preset)
		mu.Lock()
		captured = nil
		paths = nil
		mode = "ok"
		mu.Unlock()
		if _, err := st.AppendTurn(ctx, sess.ID, "user", "resp "+tc.preset, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn direct responses preset=%q: %v", tc.preset, err)
		}
		mu.Lock()
		if len(captured) != 1 {
			mu.Unlock()
			t.Fatalf("direct responses preset=%q: expected 1 packet, got %d", tc.preset, len(captured))
		}
		got, ok := captured[0]["max_output_tokens"].(float64)
		mu.Unlock()
		if !ok || int(got) != tc.want {
			t.Fatalf("direct responses preset=%q: max_output_tokens=%v, want %d", tc.preset, got, tc.want)
		}
	}

	// 5b. Direct Gemini: p256 -> 256, p2048 -> 512 (none -> 512 already checked above)
	selGem2, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rGem.RouteID,
		ModelID:       "gemini-cap-512",
	})
	if err != nil {
		t.Fatalf("SelectRoute gemini 2: %v", err)
	}
	cfgVer = selGem2.ConfigVersion
	for _, tc := range []struct {
		preset string
		want   int
	}{{"p256", 256}, {"p2048", 512}} {
		setPreset(tc.preset)
		mu.Lock()
		captured = nil
		paths = nil
		mode = "gemini"
		mu.Unlock()
		if _, err := st.AppendTurn(ctx, sess.ID, "user", "gem "+tc.preset, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn gemini preset=%q: %v", tc.preset, err)
		}
		mu.Lock()
		if len(captured) != 1 {
			mu.Unlock()
			t.Fatalf("gemini preset=%q: expected 1 packet, got %d", tc.preset, len(captured))
		}
		genCfg, _ := captured[0]["generationConfig"].(map[string]any)
		got, ok := genCfg["maxOutputTokens"].(float64)
		mu.Unlock()
		if !ok || int(got) != tc.want {
			t.Fatalf("gemini preset=%q: generationConfig.maxOutputTokens=%v, want %d", tc.preset, got, tc.want)
		}
	}

	// 5c. OpenAI Chat + tool continuation & fallback /responses: p256 -> 256, p2048 -> 512
	selChat2, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rChat.RouteID,
		ModelID:       "cap-512",
	})
	if err != nil {
		t.Fatalf("SelectRoute chat 2: %v", err)
	}
	_ = selChat2
	for _, tc := range []struct {
		preset string
		want   int
	}{{"p256", 256}, {"p2048", 512}} {
		setPreset(tc.preset)
		mu.Lock()
		captured = nil
		paths = nil
		mode = "tool_once"
		toolSent = false
		mu.Unlock()
		if _, err := st.AppendTurn(ctx, sess.ID, "user", "chat-tool "+tc.preset, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn chat tool preset=%q: %v", tc.preset, err)
		}
		mu.Lock()
		if len(captured) != 2 {
			mu.Unlock()
			t.Fatalf("chat tool preset=%q: expected 2 packets, got %d", tc.preset, len(captured))
		}
		for i, reqBody := range captured {
			if got, ok := reqBody["max_tokens"].(float64); !ok || int(got) != tc.want {
				mu.Unlock()
				t.Fatalf("chat tool preset=%q step %d: max_tokens=%v, want %d", tc.preset, i+1, reqBody["max_tokens"], tc.want)
			}
		}
		captured = nil
		paths = nil
		mode = "fallback_responses"
		mu.Unlock()

		if _, err := st.AppendTurn(ctx, sess.ID, "user", "fb "+tc.preset, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn fallback preset=%q: %v", tc.preset, err)
		}
		mu.Lock()
		var fbBody map[string]any
		for i, p := range paths {
			if p == "/v1/responses" {
				fbBody = captured[i]
			}
		}
		mu.Unlock()
		if fbBody == nil {
			t.Fatalf("fallback preset=%q: expected /v1/responses request", tc.preset)
		}
		if got, ok := fbBody["max_output_tokens"].(float64); !ok || int(got) != tc.want {
			t.Fatalf("fallback preset=%q: max_output_tokens=%v, want %d", tc.preset, fbBody["max_output_tokens"], tc.want)
		}
	}
}

func TestP2GenerateRawAndRollupEnforceTargetRouteModelContextWindow(t *testing.T) {
	ctx := context.Background()
	st, eng, _ := newAgentRouteTestEnv(t)

	type recordedReq struct {
		auth      string
		maxTokens int
		bodyBytes int
	}
	var muA, muB sync.Mutex
	var reqsA, reqsB []recordedReq
	replyA := "RAW_A_OK"
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		rawBytes := 0
		if r.Body != nil {
			var dec json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&dec)
			rawBytes = len(dec)
			_ = json.Unmarshal(dec, &body)
		}
		mt := 0
		if v, ok := body["max_tokens"].(float64); ok {
			mt = int(v)
		}
		muA.Lock()
		reqsA = append(reqsA, recordedReq{auth: r.Header.Get("Authorization"), maxTokens: mt, bodyBytes: rawBytes})
		curReply := replyA
		muA.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(curReply)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", payload)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		rawBytes := 0
		if r.Body != nil {
			var dec json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&dec)
			rawBytes = len(dec)
			_ = json.Unmarshal(dec, &body)
		}
		mt := 0
		if v, ok := body["max_tokens"].(float64); ok {
			mt = int(v)
		}
		muB.Lock()
		reqsB = append(reqsB, recordedReq{auth: r.Header.Get("Authorization"), maxTokens: mt, bodyBytes: rawBytes})
		muB.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"RAW_B_OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srvB.Close()

	countA := func() int {
		muA.Lock()
		defer muA.Unlock()
		return len(reqsA)
	}
	countB := func() int {
		muB.Lock()
		defer muB.Unlock()
		return len(reqsB)
	}
	lastA := func() recordedReq {
		muA.Lock()
		defer muA.Unlock()
		return reqsA[len(reqsA)-1]
	}

	const modelID = "org/a"
	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Raw Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srvA.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  modelID,
		Models:        []store.CustomModelSpec{{ID: modelID, ContextWindow: 4096, MaxOutput: 512}},
		APIKey:        "sk-raw-a-only",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Raw Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srvB.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  modelID,
		Models:        []store.CustomModelSpec{{ID: modelID, ContextWindow: 65536, MaxOutput: 512}},
		APIKey:        "sk-raw-b-only",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}

	// Select Route A (4096) and set global contextWindow=65536.
	sel, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       modelID,
	})
	if err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	cfgVer = sel.ConfigVersion
	setGlobalWindow := func(win int) {
		cur, err := st.GetSettings(ctx, false)
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		cur.RuntimeMode = "direct"
		cur.ContextWindow = win
		if _, err := st.SaveSettings(ctx, cur); err != nil {
			t.Fatalf("SaveSettings(1): %v", err)
		}
		cur, _ = st.GetSettings(ctx, false)
		cur.RuntimeMode = "direct"
		cur.ContextWindow = win
		if _, err := st.SaveSettings(ctx, cur); err != nil {
			t.Fatalf("SaveSettings(2): %v", err)
		}
	}
	setGlobalWindow(65536)

	longPrompt := strings.Repeat(" 195 692 847 935", 1450)

	// 1a. GenerateRaw over 4096 window must fail locally with context_length_exceeded and 0 packets.
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: longPrompt}); !errors.Is(err, contextbudget.ErrLocal) {
		t.Fatalf("GenerateRaw(4096, long) err = %v, want contextbudget.ErrLocal", err)
	}
	if countA() != 0 || countB() != 0 {
		t.Fatalf("GenerateRaw(4096, long) sent packets: A=%d B=%d, want 0/0", countA(), countB())
	}

	// 1b. GenerateRaw with short input on 4096 window succeeds with max_tokens=512.
	txt, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: "short raw prompt"})
	if err != nil || txt != "RAW_A_OK" {
		t.Fatalf("GenerateRaw(4096, short) = (%q, %v), want (RAW_A_OK, nil)", txt, err)
	}
	if countA() != 1 || countB() != 0 || lastA().maxTokens != 512 || lastA().auth != "Bearer sk-raw-a-only" {
		t.Fatalf("GenerateRaw(4096, short) unexpected traffic: A=%d B=%d lastA=%+v", countA(), countB(), lastA())
	}

	// 1c. Update Route A window to 65536 -> long prompt succeeds.
	updateRouteAWin := func(win int) {
		rAView, err := st.GetRouteView(ctx, rA.RouteID)
		if err != nil {
			t.Fatalf("GetRouteView A: %v", err)
		}
		models := []store.CustomModelSpec{{ID: modelID, ContextWindow: win, MaxOutput: 512}}
		updRes, err := st.UpdateRoute(ctx, store.UpdateRouteInput{
			RouteID: rA.RouteID,
			Version: rAView.Version,
			Models:  &models,
		})
		if err != nil {
			t.Fatalf("UpdateRoute A(%d): %v", win, err)
		}
		cfgVer = updRes.ConfigVersion
	}
	updateRouteAWin(65536)
	txt, err = eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: longPrompt})
	if err != nil || txt != "RAW_A_OK" {
		t.Fatalf("GenerateRaw(65536, long) = (%q, %v), want (RAW_A_OK, nil)", txt, err)
	}
	if countA() != 2 || countB() != 0 || lastA().maxTokens != 512 {
		t.Fatalf("GenerateRaw(65536, long) unexpected traffic: A=%d B=%d lastA=%+v", countA(), countB(), lastA())
	}

	// 1d. Stricter user global window (2048 < 65536) on active target must be enforced.
	setGlobalWindow(2048)
	medPrompt := strings.Repeat(" 195 692 847 935", 500)
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: medPrompt}); !errors.Is(err, contextbudget.ErrLocal) {
		t.Fatalf("GenerateRaw(active stricter user 2048) err = %v, want contextbudget.ErrLocal", err)
	}
	if countA() != 2 || countB() != 0 {
		t.Fatalf("GenerateRaw(active stricter user 2048) sent packets: A=%d B=%d", countA(), countB())
	}

	// 2. Rollup with main chat Route B (65536) and independent summary Route A (4096 -> 65536), same model org/a.
	updateRouteAWin(4096)
	sel, err = st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion:  cfgVer,
		RouteID:        rB.RouteID,
		ModelID:        modelID,
		SummaryMode:    "explicit",
		SummaryRouteID: rA.RouteID,
		SummaryModelID: modelID,
	})
	if err != nil {
		t.Fatalf("SelectRoute B + explicit summary A: %v", err)
	}
	cfgVer = sel.ConfigVersion
	setGlobalWindow(65536)

	// Cross-route GenerateRaw override targeting Route A (4096) must not borrow Route B's 65536 window.
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{
		Model:  formatManagedPiRouteModel(rA.RouteID, modelID),
		Prompt: longPrompt,
	}); !errors.Is(err, contextbudget.ErrLocal) {
		t.Fatalf("GenerateRaw(cross-route A 4096) err = %v, want contextbudget.ErrLocal", err)
	}
	if countA() != 2 || countB() != 0 {
		t.Fatalf("GenerateRaw(cross-route A 4096) sent packets: A=%d B=%d", countA(), countB())
	}

	// Seed synthetic session: opening + 6 floors of "合成测试旧港记忆" * 130.
	rollupSess, err := st.CreateSession(ctx, "sess_p2_rollup_win", "card_p2_rollup", "旧港角色", "Rollup Window Test", "合成开场白")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	floorText := strings.Repeat("合成测试旧港记忆", 130)
	for i := 0; i < 6; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, rollupSess.ID, role, floorText, ""); err != nil {
			t.Fatalf("AppendTurn %d: %v", i, err)
		}
	}

	muA.Lock()
	replyA = "<chapter_card><title>旧港回溯</title><summary>合成归档摘要</summary><state>旧港灯塔旁</state><hooks>暂无</hooks><memories><item category=\"fact\">旧港归档记忆</item></memories></chapter_card>"
	muA.Unlock()

	// 2a. Summary Route A window=4096 -> must fail locally with context_length_exceeded, 0 packets on A & B, 0 chapters/memories.
	if ch, err := eng.RollupSessionChapter(ctx, rollupSess.ID, true); !errors.Is(err, contextbudget.ErrLocal) || ch != nil {
		t.Fatalf("RollupSessionChapter(A=4096) = (%+v, %v), want (nil, ErrLocal)", ch, err)
	}
	if countA() != 2 || countB() != 0 {
		t.Fatalf("RollupSessionChapter(A=4096) sent packets: A=%d B=%d", countA(), countB())
	}
	if chs, _ := st.ListSessionChapters(ctx, rollupSess.ID); len(chs) != 0 {
		t.Fatalf("RollupSessionChapter(A=4096) created %d chapters, want 0", len(chs))
	}
	if mems, _ := st.ManagedMemories(ctx, "card_p2_rollup", rollupSess.ID, "", 50, true); len(mems) != 0 {
		t.Fatalf("RollupSessionChapter(A=4096) created %d memories, want 0", len(mems))
	}

	// 2b. Update Summary Route A window=65536 and set main route B's global window to stricter 2048:
	// Summary Route A must NOT borrow main route B's 2048 window; it must succeed on Route A only.
	updateRouteAWin(65536)
	setGlobalWindow(2048)

	ch, err := eng.RollupSessionChapter(ctx, rollupSess.ID, true)
	if err != nil || ch == nil {
		t.Fatalf("RollupSessionChapter(A=65536) = (%+v, %v), want 1 chapter", ch, err)
	}
	if countA() != 3 || countB() != 0 || lastA().maxTokens != 512 || lastA().auth != "Bearer sk-raw-a-only" {
		t.Fatalf("RollupSessionChapter(A=65536) unexpected traffic: A=%d B=%d lastA=%+v", countA(), countB(), lastA())
	}
	if chs, _ := st.ListSessionChapters(ctx, rollupSess.ID); len(chs) != 1 {
		t.Fatalf("RollupSessionChapter(A=65536) chapters=%d, want 1", len(chs))
	}
}

