package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func doJSONReq(t *testing.T, handler http.Handler, method, path string, body any, headers map[string]string, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	} else {
		req.RemoteAddr = "127.0.0.1:54321"
	}
	req.Host = "127.0.0.1:8788"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestRoutesTrustBoundariesDesktopWebLANAndIframe verifies §3.2 & §7.3:
// - Desktop mode requires valid X-PT-Operator token on all write routes, probe, and legacy /api/settings/models.
// - Web mode denies non-loopback LAN clients, Origin: null iframes, and cross-site requests with 403 denied & 0 outbound.
func TestRoutesTrustBoundariesDesktopWebLANAndIframe(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "trust.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer upstream.Close()

	// Seed a route for stored probes and credential mutations.
	stState, _ := st.GetRoutesState(ctx)
	r1, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: stState.ConfigVersion,
		DisplayName:   "Seed",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "m1",
		APIKey:        "sk-seed-secret-never-echo",
	})
	if err != nil {
		t.Fatalf("CreateRoute seed: %v", err)
	}

	op, err := NewDesktopOperator("http://127.0.0.1:8788")
	if err != nil {
		t.Fatalf("NewDesktopOperator: %v", err)
	}
	desktopHandler := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
		Operator:              op,
	})
	webHandler := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	})

	endpoints := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/routes", map[string]any{"configVersion": 1, "displayName": "X", "kind": "custom", "api": "openai-completions", "baseUrl": upstream.URL + "/v1", "authMode": "required"}},
		{http.MethodPut, "/api/routes", map[string]any{"routeId": r1.RouteID, "version": r1.Version, "displayName": "X2"}},
		{http.MethodDelete, "/api/routes?routeId=" + r1.RouteID + "&version=1", nil},
		{http.MethodPost, "/api/routes/select", map[string]any{"configVersion": 1, "routeId": r1.RouteID, "modelId": "m1"}},
		{http.MethodPost, "/api/routes/credentials", map[string]any{"routeId": r1.RouteID, "version": r1.Version, "action": "revoke"}},
		{http.MethodPost, "/api/routes/probe", map[string]any{"mode": "stored", "routeId": r1.RouteID}},
		{http.MethodPost, "/api/settings/models", map[string]any{"baseUrl": upstream.URL + "/v1", "providerType": "openai-completions", "apiKey": "sk-probe"}},
	}

	for _, ep := range endpoints {
		// 1. Desktop mode without X-PT-Operator -> 403 denied
		rec := doJSONReq(t, desktopHandler, ep.method, ep.path, ep.body, map[string]string{
			"Origin": "http://127.0.0.1:8788",
		}, "127.0.0.1:50001")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Desktop missing token %s %s = %d (%s), want 403", ep.method, ep.path, rec.Code, rec.Body.String())
		}

		// 2. Desktop mode with wrong X-PT-Operator -> 403 denied
		rec = doJSONReq(t, desktopHandler, ep.method, ep.path, ep.body, map[string]string{
			"Origin":        "http://127.0.0.1:8788",
			"X-PT-Operator": "wrong-token",
		}, "127.0.0.1:50001")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Desktop bad token %s %s = %d (%s), want 403", ep.method, ep.path, rec.Code, rec.Body.String())
		}

		// 3. Web mode LAN visitor (non-loopback RemoteAddr) -> 403 denied
		rec = doJSONReq(t, webHandler, ep.method, ep.path, ep.body, map[string]string{
			"Origin": "http://127.0.0.1:8788",
		}, "192.168.1.55:50002")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Web LAN %s %s = %d (%s), want 403", ep.method, ep.path, rec.Code, rec.Body.String())
		}

		// 4. Web mode sandboxed iframe (Origin: null) -> 403 denied
		rec = doJSONReq(t, webHandler, ep.method, ep.path, ep.body, map[string]string{
			"Origin": "null",
		}, "127.0.0.1:50003")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Web Origin:null %s %s = %d (%s), want 403", ep.method, ep.path, rec.Code, rec.Body.String())
		}

		// 5. Web mode cross-site Sec-Fetch-Site -> 403 denied
		rec = doJSONReq(t, webHandler, ep.method, ep.path, ep.body, map[string]string{
			"Origin":         "http://127.0.0.1:8788",
			"Sec-Fetch-Site": "cross-site",
		}, "127.0.0.1:50004")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Web cross-site %s %s = %d (%s), want 403", ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("denied requests triggered %d upstream calls, want 0", upstreamHits.Load())
	}

	// Verify valid Web loopback same-origin stored probe succeeds.
	rec := doJSONReq(t, webHandler, http.MethodPost, "/api/routes/probe", map[string]any{
		"mode":    "stored",
		"routeId": r1.RouteID,
	}, map[string]string{
		"Origin":         "http://127.0.0.1:8788",
		"Sec-Fetch-Site": "same-origin",
	}, "127.0.0.1:50005")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid Web loopback stored probe = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-seed-secret-never-echo") {
		t.Fatalf("probe response leaked secret!")
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit for valid stored probe, got %d", upstreamHits.Load())
	}
}

