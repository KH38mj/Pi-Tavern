package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestP2GetPiModelsFourStateMatrixAndZeroOutbound(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p2_catalog.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.Error(w, "GET /api/pi/models must never call upstream", http.StatusInternalServerError)
	}))
	defer upstream.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	state, _ := st.GetRoutesState(ctx)
	cfgVer := state.ConfigVersion

	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route Alpha",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/a/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		Models:        []store.CustomModelSpec{{ID: "shared-model"}, {ID: "alpha-only"}},
		APIKey:        "sk-alpha",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route Beta",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/b/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-beta",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}
	rMissing, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route Missing Key",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/c/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "m-missing",
	})
	if err != nil {
		t.Fatalf("CreateRoute Missing: %v", err)
	}
	rRevoked, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route Revoked Key",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/d/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "m-revoked",
		APIKey:        "sk-revoked",
	})
	if err != nil {
		t.Fatalf("CreateRoute Revoked: %v", err)
	}
	if _, err := st.RevokeRouteCredential(ctx, rRevoked.RouteID, rRevoked.Version); err != nil {
		t.Fatalf("RevokeRouteCredential: %v", err)
	}
	state, _ = st.GetRoutesState(ctx)
	cfgVer = state.ConfigVersion

	rUnsupported, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion:  cfgVer,
		DisplayName:    "Native Anthropic",
		Kind:           "native",
		NativeProvider: "anthropic",
		API:            "anthropic-messages",
		AuthMode:       store.AuthModeRequired,
		DefaultModel:   "claude-sonnet-4-5",
		APIKey:         "sk-ant-test",
	})
	if err != nil {
		t.Fatalf("CreateRoute Native: %v", err)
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

	h := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	})

	rec := doJSONReq(t, h, http.MethodGet, "/api/pi/models", nil, nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pi/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("GET /api/pi/models triggered %d upstream hits, want 0", upstreamHits.Load())
	}
	if _, err := os.Stat(filepath.Join(tmp, "pi", "models.json")); !os.IsNotExist(err) {
		t.Fatalf("GET /api/pi/models must not create pi/models.json, stat err=%v", err)
	}

	var resp struct {
		ConfigVersion        int64  `json:"configVersion"`
		EffectiveRuntimeMode string `json:"effectiveRuntimeMode"`
		ActiveModel          string `json:"activeModel"`
		ActiveSelection      struct {
			RouteID string `json:"routeId"`
			ModelID string `json:"modelId"`
		} `json:"activeSelection"`
		PiModels []struct {
			Provider           string `json:"provider"`
			ID                 string `json:"id"`
			ModelID            string `json:"modelId"`
			RouteID            string `json:"routeId"`
			RouteName          string `json:"routeName"`
			RouteKind          string `json:"routeKind"`
			API                string `json:"api"`
			CredentialStatus   string `json:"credentialStatus"`
			CatalogVisible     bool   `json:"catalogVisible"`
			CredentialReady    bool   `json:"credentialReady"`
			Selectable         bool   `json:"selectable"`
			UnselectableReason string `json:"unselectableReason"`
			Active             bool   `json:"active"`
		} `json:"piModels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ConfigVersion != cfgVer || resp.EffectiveRuntimeMode != "direct" {
		t.Fatalf("header mismatch: cfgVer=%d want %d mode=%q", resp.ConfigVersion, cfgVer, resp.EffectiveRuntimeMode)
	}
	if resp.ActiveSelection.RouteID != rA.RouteID || resp.ActiveSelection.ModelID != "shared-model" {
		t.Fatalf("activeSelection mismatch: %+v", resp.ActiveSelection)
	}

	type key struct{ routeID, modelID string }
	byKey := make(map[key]int)
	for i, m := range resp.PiModels {
		byKey[key{m.RouteID, m.ModelID}] = i
	}

	assertEntry := func(routeID, modelID string, wantCredReady, wantSelectable, wantActive bool, wantReason string) {
		t.Helper()
		idx, ok := byKey[key{routeID, modelID}]
		if !ok {
			t.Fatalf("missing catalog entry (%s, %s)", routeID, modelID)
		}
		m := resp.PiModels[idx]
		if !m.CatalogVisible || m.CredentialReady != wantCredReady || m.Selectable != wantSelectable || m.Active != wantActive || m.UnselectableReason != wantReason {
			t.Fatalf("entry (%s, %s) = %+v, want visible=true credReady=%v selectable=%v active=%v reason=%q",
				routeID, modelID, m, wantCredReady, wantSelectable, wantActive, wantReason)
		}
	}

	assertEntry(rA.RouteID, "shared-model", true, true, true, "")
	assertEntry(rA.RouteID, "alpha-only", true, true, false, "")
	assertEntry(rB.RouteID, "shared-model", true, true, false, "")
	assertEntry(rMissing.RouteID, "m-missing", false, false, false, "credential_missing")
	assertEntry(rRevoked.RouteID, "m-revoked", false, false, false, "credential_revoked")
	assertEntry(rUnsupported.RouteID, "claude-sonnet-4-5", true, false, false, "unsupported_protocol")
}

func TestP2SelectRouteStrictValidationAndDelayedReturn(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p2_select.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18083/v1",
		AuthMode:      store.AuthModeNone,
		DefaultModel:  "m-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18084/v1",
		AuthMode:      store.AuthModeNone,
		DefaultModel:  "m-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}

	h := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	})
	headers := map[string]string{"Origin": "http://127.0.0.1:8788"}

	// Missing configVersion -> 400 invalid_shape
	rec := doJSONReq(t, h, http.MethodPost, "/api/routes/select", map[string]any{
		"routeId": rA.RouteID,
		"modelId": "m-a",
	}, headers, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing configVersion status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unknown model -> 400 model_not_found
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/select", map[string]any{
		"configVersion": cfgVer,
		"routeId":       rA.RouteID,
		"modelId":       "unknown-model",
	}, headers, "")
	if rec.Code != http.StatusBadRequest || !jsonContainsError(rec.Body.Bytes(), "model_not_found") {
		t.Fatalf("unknown model status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Newer selection to Route B succeeds with cfgVer.
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/select", map[string]any{
		"configVersion": cfgVer,
		"routeId":       rB.RouteID,
		"modelId":       "m-b",
	}, headers, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("select B status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delayed selection to Route A carrying old cfgVer -> 409 revision_conflict.
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/select", map[string]any{
		"configVersion": cfgVer,
		"routeId":       rA.RouteID,
		"modelId":       "m-a",
	}, headers, "")
	if rec.Code != http.StatusConflict || !jsonContainsError(rec.Body.Bytes(), "revision_conflict") {
		t.Fatalf("delayed select status=%d body=%s", rec.Code, rec.Body.String())
	}

	after, _ := st.GetRoutesState(ctx)
	if after.ActiveSelection.RouteID != rB.RouteID || after.ActiveSelection.ModelID != "m-b" {
		t.Fatalf("delayed select overwrote newer selection: %+v", after.ActiveSelection)
	}
}

func TestP2ChatStreamStaleSelectionRejectedBeforeCommit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p2_stale_stream.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.Error(w, "must not be called", http.StatusInternalServerError)
	}))
	defer upstream.Close()

	cardPath := filepath.Join(tmp, "card.json")
	if err := os.WriteFile(cardPath, []byte(`{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"Test","first_mes":"Hi"}}`), 0o600); err != nil {
		t.Fatalf("write card: %v", err)
	}
	if err := st.UpsertCardSummaries(ctx, []card.CardSummary{{ID: "c1", Name: "Test", FilePath: cardPath}}); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	sess, err := st.CreateSession(ctx, "sess-stale", "c1", "Stale Test", "Hi", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	state, _ := st.GetRoutesState(ctx)
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/v1",
		AuthMode:      store.AuthModeNone,
		DefaultModel:  "m-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "m-a",
	})
	if err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	currentVer := selRes.ConfigVersion

	h := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	})

	// 1. Negative configVersion -> 400
	rec := doJSONReq(t, h, http.MethodPost, "/api/chat/stream", map[string]any{
		"sessionId":     sess.ID,
		"content":       "hello",
		"configVersion": -1,
	}, nil, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("negative configVersion status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Stale configVersion -> 409 stale_selection
	rec = doJSONReq(t, h, http.MethodPost, "/api/chat/stream", map[string]any{
		"sessionId":     sess.ID,
		"content":       "hello stale ver",
		"configVersion": currentVer - 1,
	}, nil, "")
	if rec.Code != http.StatusConflict || !jsonContainsError(rec.Body.Bytes(), "stale_selection") {
		t.Fatalf("stale configVersion status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Mismatched routeId -> 409 stale_selection
	rec = doJSONReq(t, h, http.MethodPost, "/api/chat/stream", map[string]any{
		"sessionId": sess.ID,
		"content":   "hello stale route",
		"routeId":   "rt_other_route",
	}, nil, "")
	if rec.Code != http.StatusConflict || !jsonContainsError(rec.Body.Bytes(), "stale_selection") {
		t.Fatalf("stale routeId status=%d body=%s", rec.Code, rec.Body.String())
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("upstreamHits = %d, want 0", upstreamHits.Load())
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	// Only the initial greeting turn (1) should exist; 0 user or assistant turns appended.
	if len(turns) != 1 {
		t.Fatalf("turns count = %d, want 1 (no user/assistant commits on stale_selection)", len(turns))
	}
}

func jsonContainsError(raw []byte, want string) bool {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	if s, ok := m["error"].(string); ok && s == want {
		return true
	}
	if s, ok := m["code"].(string); ok && s == want {
		return true
	}
	return false
}

func TestP2ReconcileAfterSelectRouteDoesNotSpuriouslyRetireWorkers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p2_reconcile.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18080/a/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared",
		APIKey:        "sk-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18080/b/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared",
		APIKey:        "sk-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}

	piCli := &pirpc.Client{}

	// Initial projection establishes managed v2 state.
	kind, updated, _, err := ReconcileManagedPiProjection(ctx, st, tmp, piCli, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("initial reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}
	epochAfterInit := piCli.PolicyEpoch()
	if epochAfterInit == 0 {
		t.Fatalf("expected initial reconcile to bump policyEpoch, got 0")
	}

	// SelectRoute only changes activeSelection + configVersion; models.json and auth.json bytes are unchanged.
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rA.RouteID,
		ModelID:       "shared",
	}); err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	state, _ = st.GetRoutesState(ctx)
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: state.ConfigVersion,
		RouteID:       rB.RouteID,
		ModelID:       "shared",
	}); err != nil {
		t.Fatalf("SelectRoute B: %v", err)
	}

	// Reconciling after SelectRoute updates the marker configVersion (BP-3 contract: updated=true)
	// but must NOT call RetireAllWorkers (policyEpoch unchanged) when models.json and auth.json bytes did not change.
	kind, updated, _, err = ReconcileManagedPiProjection(ctx, st, tmp, piCli, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("post-select reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}
	if got := piCli.PolicyEpoch(); got != epochAfterInit {
		t.Fatalf("post-select reconcile bumped policyEpoch from %d to %d even though models.json and auth.json bytes did not change", epochAfterInit, got)
	}

	// Updating a credential changes auth.json bytes, so reconcile MUST retire workers (bump policyEpoch).
	if _, err := st.SetRouteCredential(ctx, rA.RouteID, rA.Version, "sk-a-rotated"); err != nil {
		t.Fatalf("SetRouteCredential: %v", err)
	}
	kind, updated, _, err = ReconcileManagedPiProjection(ctx, st, tmp, piCli, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("post-rotate reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}
	if got := piCli.PolicyEpoch(); got <= epochAfterInit {
		t.Fatalf("post-rotate reconcile did not bump policyEpoch (got=%d, prev=%d)", got, epochAfterInit)
	}
}
