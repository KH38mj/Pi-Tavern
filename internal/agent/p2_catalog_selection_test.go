package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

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