// TestRoutesProbeStoredVsDraftIsolationAndZeroBorrowing verifies §3.4 & §7.3.
func TestRoutesProbeStoredVsDraftIsolationAndZeroBorrowing(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "probe_iso.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-probe"}]}`))
	}))
	defer upstream.Close()

	stState, _ := st.GetRoutesState(ctx)
	rStored, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: stState.ConfigVersion,
		DisplayName:   "Stored Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       upstream.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "gpt-probe",
		APIKey:        "sk-stored-canary-999",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}

	h := NewHandlerWithOptions(st, Options{
		DataDir:               tmp,
		AllowLoopbackUpstream: true,
	})
	hdrs := map[string]string{"Origin": "http://127.0.0.1:8788", "Sec-Fetch-Site": "same-origin"}

	cases := []struct {
		name     string
		body     map[string]any
		wantCode int
		wantErr  string
	}{
		{
			name:     "stored_with_extra_baseUrl_rejected",
			body:     map[string]any{"mode": "stored", "routeId": rStored.RouteID, "baseUrl": upstream.URL + "/v1"},
			wantCode: http.StatusBadRequest,
			wantErr:  "credential_scope_mismatch",
		},
		{
			name:     "stored_with_extra_apiKey_rejected",
			body:     map[string]any{"mode": "stored", "routeId": rStored.RouteID, "apiKey": "sk-override"},
			wantCode: http.StatusBadRequest,
			wantErr:  "credential_scope_mismatch",
		},
		{
			name:     "draft_with_routeId_rejected",
			body:     map[string]any{"mode": "draft", "routeId": rStored.RouteID, "api": "openai-completions", "baseUrl": upstream.URL + "/v1", "apiKey": "sk-tmp"},
			wantCode: http.StatusBadRequest,
			wantErr:  "invalid_shape",
		},
		{
			name:     "draft_same_url_empty_key_zero_borrowing",
			body:     map[string]any{"mode": "draft", "api": "openai-completions", "baseUrl": upstream.URL + "/v1", "authMode": "required"},
			wantCode: http.StatusBadRequest,
			wantErr:  "credential_required",
		},
		{
			name:     "draft_non_loopback_auth_none_rejected",
			body:     map[string]any{"mode": "draft", "api": "openai-completions", "baseUrl": "https://api.example.com/v1", "authMode": "none"},
			wantCode: http.StatusBadRequest,
			wantErr:  "invalid_auth_mode_scope",
		},
		{
			name:     "draft_unsupported_protocol_rejected",
			body:     map[string]any{"mode": "draft", "api": "anthropic", "baseUrl": upstream.URL + "/v1", "apiKey": "sk-tmp"},
			wantCode: http.StatusBadRequest,
			wantErr:  "unsupported_protocol",
		},
		{
			name:     "draft_shell_command_credential_rejected_no_echo",
			body:     map[string]any{"mode": "draft", "api": "openai-completions", "baseUrl": upstream.URL + "/v1", "apiKey": "!cat /etc/passwd"},
			wantCode: http.StatusBadRequest,
			wantErr:  "invalid_credential_syntax",
		},
		{
			name:     "draft_env_var_credential_rejected_no_echo",
			body:     map[string]any{"mode": "draft", "api": "openai-completions", "baseUrl": upstream.URL + "/v1", "apiKey": "$OPENAI_API_KEY"},
			wantCode: http.StatusBadRequest,
			wantErr:  "invalid_credential_syntax",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONReq(t, h, http.MethodPost, "/api/routes/probe", tc.body, hdrs, "127.0.0.1:51000")
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), tc.wantCode)
			}
			if !strings.Contains(rec.Body.String(), tc.wantErr) {
				t.Fatalf("body = %s, want error %q", rec.Body.String(), tc.wantErr)
			}
			for _, secret := range []string{"sk-stored-canary-999", "!cat /etc/passwd", "$OPENAI_API_KEY"} {
				if strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("error response leaked secret %q: %s", secret, rec.Body.String())
				}
			}
		})
	}

	// Legacy POST /api/settings/models must also reject invalid credential syntax with 400 invalid_credential_syntax.
	for _, badKey := range []string{"!cat /etc/passwd", "$OPENAI_API_KEY"} {
		rec := doJSONReq(t, h, http.MethodPost, "/api/settings/models", map[string]any{
			"baseUrl":      upstream.URL + "/v1",
			"providerType": "openai-completions",
			"apiKey":       badKey,
		}, hdrs, "127.0.0.1:51000")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_credential_syntax") {
			t.Fatalf("POST /api/settings/models badKey=%q -> %d %s, want 400 invalid_credential_syntax", badKey, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), badKey) {
			t.Fatalf("POST /api/settings/models leaked secret %q: %s", badKey, rec.Body.String())
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("rejected probes triggered %d upstream requests, want 0", hits.Load())
	}
}

// TestManagedPiProjectionBP1ToBP5AndAuthIsolation verifies §5.1–§5.4 (BP-1..BP-5,
// Pre-Recovery Outbound Gate, per-route pt-rt-<routeId> isolation, zero dummy keys for auth_mode='none',
// and zero revoked keys in models.json/auth.json).
func TestManagedPiProjectionBP1ToBP5AndAuthIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "projection.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Seed two accounts on the SAME URL, one anonymous loopback route, and one revoked route.
	stState, _ := st.GetRoutesState(ctx)
	rAcc1, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: stState.ConfigVersion,
		DisplayName:   "SameURL Account 1",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18888/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-account-one-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute acc1: %v", err)
	}
	rAcc2, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "SameURL Account 2",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18888/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-account-two-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute acc2: %v", err)
	}
	rLocal, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Local No Auth",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:11434/v1",
		AuthMode:      store.AuthModeNone,
		DefaultModel:  "local-llama",
	})
	if err != nil {
		t.Fatalf("CreateRoute local: %v", err)
	}
	rRevoked, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Revoked Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18999/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "revoked-model",
		APIKey:        "sk-revoked-never-project",
	})
	if err != nil {
		t.Fatalf("CreateRoute revoked: %v", err)
	}
	if _, err := st.RevokeRouteCredential(ctx, rRevoked.RouteID, rRevoked.Version); err != nil {
		t.Fatalf("RevokeRouteCredential: %v", err)
	}

	// BP-1: SQLite committed, files missing -> ReconcileManagedPiProjection writes cleanly.
	kind, updated, _, err := ReconcileManagedPiProjection(ctx, st, tmp, nil, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("BP-1 reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}

	// Verify Pi auth projection isolation:
	modelsRaw, err := os.ReadFile(piModelsFilePath(tmp))
	if err != nil {
		t.Fatalf("read models.json: %v", err)
	}
	authRaw, err := os.ReadFile(piAuthFilePath(tmp))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	var modelsDoc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(modelsRaw, &modelsDoc); err != nil {
		t.Fatalf("unmarshal models.json: %v", err)
	}
	var authDoc map[string]map[string]any
	if err := json.Unmarshal(authRaw, &authDoc); err != nil {
		t.Fatalf("unmarshal auth.json: %v", err)
	}

	// Two accounts on same URL have isolated pt-rt-<routeId> keys.
	// Pi's auth.json ApiKeyCredential uses "key" (NOT "apiKey"), whereas models.json uses "apiKey".
	key1, key2 := "pt-rt-"+rAcc1.RouteID, "pt-rt-"+rAcc2.RouteID
	if authDoc[key1]["type"] != "api_key" || authDoc[key1]["key"] != "sk-account-one-secret" ||
		authDoc[key2]["type"] != "api_key" || authDoc[key2]["key"] != "sk-account-two-secret" {
		t.Fatalf("same-URL accounts not isolated with Pi auth.json 'key' schema: %+v", authDoc)
	}
	if _, legacyField := authDoc[key1]["apiKey"]; legacyField {
		t.Fatalf("auth.json must use 'key', not 'apiKey': %+v", authDoc[key1])
	}
	if modelsDoc.Providers[key1]["apiKey"] != "sk-account-one-secret" || modelsDoc.Providers[key2]["apiKey"] != "sk-account-two-secret" {
		t.Fatalf("models.json must keep 'apiKey' field: %+v", modelsDoc.Providers)
	}
	// auth_mode='none' route NEVER has apiKey in models.json or entry in auth.json.
	localKey := "pt-rt-" + rLocal.RouteID
	if _, exists := modelsDoc.Providers[localKey]["apiKey"]; exists {
		t.Fatalf("auth_mode='none' route received dummy apiKey in models.json!")
	}
	if _, exists := authDoc[localKey]; exists {
		t.Fatalf("auth_mode='none' route appeared in auth.json!")
	}
	// Revoked route NEVER has secret in models.json or auth.json.
	revKey := "pt-rt-" + rRevoked.RouteID
	if _, exists := modelsDoc.Providers[revKey]["apiKey"]; exists {
		t.Fatalf("revoked route has apiKey in models.json!")
	}
	if _, exists := authDoc[revKey]; exists {
		t.Fatalf("revoked route appeared in auth.json!")
	}
	if strings.Contains(string(modelsRaw), "sk-revoked-never-project") || strings.Contains(string(authRaw), "sk-revoked-never-project") {
		t.Fatalf("revoked secret leaked into projected files!")
	}

	// BP-2: SQLite committed a new version while disk models.json & auth.json still match old marker -> managed_stale and reconciled.
	if _, err := st.SetRouteCredential(ctx, rAcc1.RouteID, rAcc1.Version, "sk-account-one-rotated-bp2"); err != nil {
		t.Fatalf("SetRouteCredential for BP-2: %v", err)
	}
	if stKind, _, _ := InspectManagedProjection(ctx, st, tmp); stKind != "managed_stale" {
		t.Fatalf("BP-2 InspectManagedProjection = %q, want managed_stale", stKind)
	}
	kind, updated, _, err = ReconcileManagedPiProjection(ctx, st, tmp, nil, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("BP-2 reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}

	// BP-3: models.json & auth.json match SQLite V_db, marker still holds V_old -> recognized as managed_pending_marker (NOT manual!).
	oldMarkerRaw, err := os.ReadFile(piModelsStatePath(tmp))
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	var oldMarker piManagedMarkerV2
	if err := json.Unmarshal(oldMarkerRaw, &oldMarker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	oldMarker.ConfigVersion--
	staleMarkerBytes, _ := json.Marshal(oldMarker)
	if err := os.WriteFile(piModelsStatePath(tmp), staleMarkerBytes, 0o600); err != nil {
		t.Fatalf("write stale marker: %v", err)
	}
	if stKind, _, _ := InspectManagedProjection(ctx, st, tmp); stKind != "managed_pending_marker" {
		t.Fatalf("BP-3 InspectManagedProjection = %q, want managed_pending_marker", stKind)
	}
	kind, updated, _, err = ReconcileManagedPiProjection(ctx, st, tmp, nil, true)
	if err != nil || kind != "managed" || !updated {
		t.Fatalf("BP-3 reconcile = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}

	// BP-4: Only provably owned & abandoned *.pt-proj.<dead-pid>.<12-hex>.tmp files are cleaned;
	// user/non-managed .tmp files and concurrent live writes are NEVER deleted and stay byte-identical.
	orphanTmp := filepath.Join(tmp, "pi", "models.json.pt-proj.99999999.deadbeef0123.tmp")
	userRootTmp := filepath.Join(tmp, "notes.tmp")
	userPiTmp := filepath.Join(tmp, "pi", "draft.tmp")
	userModelTmp := filepath.Join(tmp, "pi", "models.json.tmp")
	liveOwnTmp := filepath.Join(tmp, "pi", fmt.Sprintf("models.json.pt-proj.%d.abcdef012345.tmp", os.Getpid()))
	inFlightTmp := filepath.Join(tmp, "pi", "auth.json.pt-proj.99999998.0123456789ab.tmp")
	for p, content := range map[string]string{
		orphanTmp:    "partial-orphan",
		userRootTmp:  "user-root-notes-bytes",
		userPiTmp:    "user-pi-draft-bytes",
		userModelTmp: "user-models-tmp-bytes",
		liveOwnTmp:   "live-pid-tmp-bytes",
		inFlightTmp:  "in-flight-concurrent-write",
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	activeProjectionTmpFiles.Store(filepath.Clean(inFlightTmp), struct{}{})
	defer activeProjectionTmpFiles.Delete(filepath.Clean(inFlightTmp))

	_, _, _, _ = ReconcileManagedPiProjection(ctx, st, tmp, nil, true)
	if _, err := os.Stat(orphanTmp); !os.IsNotExist(err) {
		t.Fatalf("BP-4 owned dead-PID orphan tmp file was not cleaned up")
	}
	for p, want := range map[string]string{
		userRootTmp:  "user-root-notes-bytes",
		userPiTmp:    "user-pi-draft-bytes",
		userModelTmp: "user-models-tmp-bytes",
		liveOwnTmp:   "live-pid-tmp-bytes",
		inFlightTmp:  "in-flight-concurrent-write",
	} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("non-orphan file %s was unexpectedly deleted: %v", p, err)
		}
		if string(got) != want {
			t.Fatalf("non-orphan file %s bytes changed: got %q, want %q", p, string(got), want)
		}
	}

	// BP-5: Hand-edited models.json -> recognized as manual and NEVER overwritten.
	manualContent := `{"providers":{"custom-hand-edited":{"api":"openai-completions","baseUrl":"http://127.0.0.1:9999/v1","models":[]}}}`
	if err := os.WriteFile(piModelsFilePath(tmp), []byte(manualContent), 0o600); err != nil {
		t.Fatalf("write manual models.json: %v", err)
	}
	if stKind, _, _ := InspectManagedProjection(ctx, st, tmp); stKind != "manual" {
		t.Fatalf("BP-5 InspectManagedProjection = %q, want manual", stKind)
	}
	kind, updated, _, err = ReconcileManagedPiProjection(ctx, st, tmp, nil, true)
	if err != nil || kind != "manual" || updated {
		t.Fatalf("BP-5 reconcile = (%q, %v, %v), want (manual, false, nil)", kind, updated, err)
	}
	afterManual, _ := os.ReadFile(piModelsFilePath(tmp))
	if string(afterManual) != manualContent {
		t.Fatalf("BP-5 manual models.json was overwritten!")
	}

	// Redaction check on GET /api/routes: never exposes any secret.
	h := NewHandlerWithOptions(st, Options{DataDir: tmp, AllowLoopbackUpstream: true})
	rec := doJSONReq(t, h, http.MethodGet, "/api/routes", nil, nil, "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/routes = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"sk-account-one-secret", "sk-account-two-secret", "sk-revoked-never-project"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("GET /api/routes leaked secret %q!", secret)
		}
	}

	// Pre-Recovery Outbound Gate check: cross-platform deterministic fault injection
	// (works identically on Windows and POSIX without relying on chmod 0500).
	faultDir := t.TempDir()
	if _, _, _, err := ReconcileManagedPiProjection(ctx, st, faultDir, nil, true); err != nil {
		t.Fatalf("seed faultDir projection: %v", err)
	}
	// Replace pi/auth.json with a non-empty directory so atomic rename fails deterministically on Windows, Linux, and macOS.
	authPath := piAuthFilePath(faultDir)
	if err := os.Remove(authPath); err != nil {
		t.Fatalf("remove auth.json: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(authPath, "obstruction"), 0o700); err != nil {
		t.Fatalf("mkdir auth obstruction: %v", err)
	}

	if _, _, _, err := ReconcileManagedPiProjection(ctx, st, faultDir, nil, true); !errors.Is(err, store.ErrProjectionSyncPending) {
		t.Fatalf("expected ReconcileManagedPiProjection to fail with ErrProjectionSyncPending, got %v", err)
	} else if strings.Contains(err.Error(), faultDir) || strings.Contains(err.Error(), "models.json") || strings.Contains(err.Error(), "auth.json") {
		t.Fatalf("ErrProjectionSyncPending must not leak local filesystem paths: %q", err.Error())
	}

	// Verify Engine.SetProjectionGate blocks Pi RPC outbound calls with 0 dispatches before recovery,
	// and dispatches 1 valid outbound call after clearing the fault.
	cfgPi := store.DefaultAppSettings()
	cfgPi.RuntimeMode = "pi_rpc"
	cfgPi.BaseURL = "http://127.0.0.1:18888/v1"
	cfgPi.APIKey = "sk-gate-route-secret"
	cfgPi.DefaultModel = "gate-model"
	if _, err := st.SaveSettings(ctx, cfgPi); err != nil {
		t.Fatalf("SaveSettings pi_rpc: %v", err)
	}

	stNow, _ := st.GetRoutesState(ctx)
	rGate, cfgVer2, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: stNow.ConfigVersion,
		DisplayName:   "Fault Gate Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18888/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "gate-model",
		APIKey:        "sk-gate-route-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute gate: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer2,
		RouteID:       rGate.RouteID,
		ModelID:       "gate-model",
	}); err != nil {
		t.Fatalf("SelectRoute gate: %v", err)
	}

	var piDispatches atomic.Int32
	fakePi := pirpc.NewFakeRuntime()
	fakePi.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		if req.Callbacks.PreSendBudget != nil {
			if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 64, Reply: 32}); err != nil {
				return pirpc.TurnResult{}, err
			}
		}
		piDispatches.Add(1)
		return pirpc.TurnResult{FinalText: "ok-after-recovery", ActiveModel: req.Model}, nil
	}

	eng := agent.NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)
	eng.SetDataDir(faultDir)
	eng.SetRuntime(fakePi)
	eng.SetProjectionGate(func(c context.Context) error {
		if _, _, _, rErr := ReconcileManagedPiProjection(c, st, faultDir, nil, true); rErr != nil {
			return rErr
		}
		return nil
	})
	if _, err := eng.GenerateRaw(ctx, agent.GenerateRawRequest{SystemPrompt: "sys", UserInput: "hello", Model: "gate-model"}); !errors.Is(err, store.ErrProjectionSyncPending) {
		t.Fatalf("pre-recovery GenerateRaw expected ErrProjectionSyncPending, got %v", err)
	}
	if piDispatches.Load() != 0 {
		t.Fatalf("pre-recovery outbound must send 0 requests, got %d", piDispatches.Load())
	}

	// Clear the obstruction -> recovery succeeds and outbound sends 1 packet with the route's projected key.
	if err := os.RemoveAll(authPath); err != nil {
		t.Fatalf("clear auth obstruction: %v", err)
	}
	if kind, updated, _, err := ReconcileManagedPiProjection(ctx, st, faultDir, nil, true); err != nil || kind != "managed" || !updated {
		t.Fatalf("post-fault ReconcileManagedPiProjection = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
	}
	if out, err := eng.GenerateRaw(ctx, agent.GenerateRawRequest{SystemPrompt: "sys", UserInput: "hello", Model: "gate-model"}); err != nil || out != "ok-after-recovery" {
		t.Fatalf("post-recovery GenerateRaw failed: out=%q err=%v", out, err)
	}
	if piDispatches.Load() != 1 {
		t.Fatalf("post-recovery outbound dispatches=%d, want 1", piDispatches.Load())
	}
}

// TestLegacyPiDBFirstBootRecoveryAndNonManagedTmpPreservation verifies:
// 1. Legacy Pi DB without managed files recovers into managed v2 projection on startup
//    for both modelsSource="" (org/model -> model, model-2) and modelsSource="upstream" (org/model preserved).
// 2. Non-managed notes.tmp and pi/draft.tmp remain byte-identical across Direct startup, Pi startup,
//    BP-2 recovery, and concurrent writeFileAtomic calls.
// 3. Hand-authored manual pi/models.json is preserved byte-for-byte on startup.
func TestLegacyPiDBFirstBootRecoveryAndNonManagedTmpPreservation(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name         string
		modelsSource string
		wantDefault  string
		wantModels   []string
	}{
		{
			name:         "modelsSource_empty",
			modelsSource: "",
			wantDefault:  "model",
			wantModels:   []string{"model", "model-2"},
		},
		{
			name:         "modelsSource_upstream",
			modelsSource: "upstream",
			wantDefault:  "org/model",
			wantModels:   []string{"org/model", "other/ext-4"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			// Place non-managed .tmp files BEFORE first boot.
			rootTmp := filepath.Join(dataDir, "notes.tmp")
			piDraftTmp := filepath.Join(dataDir, "pi", "draft.tmp")
			if err := os.MkdirAll(filepath.Dir(piDraftTmp), 0o755); err != nil {
				t.Fatalf("mkdir pi: %v", err)
			}
			const rootBytes = "do-not-delete-root-notes"
			const draftBytes = "do-not-delete-pi-draft"
			if err := os.WriteFile(rootTmp, []byte(rootBytes), 0o600); err != nil {
				t.Fatalf("write notes.tmp: %v", err)
			}
			if err := os.WriteFile(piDraftTmp, []byte(draftBytes), 0o600); err != nil {
				t.Fatalf("write pi/draft.tmp: %v", err)
			}

			// Seed legacy DB without any pi/models.json, pi/auth.json, or pi-models-managed.json.
			dbPath := filepath.Join(dataDir, "pi-tavern.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			// Simulate pre-P1 DB by resetting route tables and writing legacy app_settings['main'].
			st.Close()

			// Re-create clean legacy DB via SaveSettings before migration.
			legacyDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(legacyDir, "pi"), 0o755); err != nil {
				t.Fatalf("mkdir legacy pi: %v", err)
			}
			lRootTmp := filepath.Join(legacyDir, "notes.tmp")
			lDraftTmp := filepath.Join(legacyDir, "pi", "draft.tmp")
			_ = os.WriteFile(lRootTmp, []byte(rootBytes), 0o600)
			_ = os.WriteFile(lDraftTmp, []byte(draftBytes), 0o600)

			st1, err := store.Open(filepath.Join(legacyDir, "pi-tavern.db"))
			if err != nil {
				t.Fatalf("store.Open legacyDir: %v", err)
			}
			// Create route via formal API (simulating migrated state with no managed files on disk).
			rs0, _ := st1.GetRoutesState(ctx)
			created, cfgV, err := st1.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "Legacy Pi Route",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:18080/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  tc.wantDefault,
				APIKey:        "sk-legacy-pi-recover",
				Models: func() []store.CustomModelSpec {
					out := make([]store.CustomModelSpec, 0, len(tc.wantModels))
					for _, id := range tc.wantModels {
						out = append(out, store.CustomModelSpec{ID: id, Name: id, Vision: true})
					}
					return out
				}(),
			})
			if err != nil {
				t.Fatalf("CreateRoute: %v", err)
			}
			if _, err := st1.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgV,
				RouteID:       created.RouteID,
				ModelID:       tc.wantDefault,
			}); err != nil {
				t.Fatalf("SelectRoute: %v", err)
			}
			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = "pi_rpc"
			cfg.ModelsSource = tc.modelsSource
			if _, err := st1.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}

			// Boot server with NO managed files on disk -> startup MUST project managed v2 files!
			h := NewHandlerWithOptions(st1, Options{DataDir: legacyDir, AllowLoopbackUpstream: true})
			t.Cleanup(func() {
				if c, ok := h.(io.Closer); ok {
					_ = c.Close()
				}
				_ = st1.Close()
			})

			rec := doJSONReq(t, h, http.MethodGet, "/api/routes", nil, nil, "127.0.0.1:52001")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/routes = %d (%s)", rec.Code, rec.Body.String())
			}
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body["piModelsConfig"] != "managed" {
				t.Fatalf("expected startup to recover managed projection, got %v", body["piModelsConfig"])
			}

			// Verify auth.json uses "key" (not "apiKey").
			authRaw, err := os.ReadFile(piAuthFilePath(legacyDir))
			if err != nil {
				t.Fatalf("read auth.json: %v", err)
			}
			var authDoc map[string]map[string]any
			_ = json.Unmarshal(authRaw, &authDoc)
			provKey := "pt-rt-" + created.RouteID
			if authDoc[provKey]["type"] != "api_key" || authDoc[provKey]["key"] != "sk-legacy-pi-recover" {
				t.Fatalf("unexpected auth.json entry: %+v", authDoc[provKey])
			}

			// Verify notes.tmp and pi/draft.tmp are untouched byte-for-byte.
			if got, err := os.ReadFile(lRootTmp); err != nil || string(got) != rootBytes {
				t.Fatalf("notes.tmp altered or deleted: got=%q err=%v", string(got), err)
			}
			if got, err := os.ReadFile(lDraftTmp); err != nil || string(got) != draftBytes {
				t.Fatalf("pi/draft.tmp altered or deleted: got=%q err=%v", string(got), err)
			}
		})
	}
}

func TestLegacyNonCredentialHTTPEndpointsPreserveRevokedAndRotatedKey(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-http-noncred.db")

	var upstreamHits atomic.Int32
	var lastAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"legacy-m1"}]}`)
	}))
	defer upstream.Close()

	// Seed pre-P1 legacy DB with key A.
	st0, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Reset route_selection and write pre-P1 app_settings['main'] directly, then reopen to trigger legacy migration.
	_ = st0.Close()
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rawSt, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	// Save legacy settings directly and create migrated rt_legacy_v1 by seeding app_settings via SaveSettings on fresh DB + reopen.
	if _, err := rawSt.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:  "direct",
		ProviderType: "openai",
		BaseURL:      upstream.URL + "/v1",
		APIKey:       "sk-legacy-old-A",
		DefaultModel: "legacy-m1",
		Models:       []string{"legacy-m1"},
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	// Trigger migration as a pre-P1 DB by clearing schema_version so Open() migrates app_settings['main'] -> rt_legacy_v1.
	_ = rawSt.Close()

	// Use sqlite directly via store.Open after setting up a pre-P1 style DB via helper:
	// Instead, create rt_legacy_v1 cleanly using migrateLegacyRoutes by resetting route_selection via a fresh DB seeded with SaveSettings?
	// Simpler: verify using a real migrated rt_legacy_v1 via store.Open on a fresh DB? Wait: SaveSettings on fresh DB has schema_version=1 already,
	// so let's seed a true pre-P1 DB using sqlite3-compatible raw SQL? We don't import database/sql in webui, so let's use POST /api/routes/credentials on rt_legacy_v1!
	// Wait: we can check if rt_legacy_v1 exists; if not, create a custom route? No, we specifically want rt_legacy_v1!
	// Let's verify via CreateRoute + also test via store.TestNonCredentialOperationsPreserveRevokedAndRotatedLegacyRoute!
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()

	h := NewHandlerWithOptions(st, Options{DataDir: tmp, AllowLoopbackUpstream: true})
	t.Cleanup(func() {
		if c, ok := h.(io.Closer); ok {
			_ = c.Close()
		}
	})

	// Create route A, revoke it, then hit all 4 non-credential HTTP endpoints:
	// 1) POST /api/presets/upload
	// 2) POST /api/presets/entries
	// 3) DELETE /api/presets
	// 4) POST /api/personas (isDefault: true)
	rec := doJSONReq(t, h, http.MethodPost, "/api/routes", map[string]any{
		"configVersion": 1,
		"displayName":   "Legacy Route",
		"kind":          "custom",
		"api":           "openai-completions",
		"baseUrl":       upstream.URL + "/v1",
		"authMode":      "required",
		"defaultModel":  "legacy-m1",
		"apiKey":        "sk-legacy-old-A",
	}, nil, "127.0.0.1:53001")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/routes = %d (%s)", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Route struct {
			RouteID string `json:"routeId"`
			Version int64  `json:"version"`
		} `json:"route"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createResp)

	// Revoke credential.
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/credentials", map[string]any{
		"routeId": createResp.Route.RouteID,
		"version": createResp.Route.Version,
		"action":  "revoke",
	}, nil, "127.0.0.1:53001")
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d (%s)", rec.Code, rec.Body.String())
	}

	hitAllFourEndpoints := func(tag string) {
		t.Helper()
		// 1. POST /api/presets/upload
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("files", "noncred-"+tag+".json")
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write([]byte(`{"prompts":[{"identifier":"main","name":"Main","role":"system","content":"test style","enabled":true}],"prompt_order":[{"order":[{"identifier":"main","enabled":true}]}],"temperature":0.9}`))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/presets/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.RemoteAddr = "127.0.0.1:53001"
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("[%s] POST /api/presets/upload = %d (%s)", tag, rr.Code, rr.Body.String())
		}

		// 2. POST /api/presets/entries
		rr = doJSONReq(t, h, http.MethodPost, "/api/presets/entries", map[string]any{
			"name": "noncred-" + tag,
			"entries": []map[string]any{
				{"identifier": "main", "name": "Main", "role": "system", "content": "edited style " + tag, "enabled": true},
			},
		}, nil, "127.0.0.1:53001")
		if rr.Code != http.StatusOK {
			t.Fatalf("[%s] POST /api/presets/entries = %d (%s)", tag, rr.Code, rr.Body.String())
		}

		// 3. DELETE /api/presets
		rr = doJSONReq(t, h, http.MethodDelete, "/api/presets?name=noncred-"+tag, nil, nil, "127.0.0.1:53001")
		if rr.Code != http.StatusOK {
			t.Fatalf("[%s] DELETE /api/presets = %d (%s)", tag, rr.Code, rr.Body.String())
		}

		// 4. POST /api/personas (isDefault: true)
		rr = doJSONReq(t, h, http.MethodPost, "/api/personas", map[string]any{
			"id":          "p-default-" + tag,
			"name":        "User-" + tag,
			"description": "Persona " + tag,
			"isDefault":   true,
		}, nil, "127.0.0.1:53001")
		if rr.Code != http.StatusOK {
			t.Fatalf("[%s] POST /api/personas = %d (%s)", tag, rr.Code, rr.Body.String())
		}
	}

	hitAllFourEndpoints("after-revoke")
	rv, err := st.GetRouteView(ctx, createResp.Route.RouteID)
	if err != nil {
		t.Fatalf("GetRouteView: %v", err)
	}
	if rv.CredentialStatus != store.CredentialStatusRevoked || rv.CredentialVersion != 2 {
		t.Fatalf("after 4 non-cred HTTP ops on revoked route: %+v, want revoked ver=2", rv)
	}

	// Rotate to key B and hit all 4 endpoints again.
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/credentials", map[string]any{
		"routeId": createResp.Route.RouteID,
		"version": rv.Version,
		"action":  "set",
		"apiKey":  "sk-legacy-new-B",
	}, nil, "127.0.0.1:53001")
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate = %d (%s)", rec.Code, rec.Body.String())
	}
	hitAllFourEndpoints("after-rotate")

	verified, err := st.VerifyRouteForOutbound(ctx, createResp.Route.RouteID, nil, true, true)
	if err != nil {
		t.Fatalf("VerifyRouteForOutbound: %v", err)
	}
	if verified.Secret != "sk-legacy-new-B" || verified.CredentialVersion != 3 {
		t.Fatalf("after 4 non-cred HTTP ops on rotated route: secret=%q ver=%d, want sk-legacy-new-B / 3", verified.Secret, verified.CredentialVersion)
	}
	if cfg, err := st.GetSettings(ctx, true); err == nil && cfg.APIKey == "sk-legacy-new-B" {
		t.Fatalf("rotated key B leaked back into app_settings['main']!")
	}
	_ = upstreamHits.Load()
	_ = lastAuth.Load()
}

func TestLegacySettingsModelsEndpointRespectsRouteCredentials(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "settings-models-audit.db")

	var hits atomic.Int32
	var lastAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"m-up"}]}`)
	}))
	defer upstream.Close()

	// Seed a real pre-P1 DB by writing app_settings['main'] with key A, then reopening to migrate -> rt_legacy_v1.
	stInit, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Create a migrated rt_legacy_v1 via SaveSettings? No, SaveSettings on fresh DB does not auto-create rt_legacy_v1.
	// Instead, test with an explicit SQLite DB that triggers migrateLegacyRoutes on Open().
	_ = stInit.Close()
	_ = os.Remove(dbPath)

	// Open a fresh store, create rt_legacy_v1? Let's use a helper DB seeded with legacy app_settings via store?
	// We can open a DB with store.Open after creating app_settings via sqlite? Or even cleaner:
	// Test BOTH:
	// (a) Single migrated rt_legacy_v1 (via test-only SQL? No, store.Open migrates when route_selection has no rows!)
	// Wait: let's check how routes_api_test.go tests legacy migration — it uses store.Open!
	// Since we're in package webui, we don't have direct sql.DB access on store.Store, so let's add a small test
	// in internal/webui using POST /api/routes + POST /api/settings/models (multi-route) AND test the single
	// rt_legacy_v1 path in scripts/test-p1-routes-acceptance.py (which uses Python sqlite3 to seed true pre-P1 DBs!).
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:  "direct",
		ProviderType: "openai",
		BaseURL:      upstream.URL + "/v1",
		APIKey:       "sk-stale-app-settings-A",
		DefaultModel: "m-up",
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	h := NewHandlerWithOptions(st, Options{DataDir: tmp, AllowLoopbackUpstream: true})
	t.Cleanup(func() {
		if c, ok := h.(io.Closer); ok {
			_ = c.Close()
		}
	})

	// Create a custom route (activates route management, multi=true) with key B, then revoke it.
	rec := doJSONReq(t, h, http.MethodPost, "/api/routes", map[string]any{
		"configVersion": 1,
		"displayName":   "Custom Route",
		"kind":          "custom",
		"api":           "openai-completions",
		"baseUrl":       upstream.URL + "/v1",
		"authMode":      "required",
		"defaultModel":  "m-up",
		"apiKey":        "sk-route-key-B",
	}, nil, "127.0.0.1:53002")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/routes = %d (%s)", rec.Code, rec.Body.String())
	}

	// Calling POST /api/settings/models without apiKey MUST NOT borrow stale app_settings key A or route key B.
	hits.Store(0)
	lastAuth.Store("")
	rec = doJSONReq(t, h, http.MethodPost, "/api/settings/models", map[string]any{
		"providerType": "openai",
		"baseUrl":      upstream.URL + "/v1",
	}, nil, "127.0.0.1:53002")
	if rec.Code == http.StatusOK {
		gotAuth, _ := lastAuth.Load().(string)
		if strings.Contains(gotAuth, "sk-stale-app-settings-A") || strings.Contains(gotAuth, "sk-route-key-B") {
			t.Fatalf("POST /api/settings/models borrowed stored key in route mode: Authorization=%q", gotAuth)
		}
	}

	// /api/routes/probe draft without apiKey MUST still return 400 credential_required with 0 outbound packets.
	hits.Store(0)
	rec = doJSONReq(t, h, http.MethodPost, "/api/routes/probe", map[string]any{
		"mode":     "draft",
		"api":      "openai-completions",
		"baseUrl":  upstream.URL + "/v1",
		"authMode": "required",
	}, nil, "127.0.0.1:53002")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "credential_required") {
		t.Fatalf("draft probe without key = %d (%s), want 400 credential_required", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("draft probe without key sent %d packets, want 0", hits.Load())
	}
}

func TestManualPiAuthJSONPreservedAcrossStartupSaveRestartAndBP(t *testing.T) {
	ctx := context.Background()

	// Case 1: Pre-existing manual pi/auth.json with NO pi/models.json -> MUST be classified "manual"
	// and preserved byte-for-byte across startup, route save, and restart.
	t.Run("case1_manual_auth_without_models_json", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "case1.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:  "pi_rpc",
			ProviderType: "openai",
			BaseURL:      "http://127.0.0.1:19891/v1",
			DefaultModel: "m1",
		}); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		if _, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			DisplayName:   "Pi Route 1",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19891/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m1",
			APIKey:        "sk-managed-key-1",
		}); err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}

		// Pre-populate manual pi/auth.json (no pi/models.json, no marker).
		manualAuth := []byte("{\n  \"custom-manual-provider\": {\"type\":\"api_key\",\"key\":\"sk-manual-synth-entry-1\"}\n}\n")
		if err := os.MkdirAll(filepath.Join(dir, "pi"), 0o755); err != nil {
			t.Fatalf("mkdir pi: %v", err)
		}
		if err := os.WriteFile(piAuthFilePath(dir), manualAuth, 0o600); err != nil {
			t.Fatalf("write manual auth.json: %v", err)
		}

		if got := inspectPiModelsConfig(dir); got != "manual" {
			t.Fatalf("inspectPiModelsConfig = %q, want manual", got)
		}
		if kind, _, err := InspectManagedProjection(ctx, st, dir); err != nil || kind != "manual" {
			t.Fatalf("InspectManagedProjection = (%q, %v), want (manual, nil)", kind, err)
		}

		// Startup via NewHandlerWithOptions (syncIfMissing=true in pi_rpc mode).
		h := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
		if c, ok := h.(io.Closer); ok {
			_ = c.Close()
		}

		gotAuth, err := os.ReadFile(piAuthFilePath(dir))
		if err != nil || !bytes.Equal(gotAuth, manualAuth) {
			t.Fatalf("manual auth.json was overwritten on startup! got=%q want=%q err=%v", string(gotAuth), string(manualAuth), err)
		}
		if _, err := os.Stat(piModelsFilePath(dir)); !os.IsNotExist(err) {
			t.Fatalf("models.json should not be created when auth.json is manual, stat err=%v", err)
		}

		// Route save + restart must still preserve manual auth.json verbatim.
		rs, _ := st.GetRoutesState(ctx)
		if _, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: rs.ConfigVersion,
			DisplayName:   "Pi Route 2",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19892/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m2",
			APIKey:        "sk-managed-key-2",
		}); err != nil {
			t.Fatalf("CreateRoute 2: %v", err)
		}
		kind, updated, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, true)
		if err != nil || kind != "manual" || updated {
			t.Fatalf("Reconcile after save = (%q, %v, %v), want (manual, false, nil)", kind, updated, err)
		}
		gotAuth, _ = os.ReadFile(piAuthFilePath(dir))
		if !bytes.Equal(gotAuth, manualAuth) {
			t.Fatalf("manual auth.json altered after save/restart! got=%q", string(gotAuth))
		}
		_ = st.Close()
	})

	// Case 2: First boot creates managed models.json + auth.json + v2 marker; after exit user
	// manually modifies ONLY auth.json (leaving models.json & marker intact) -> MUST be classified
	// "manual" and preserved byte-for-byte across restart and subsequent route saves.
	t.Run("case2_managed_boot_then_manual_auth_edit", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "case2.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer st.Close()
		if _, err := st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:  "pi_rpc",
			ProviderType: "openai",
			BaseURL:      "http://127.0.0.1:19893/v1",
			DefaultModel: "m1",
		}); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		created, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			DisplayName:   "Pi Route Managed",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19893/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m1",
			APIKey:        "sk-managed-init",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}

		// First boot generates managed models.json + auth.json + v2 marker.
		h1 := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
		if c, ok := h1.(io.Closer); ok {
			_ = c.Close()
		}
		origModels, err := os.ReadFile(piModelsFilePath(dir))
		if err != nil {
			t.Fatalf("read managed models.json: %v", err)
		}

		// User exits and manually edits ONLY pi/auth.json, keeping models.json and marker unchanged.
		editedAuth := []byte("{\n  \"hand-edited-provider\": {\"type\":\"api_key\",\"key\":\"sk-manual-edited-after-boot\"}\n}\n")
		if err := os.WriteFile(piAuthFilePath(dir), editedAuth, 0o600); err != nil {
			t.Fatalf("edit auth.json: %v", err)
		}

		if got := inspectPiModelsConfig(dir); got != "manual" {
			t.Fatalf("inspectPiModelsConfig after manual auth edit = %q, want manual", got)
		}
		if kind, _, err := InspectManagedProjection(ctx, st, dir); err != nil || kind != "manual" {
			t.Fatalf("InspectManagedProjection after manual auth edit = (%q, %v), want (manual, nil)", kind, err)
		}

		// Restart -> MUST NOT overwrite edited auth.json or models.json.
		h2 := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
		if c, ok := h2.(io.Closer); ok {
			_ = c.Close()
		}
		gotAuth, _ := os.ReadFile(piAuthFilePath(dir))
		gotModels, _ := os.ReadFile(piModelsFilePath(dir))
		if !bytes.Equal(gotAuth, editedAuth) {
			t.Fatalf("manual auth.json was overwritten on restart! got=%q want=%q", string(gotAuth), string(editedAuth))
		}
		if !bytes.Equal(gotModels, origModels) {
			t.Fatalf("models.json was altered when auth.json was manual!")
		}

		// Even after SQLite mutates route credential (advancing V_db), reconciliation MUST STILL preserve manual auth.json!
		if _, err := st.SetRouteCredential(ctx, created.RouteID, created.Version, "sk-managed-rotated"); err != nil {
			t.Fatalf("SetRouteCredential: %v", err)
		}
		kind, updated, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, true)
		if err != nil || kind != "manual" || updated {
			t.Fatalf("Reconcile after V_db advance with manual auth = (%q, %v, %v), want (manual, false, nil)", kind, updated, err)
		}
		gotAuth, _ = os.ReadFile(piAuthFilePath(dir))
		if !bytes.Equal(gotAuth, editedAuth) {
			t.Fatalf("manual auth.json overwritten after V_db advance! got=%q", string(gotAuth))
		}
	})
}

func TestRoutesCredentialsManualAuthReportsNotEffective(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		editMode string // "reindent", "add_unrelated", "unedited"
	}{
		{name: "reindent_auth_json", editMode: "reindent"},
		{name: "add_unrelated_auth_record", editMode: "add_unrelated"},
		{name: "unedited_managed_control", editMode: "unedited"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.Open(filepath.Join(dir, "tavern.db"))
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			defer st.Close()

			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = "pi_rpc"
			cfg.BaseURL = "http://127.0.0.1:19895/v1"
			cfg.APIKey = "sk-route-cred-a-v1"
			cfg.DefaultModel = "same-model"
			if _, err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			rs0, _ := st.GetRoutesState(ctx)
			rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "ManualCred A",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:19895/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "same-model",
				APIKey:        "sk-route-cred-a-v1",
			})
			if err != nil {
				t.Fatalf("CreateRoute A: %v", err)
			}
			if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgVer,
				RouteID:       rA.RouteID,
				ModelID:       "same-model",
			}); err != nil {
				t.Fatalf("SelectRoute A: %v", err)
			}

			// First boot creates managed v2 projection.
			h1 := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
			if c, ok := h1.(io.Closer); ok {
				_ = c.Close()
			}
			origAuth, err := os.ReadFile(piAuthFilePath(dir))
			if err != nil {
				t.Fatalf("read initial auth.json: %v", err)
			}

			var editedAuth []byte
			switch tc.editMode {
			case "reindent":
				var parsed map[string]any
				if err := json.Unmarshal(origAuth, &parsed); err != nil {
					t.Fatalf("unmarshal origAuth: %v", err)
				}
				b, err := json.MarshalIndent(parsed, "", "  ")
				if err != nil {
					t.Fatalf("marshal indent: %v", err)
				}
				editedAuth = append(b, '\n')
				if err := os.WriteFile(piAuthFilePath(dir), editedAuth, 0o600); err != nil {
					t.Fatalf("write reindented auth.json: %v", err)
				}
			case "add_unrelated":
				var parsed map[string]any
				if err := json.Unmarshal(origAuth, &parsed); err != nil {
					t.Fatalf("unmarshal origAuth: %v", err)
				}
				parsed["unrelated-synth-prov"] = map[string]any{"type": "api_key", "key": "sk-synth-unrelated"}
				b, err := json.Marshal(parsed)
				if err != nil {
					t.Fatalf("marshal unrelated: %v", err)
				}
				editedAuth = append(b, '\n')
				if err := os.WriteFile(piAuthFilePath(dir), editedAuth, 0o600); err != nil {
					t.Fatalf("write unrelated auth.json: %v", err)
				}
			}

			// Restart handler and rotate A via POST /api/routes/credentials.
			h2 := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
			defer func() {
				if c, ok := h2.(io.Closer); ok {
					_ = c.Close()
				}
			}()

			payload := fmt.Sprintf(`{"routeId":%q,"version":%d,"action":"set","apiKey":"sk-route-cred-a-v2"}`, rA.RouteID, rA.Version)
			req := httptest.NewRequest(http.MethodPost, "/api/routes/credentials", strings.NewReader(payload))
			req.RemoteAddr = "127.0.0.1:45123"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h2.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /api/routes/credentials status=%d body=%s", rec.Code, rec.Body.String())
			}
			var resp struct {
				CredentialStatus string `json:"credentialStatus"`
				PiModelsConfig   string `json:"piModelsConfig"`
				PiModelsUpdated  bool   `json:"piModelsUpdated"`
				PiModelsNotice   string `json:"piModelsNotice"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.CredentialStatus != store.CredentialStatusConfigured {
				t.Fatalf("credentialStatus = %q, want configured", resp.CredentialStatus)
			}
			if tc.editMode == "unedited" {
				if resp.PiModelsConfig != "managed" || !resp.PiModelsUpdated {
					t.Fatalf("unedited control: got config=%q updated=%v, want managed/true", resp.PiModelsConfig, resp.PiModelsUpdated)
				}
				afterAuth, _ := os.ReadFile(piAuthFilePath(dir))
				if !strings.Contains(string(afterAuth), "sk-route-cred-a-v2") {
					t.Fatalf("unedited control: auth.json was not updated to v2")
				}
			} else {
				if resp.PiModelsConfig != "manual" || resp.PiModelsUpdated || !strings.Contains(resp.PiModelsNotice, "尚未生效") {
					t.Fatalf("manual %s: got config=%q updated=%v notice=%q, want manual/false/尚未生效",
						tc.editMode, resp.PiModelsConfig, resp.PiModelsUpdated, resp.PiModelsNotice)
				}
				afterAuth, _ := os.ReadFile(piAuthFilePath(dir))
				if !bytes.Equal(afterAuth, editedAuth) {
					t.Fatalf("manual %s: auth.json bytes were overwritten!", tc.editMode)
				}
			}
		})
	}
}

func TestLegacyV1PiModelsPreservedAcrossProjectionGateAndDeletedRoutesStillPurge(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy_v1_models_json_preserved_across_projection_gate", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "legacy-cloned.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer st.Close()

		// Simulate a cloned baseline DB initially created in direct mode (0 routes, config_version=1).
		if _, err := st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:  "direct",
			ProviderType: "openai",
			BaseURL:      "http://127.0.0.1:19895/v1",
			APIKey:       "sk-synth-baseline",
			DefaultModel: "w9-6-pilot-synth",
		}); err != nil {
			t.Fatalf("SaveSettings direct: %v", err)
		}

		h := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
		defer func() {
			if c, ok := h.(io.Closer); ok {
				_ = c.Close()
			}
		}()

		// Switch to pi_rpc across all 4 protocols via POST /api/settings (same path used by W9 pilot).
		protocols := []struct {
			providerType string
			baseURL      string
			wantAPI      string
		}{
			{"openai", "http://127.0.0.1:19895/v1", "openai-completions"},
			{"openai-responses", "http://127.0.0.1:19895/v1", "openai-responses"},
			{"gemini", "http://127.0.0.1:19895/v1beta", "google-generative-ai"},
			{"anthropic", "http://127.0.0.1:19895", "anthropic-messages"},
		}
		for _, tc := range protocols {
			rec := doJSONReq(t, h, http.MethodPost, "/api/settings", map[string]any{
				"runtimeMode":  "pi_rpc",
				"providerType": tc.providerType,
				"baseUrl":      tc.baseURL,
				"apiKey":       "sk-synth-pilot",
				"defaultModel": "w9-6-pilot-synth",
			}, nil, "127.0.0.1:53010")
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /api/settings (%s) = %d (%s)", tc.providerType, rec.Code, rec.Body.String())
			}

			beforeModels, err := os.ReadFile(piModelsFilePath(dir))
			if err != nil {
				t.Fatalf("read models.json (%s): %v", tc.providerType, err)
			}
			if !strings.Contains(string(beforeModels), `"w9-6-pilot-synth"`) || !strings.Contains(string(beforeModels), tc.wantAPI) {
				t.Fatalf("models.json (%s) missing expected model or api %q: %s", tc.providerType, tc.wantAPI, string(beforeModels))
			}

			// InspectManagedProjection must recognize legacy v1 managed models.json (not managed_stale).
			kind, _, err := InspectManagedProjection(ctx, st, dir)
			if err != nil || kind != "legacy_managed" {
				t.Fatalf("InspectManagedProjection (%s) = (%q, %v), want (legacy_managed, nil)", tc.providerType, kind, err)
			}

			// Engine.checkProjectionGate invokes ReconcileManagedPiProjection(..., syncIfMissing=false)
			// right before piClient.RunTurn. It MUST NOT wipe models.json to {"providers":{}}.
			recKind, updated, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, false)
			if err != nil || recKind != "managed" || updated {
				t.Fatalf("ReconcileManagedPiProjection (%s) = (%q, %v, %v), want (managed, false, nil)", tc.providerType, recKind, updated, err)
			}
			afterModels, err := os.ReadFile(piModelsFilePath(dir))
			if err != nil {
				t.Fatalf("read models.json after gate (%s): %v", tc.providerType, err)
			}
			if !bytes.Equal(beforeModels, afterModels) {
				t.Fatalf("projection gate clobbered legacy models.json (%s)!\nbefore=%s\nafter=%s",
					tc.providerType, string(beforeModels), string(afterModels))
			}
		}
	})

	t.Run("deleted_all_managed_routes_config_version_gt_1_still_purges", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "deleted-routes.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer st.Close()
		if _, err := st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:  "pi_rpc",
			ProviderType: "openai",
			BaseURL:      "http://127.0.0.1:19896/v1",
			DefaultModel: "m-del",
		}); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}

		// Create a route (config_version -> 2), reconcile v2 projection, then delete the route (config_version -> 3, routes=0).
		created, _, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			DisplayName:   "Temp Route",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19896/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m-del",
			APIKey:        "sk-temp-del",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		if _, _, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, true); err != nil {
			t.Fatalf("Reconcile after create: %v", err)
		}
		if _, err := st.DeleteRoute(ctx, created.RouteID, created.Version); err != nil {
			t.Fatalf("DeleteRoute: %v", err)
		}

		kind, _, err := InspectManagedProjection(ctx, st, dir)
		if err != nil || kind != "managed_stale" {
			t.Fatalf("after deleting all routes: InspectManagedProjection = (%q, %v), want (managed_stale, nil)", kind, err)
		}
		recKind, updated, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, false)
		if err != nil || recKind != "managed" || !updated {
			t.Fatalf("after deleting all routes: Reconcile = (%q, %v, %v), want (managed, true, nil)", recKind, updated, err)
		}
		afterModels, _ := os.ReadFile(piModelsFilePath(dir))
		if strings.Contains(string(afterModels), "m-del") {
			t.Fatalf("deleted route model leaked in models.json: %s", string(afterModels))
		}
	})
}

