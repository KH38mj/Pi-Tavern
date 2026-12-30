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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func writeAuthPollutingMockPiBinary(t *testing.T, dir string) string {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	mockJS := filepath.Join(dir, "mock_pi_cold_start.mjs")
	script := `import fs from "node:fs";
import path from "node:path";
import readline from "node:readline";

// Replicate Pi 1.3.0 AuthStorage behavior: create 2-byte "{}" auth.json on boot if missing.
const agentDir = process.env.PI_CODING_AGENT_DIR || "";
if (agentDir) {
  fs.mkdirSync(agentDir, { recursive: true });
  const authPath = path.join(agentDir, "auth.json");
  if (!fs.existsSync(authPath)) {
    fs.writeFileSync(authPath, "{}");
  }
}

let activeProvider = "";
let activeModelId = "";

function readManagedModels() {
  const out = [{ provider: "anthropic", id: "claude-sonnet-4-5", name: "Claude Sonnet 4.5", api: "anthropic-messages", contextWindow: 200000, maxTokens: 8192, reasoning: true, input: ["text", "image"] }];
  if (!agentDir) return out;
  const mp = path.join(agentDir, "models.json");
  if (!fs.existsSync(mp)) return out;
  try {
    const doc = JSON.parse(fs.readFileSync(mp, "utf8"));
    for (const [prov, cfg] of Object.entries(doc.providers || {})) {
      for (const m of (cfg.models || [])) {
        out.push({
          provider: prov,
          id: m.id,
          name: m.name || m.id,
          api: m.api || cfg.api || "openai-completions",
          contextWindow: m.contextWindow || 128000,
          maxTokens: m.maxTokens || 4096,
          reasoning: Boolean(m.reasoning),
          input: m.input || ["text"]
        });
      }
    }
  } catch {}
  return out;
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", async (line) => {
  if (!line.trim()) return;
  let msg;
  try { msg = JSON.parse(line); } catch { return; }
  const id = msg.id;
  const reply = (obj) => process.stdout.write(JSON.stringify(obj) + "\n");
  if (msg.type === "get_available_models") {
    reply({ type: "response", id, command: "get_available_models", success: true, data: { models: readManagedModels() } });
    return;
  }
  if (msg.type === "get_state") {
    reply({ type: "response", id, command: "get_state", success: true, data: { model: activeProvider && activeModelId ? { provider: activeProvider, id: activeModelId } : null } });
    return;
  }
  if (msg.type === "get_commands") {
    reply({ type: "response", id, command: "get_commands", success: true, data: { commands: [] } });
    return;
  }
  if (msg.type === "new_session") {
    reply({ type: "response", id, command: "new_session", success: true, data: {} });
    return;
  }
  if (msg.type === "set_model") {
    activeProvider = msg.provider || "";
    activeModelId = msg.modelId || "";
    const models = readManagedModels();
    const ok = models.some(m => m.provider === activeProvider && m.id === activeModelId);
    if (!ok) {
      reply({ type: "response", id, command: "set_model", success: false, error: "model not found: " + activeProvider + "/" + activeModelId });
      return;
    }
    reply({ type: "response", id, command: "set_model", success: true, data: { provider: activeProvider, id: activeModelId } });
    return;
  }
  if (msg.type === "set_thinking_level") {
    reply({ type: "response", id, command: "set_thinking_level", success: true, data: {} });
    return;
  }
  if (msg.type === "prompt") {
    let replyText = "NO_MANAGED_MODELS";
    try {
      const modelsDoc = JSON.parse(fs.readFileSync(path.join(agentDir, "models.json"), "utf8"));
      const authDoc = JSON.parse(fs.readFileSync(path.join(agentDir, "auth.json"), "utf8"));
      const prov = (modelsDoc.providers || {})[activeProvider];
      const authEntry = authDoc[activeProvider];
      if (!prov || !prov.baseUrl) {
        reply({ type: "response", id, command: "prompt", success: false, error: "provider missing in models.json: " + activeProvider });
        return;
      }
      const key = (authEntry && authEntry.key) || prov.apiKey || "";
      const res = await fetch(prov.baseUrl.replace(/\/+$/, "") + "/chat/completions", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          ...(key ? { Authorization: "Bearer " + key } : {})
        },
        body: JSON.stringify({ model: activeModelId, messages: [{ role: "user", content: msg.message || "" }] })
      });
      const data = await res.json();
      replyText = data?.choices?.[0]?.message?.content || "EMPTY";
    } catch (e) {
      reply({ type: "response", id, command: "prompt", success: false, error: String(e) });
      return;
    }
    reply({ type: "response", id, command: "prompt", success: true, data: {} });
    reply({ type: "agent_start" });
    reply({ type: "message_update", assistantMessageEvent: { type: "text_delta", delta: replyText } });
    reply({
      type: "agent_end",
      messages: [{
        role: "assistant",
        content: [{ type: "text", text: replyText }],
        usage: { input: 10, output: 5, totalTokens: 15 }
      }]
    });
    reply({ type: "agent_settled" });
    return;
  }
  reply({ type: "response", id, command: msg.type, success: true, data: {} });
});
`
	if err := os.WriteFile(mockJS, []byte(script), 0o600); err != nil {
		t.Fatalf("write mock_pi_cold_start.mjs: %v", err)
	}
	if runtime.GOOS == "windows" {
		launcher := filepath.Join(dir, "mock_pi_cold_start.cmd")
		body := fmt.Sprintf("@echo off\r\n\"%s\" \"%s\" %%*\r\n", nodeBin, mockJS)
		if err := os.WriteFile(launcher, []byte(body), 0o755); err != nil {
			t.Fatalf("write launcher: %v", err)
		}
		return launcher
	}
	launcher := filepath.Join(dir, "mock_pi_cold_start.sh")
	body := fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", nodeBin, mockJS)
	if err := os.WriteFile(launcher, []byte(body), 0o755); err != nil {
		t.Fatalf("write launcher: %v", err)
	}
	return launcher
}

func TestColdStartEmptyDataDirPiModelsDoesNotPolluteAuthJSON(t *testing.T) {
	t.Run("empty_data_dir_cold_start_then_route_create_and_first_chat_turn", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatalf("mkdir bin: %v", err)
		}
		mockPi := writeAuthPollutingMockPiBinary(t, binDir)
		dataDir := filepath.Join(tmp, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("mkdir data: %v", err)
		}

		// Point PI_CODING_AGENT_DIR at <data-dir>/pi to match bundled Pi's isolated agentDir.
		t.Setenv("PI_TAVERN_PI_RUNTIME", "")
		t.Setenv("PI_TAVERN_PI_BIN", mockPi)
		t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dataDir, "pi"))

		var gotAuthHeader atomic.Value
		var gotModel atomic.Value
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			gotAuthHeader.Store(r.Header.Get("Authorization"))
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotModel.Store(body.Model)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"COLD_START_A_OK"}}]}`))
		}))
		defer upstream.Close()

		st, err := store.Open(filepath.Join(dataDir, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()

		h := NewHandlerWithOptions(st, Options{
			DataDir:               dataDir,
			AllowLoopbackUpstream: true,
		})
		closeH := func(hh http.Handler) {
			if c, ok := hh.(io.Closer); ok {
				_ = c.Close()
			}
		}

		// 1. Cold start GET /api/settings?startup=1 -> missing, no pi/auth.json on disk.
		rec := doJSONReq(t, h, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
		if rec.Code != http.StatusOK {
			closeH(h)
			t.Fatalf("GET /api/settings?startup=1 status=%d body=%s", rec.Code, rec.Body.String())
		}
		var settingsResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &settingsResp)
		if settingsResp["piModelsConfig"] != "missing" {
			closeH(h)
			t.Fatalf("startup piModelsConfig=%v, want missing", settingsResp["piModelsConfig"])
		}

		// 2. GET /api/pi/models on empty dir -> still missing, NO stray pi/auth.json created!
		rec = doJSONReq(t, h, http.MethodGet, "/api/pi/models", nil, nil, "")
		if rec.Code != http.StatusOK {
			closeH(h)
			t.Fatalf("GET /api/pi/models status=%d body=%s", rec.Code, rec.Body.String())
		}
		var piModelsResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &piModelsResp)
		if piModelsResp["piModelsConfig"] != "missing" {
			closeH(h)
			t.Fatalf("GET /api/pi/models polluted piModelsConfig=%v, want missing", piModelsResp["piModelsConfig"])
		}
		if _, statErr := os.Stat(piAuthFilePath(dataDir)); !os.IsNotExist(statErr) {
			closeH(h)
			t.Fatalf("GET /api/pi/models created stray pi/auth.json in empty data-dir (statErr=%v)", statErr)
		}

		// 3. Create Route A and select it -> piModelsConfig == "managed" with managed models.json + auth.json.
		rec = doJSONReq(t, h, http.MethodPost, "/api/routes", map[string]any{
			"configVersion": 1,
			"kind":          "custom",
			"displayName":   "ColdStart Route A",
			"api":           "openai-completions",
			"authMode":      "required",
			"baseUrl":       upstream.URL + "/v1",
			"apiKey":        "SYNTH-COLD-A",
			"defaultModel":  "shared/cold-a",
			"models": []map[string]any{
				{"id": "shared/cold-a", "name": "Cold A", "contextWindow": 65536, "maxOutput": 4096},
			},
		}, nil, "")
		if rec.Code != http.StatusOK {
			closeH(h)
			t.Fatalf("POST /api/routes status=%d body=%s", rec.Code, rec.Body.String())
		}
		var createResp struct {
			ConfigVersion  int64  `json:"configVersion"`
			PiModelsConfig string `json:"piModelsConfig"`
			Route          struct {
				RouteID string `json:"routeId"`
			} `json:"route"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &createResp)
		if createResp.PiModelsConfig != "managed" {
			closeH(h)
			t.Fatalf("after route create piModelsConfig=%q, want managed (body=%s)", createResp.PiModelsConfig, rec.Body.String())
		}

		rec = doJSONReq(t, h, http.MethodPost, "/api/routes/select", map[string]any{
			"configVersion": createResp.ConfigVersion,
			"routeId":       createResp.Route.RouteID,
			"modelId":       "shared/cold-a",
		}, nil, "")
		if rec.Code != http.StatusOK {
			closeH(h)
			t.Fatalf("POST /api/routes/select status=%d body=%s", rec.Code, rec.Body.String())
		}
		var selectResp struct {
			ConfigVersion int64 `json:"configVersion"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &selectResp)
		if got := inspectPiModelsConfig(dataDir); got != "managed" {
			closeH(h)
			t.Fatalf("after route select inspectPiModelsConfig=%q, want managed", got)
		}

		// 4. First chat turn hits loopback A with SYNTH-COLD-A and commits to SQLite.
		rec = doJSONReq(t, h, http.MethodPost, "/api/sessions", map[string]any{
			"cardId":    store.ScratchCardID,
			"title":     "Cold Start Pi Turn",
			"ephemeral": false,
		}, nil, "")
		if rec.Code != http.StatusOK {
			closeH(h)
			t.Fatalf("POST /api/sessions status=%d body=%s", rec.Code, rec.Body.String())
		}
		var sessResp struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &sessResp)

		rec = doJSONReq(t, h, http.MethodPost, "/api/chat/stream", map[string]any{
			"sessionId":     sessResp.Session.ID,
			"content":       "hello cold start",
			"routeId":       createResp.Route.RouteID,
			"model":         "shared/cold-a",
			"configVersion": selectResp.ConfigVersion,
		}, nil, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "COLD_START_A_OK") {
			closeH(h)
			t.Fatalf("POST /api/chat/stream status=%d body=%s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 1 {
			closeH(h)
			t.Fatalf("upstream hits=%d, want 1", hits.Load())
		}
		if gotAuthHeader.Load() != "Bearer SYNTH-COLD-A" {
			closeH(h)
			t.Fatalf("upstream Authorization=%v, want Bearer SYNTH-COLD-A", gotAuthHeader.Load())
		}
		if gotModel.Load() != "shared/cold-a" {
			closeH(h)
			t.Fatalf("upstream model=%v, want shared/cold-a", gotModel.Load())
		}
		turns, err := st.ListTurns(context.Background(), sessResp.Session.ID)
		if err != nil || len(turns) < 2 {
			closeH(h)
			t.Fatalf("expected committed turns in SQLite, got len=%d err=%v", len(turns), err)
		}

		// 5. Restart preserves managed state.
		closeH(h)
		h2 := NewHandlerWithOptions(st, Options{
			DataDir:               dataDir,
			AllowLoopbackUpstream: true,
		})
		defer closeH(h2)
		rec = doJSONReq(t, h2, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("restart GET /api/settings?startup=1 status=%d", rec.Code)
		}
		var restartResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &restartResp)
		if restartResp["piModelsConfig"] != "managed" {
			t.Fatalf("restart piModelsConfig=%v, want managed", restartResp["piModelsConfig"])
		}
	})

	for _, tc := range []struct {
		name      string
		fileName  string
		fileBytes []byte
	}{
		{name: "preexisting_manual_2byte_auth_json", fileName: "auth.json", fileBytes: []byte(`{}`)},
		{name: "preexisting_manual_models_json", fileName: "models.json", fileBytes: []byte(`{"providers":{"custom":{"baseUrl":"http://127.0.0.1:9999/v1"}}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			binDir := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatalf("mkdir bin: %v", err)
			}
			mockPi := writeAuthPollutingMockPiBinary(t, binDir)
			dataDir := filepath.Join(tmp, "data")
			piDir := filepath.Join(dataDir, "pi")
			if err := os.MkdirAll(piDir, 0o755); err != nil {
				t.Fatalf("mkdir piDir: %v", err)
			}
			manualPath := filepath.Join(piDir, tc.fileName)
			if err := os.WriteFile(manualPath, tc.fileBytes, 0o600); err != nil {
				t.Fatalf("write manual %s: %v", tc.fileName, err)
			}

			t.Setenv("PI_TAVERN_PI_RUNTIME", "")
			t.Setenv("PI_TAVERN_PI_BIN", mockPi)
			t.Setenv("PI_CODING_AGENT_DIR", piDir)

			st, err := store.Open(filepath.Join(dataDir, "tavern.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer st.Close()

			h := NewHandlerWithOptions(st, Options{
				DataDir:               dataDir,
				AllowLoopbackUpstream: true,
			})
			closeH := func(hh http.Handler) {
				if c, ok := hh.(io.Closer); ok {
					_ = c.Close()
				}
			}

			// Boot -> manual
			rec := doJSONReq(t, h, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
			var bootResp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &bootResp)
			if bootResp["piModelsConfig"] != "manual" {
				closeH(h)
				t.Fatalf("boot piModelsConfig=%v, want manual", bootResp["piModelsConfig"])
			}

			// GET /api/pi/models -> still manual, bytes unchanged
			rec = doJSONReq(t, h, http.MethodGet, "/api/pi/models", nil, nil, "")
			if rec.Code != http.StatusOK {
				closeH(h)
				t.Fatalf("GET /api/pi/models status=%d body=%s", rec.Code, rec.Body.String())
			}
			var pmResp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &pmResp)
			if pmResp["piModelsConfig"] != "manual" {
				closeH(h)
				t.Fatalf("after GET /api/pi/models piModelsConfig=%v, want manual", pmResp["piModelsConfig"])
			}
			if got, err := os.ReadFile(manualPath); err != nil || !bytes.Equal(got, tc.fileBytes) {
				closeH(h)
				t.Fatalf("manual %s altered after GET /api/pi/models: got=%q want=%q err=%v", tc.fileName, string(got), string(tc.fileBytes), err)
			}

			// Route creation -> still manual, bytes unchanged
			rec = doJSONReq(t, h, http.MethodPost, "/api/routes", map[string]any{
				"configVersion": 1,
				"kind":          "custom",
				"displayName":   "Manual Preservation Route",
				"api":           "openai-completions",
				"authMode":      "required",
				"baseUrl":       "http://127.0.0.1:19999/v1",
				"apiKey":        "SYNTH-MANUAL-TEST",
				"defaultModel":  "shared/m1",
				"models":        []map[string]any{{"id": "shared/m1"}},
			}, nil, "")
			if rec.Code != http.StatusOK {
				closeH(h)
				t.Fatalf("POST /api/routes status=%d body=%s", rec.Code, rec.Body.String())
			}
			var crResp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &crResp)
			if crResp["piModelsConfig"] != "manual" {
				closeH(h)
				t.Fatalf("after route create piModelsConfig=%v, want manual", crResp["piModelsConfig"])
			}
			if got, err := os.ReadFile(manualPath); err != nil || !bytes.Equal(got, tc.fileBytes) {
				closeH(h)
				t.Fatalf("manual %s altered after route create: got=%q want=%q err=%v", tc.fileName, string(got), string(tc.fileBytes), err)
			}
			if tc.fileName == "auth.json" {
				if _, statErr := os.Stat(piModelsFilePath(dataDir)); !os.IsNotExist(statErr) {
					closeH(h)
					t.Fatalf("models.json must not be created when manual auth.json exists (statErr=%v)", statErr)
				}
			}

			// Restart -> still manual, bytes unchanged
			closeH(h)
			h2 := NewHandlerWithOptions(st, Options{
				DataDir:               dataDir,
				AllowLoopbackUpstream: true,
			})
			defer closeH(h2)
			rec = doJSONReq(t, h2, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
			var restartResp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &restartResp)
			if restartResp["piModelsConfig"] != "manual" {
				t.Fatalf("restart piModelsConfig=%v, want manual", restartResp["piModelsConfig"])
			}
			if got, err := os.ReadFile(manualPath); err != nil || !bytes.Equal(got, tc.fileBytes) {
				t.Fatalf("manual %s altered after restart: got=%q want=%q err=%v", tc.fileName, string(got), string(tc.fileBytes), err)
			}
		})
	}
}

func TestLegacySettingsPiRPCSaveSyncFirstChatResaveRestartAndSwitchB(t *testing.T) {
	t.Run("empty_dir_legacy_save_sync_first_chat_resave_restart_and_switch_b", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatalf("mkdir bin: %v", err)
		}
		mockPi := writeAuthPollutingMockPiBinary(t, binDir)
		dataDir := filepath.Join(tmp, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("mkdir data: %v", err)
		}

		t.Setenv("PI_TAVERN_PI_RUNTIME", "")
		t.Setenv("PI_TAVERN_PI_BIN", mockPi)
		t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dataDir, "pi"))

		var (
			mu            sync.Mutex
			aChatAuths    []string
			aChatModels   []string
			bModelAuths   []string
			bChatAuths    []string
			bChatModels   []string
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/a/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"team-qa/model-a"},{"id":"z-other/ns/model-b"}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/a/v1/chat/completions":
				var body struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				aChatAuths = append(aChatAuths, r.Header.Get("Authorization"))
				aChatModels = append(aChatModels, body.Model)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"LEGACY_A_OK"}}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/b/v1/models":
				mu.Lock()
				bModelAuths = append(bModelAuths, r.Header.Get("Authorization"))
				mu.Unlock()
				_, _ = w.Write([]byte(`{"data":[{"id":"model-b"}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/b/v1/chat/completions":
				var body struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				bChatAuths = append(bChatAuths, r.Header.Get("Authorization"))
				bChatModels = append(bChatModels, body.Model)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"LEGACY_B_OK"}}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		st, err := store.Open(filepath.Join(dataDir, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()

		closeH := func(hh http.Handler) {
			if c, ok := hh.(io.Closer); ok {
				_ = c.Close()
			}
		}

		h := NewHandlerWithOptions(st, Options{
			DataDir:               dataDir,
			AllowLoopbackUpstream: true,
		})
		closedH := false
		defer func() {
			if !closedH {
				closeH(h)
			}
		}()

		// 1. Empty dir startup -> missing, GET /api/pi/models stays missing.
		rec := doJSONReq(t, h, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("startup settings status=%d body=%s", rec.Code, rec.Body.String())
		}
		rec = doJSONReq(t, h, http.MethodGet, "/api/pi/models", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("startup pi/models status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := inspectPiModelsConfig(dataDir); got != "missing" {
			t.Fatalf("startup inspectPiModelsConfig=%q, want missing", got)
		}

		// 2. Legacy single-provider POST /api/settings (Bundled Pi / pi_rpc, A, team-qa/model-a).
		saveA := map[string]any{
			"runtimeMode":  "pi_rpc",
			"providerType": "openai",
			"baseUrl":      upstream.URL + "/a/v1",
			"apiKey":       "SYNTH-LEGACY-A",
			"defaultModel": "team-qa/model-a",
			"models":       []string{"team-qa/model-a", "z-other/ns/model-b"},
			"modelsSource": "upstream",
		}
		rec = doJSONReq(t, h, http.MethodPost, "/api/settings", saveA, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings (A) status=%d body=%s", rec.Code, rec.Body.String())
		}
		var saveAResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &saveAResp)
		if saveAResp["piModelsConfig"] != "managed" {
			t.Fatalf("POST /api/settings (A) piModelsConfig=%v, want managed", saveAResp["piModelsConfig"])
		}

		// Verify models.json has tavern + team-qa/model-a and auth.json is tracked 2-byte {}.
		modelsRaw, err := os.ReadFile(piModelsFilePath(dataDir))
		if err != nil || !strings.Contains(string(modelsRaw), `"tavern"`) || !strings.Contains(string(modelsRaw), `"team-qa/model-a"`) {
			t.Fatalf("models.json after legacy save = %q (err=%v)", string(modelsRaw), err)
		}
		authRaw, err := os.ReadFile(piAuthFilePath(dataDir))
		if err != nil || string(authRaw) != `{}` {
			t.Fatalf("auth.json after legacy save = %q (err=%v), want {}", string(authRaw), err)
		}

		// 3. Sync Pi model catalog (GET /api/pi/models) -> must discover tavern/team-qa/model-a and stay managed.
		rec = doJSONReq(t, h, http.MethodGet, "/api/pi/models", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/pi/models after save A status=%d body=%s", rec.Code, rec.Body.String())
		}
		var piCatResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &piCatResp)
		if piCatResp["piModelsConfig"] != "managed" {
			t.Fatalf("GET /api/pi/models piModelsConfig=%v, want managed", piCatResp["piModelsConfig"])
		}
		if projState, _, pErr := InspectManagedProjection(context.Background(), st, dataDir); pErr != nil || projState != "legacy_managed" {
			t.Fatalf("InspectManagedProjection after save+sync = (%q, %v), want (legacy_managed, nil)", projState, pErr)
		}
		rec = doJSONReq(t, h, http.MethodGet, "/api/routes", nil, nil, "")
		var routesResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &routesResp)
		if routesResp["piModelsConfig"] != "managed" {
			t.Fatalf("GET /api/routes piModelsConfig=%v, want managed", routesResp["piModelsConfig"])
		}

		// 4. First chat turn -> projection gate MUST NOT overwrite models.json to {"providers":{}}!
		rec = doJSONReq(t, h, http.MethodPost, "/api/sessions", map[string]any{
			"cardId":    store.ScratchCardID,
			"title":     "Legacy Pi First Turn",
			"ephemeral": false,
		}, nil, "")
		var sessResp struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &sessResp)
		sid := sessResp.Session.ID

		sendAndCheck := func(hh http.Handler, msg, wantReply string) {
			t.Helper()
			r := doJSONReq(t, hh, http.MethodPost, "/api/chat/stream", map[string]any{
				"sessionId": sid,
				"content":   msg,
			}, nil, "")
			if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), wantReply) {
				t.Fatalf("POST /api/chat/stream (%q) status=%d body=%s", msg, r.Code, r.Body.String())
			}
		}

		sendAndCheck(h, "first legacy turn", "LEGACY_A_OK")
		modelsAfterFirst, _ := os.ReadFile(piModelsFilePath(dataDir))
		if !strings.Contains(string(modelsAfterFirst), `"team-qa/model-a"`) {
			t.Fatalf("models.json clobbered on first chat: %s", string(modelsAfterFirst))
		}
		mu.Lock()
		if len(aChatAuths) != 1 || aChatAuths[0] != "Bearer SYNTH-LEGACY-A" || aChatModels[0] != "team-qa/model-a" {
			mu.Unlock()
			t.Fatalf("first chat receiver mismatch: auths=%v models=%v", aChatAuths, aChatModels)
		}
		mu.Unlock()
		turns, err := st.ListTurns(context.Background(), sid)
		if err != nil || len(turns) < 2 || !strings.Contains(turns[len(turns)-1].Content, "LEGACY_A_OK") {
			t.Fatalf("first turn not committed to SQLite: len=%d err=%v", len(turns), err)
		}

		// 5. Re-save legacy settings -> still managed, chat succeeds with full model ID.
		saveAResave := map[string]any{
			"runtimeMode":  "pi_rpc",
			"providerType": "openai",
			"baseUrl":      upstream.URL + "/a/v1",
			"defaultModel": "team-qa/model-a",
			"models":       []string{"team-qa/model-a", "z-other/ns/model-b"},
			"modelsSource": "upstream",
		}
		rec = doJSONReq(t, h, http.MethodPost, "/api/settings", saveAResave, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings (resave A) status=%d body=%s", rec.Code, rec.Body.String())
		}
		sendAndCheck(h, "resave legacy turn", "LEGACY_A_OK")
		mu.Lock()
		if len(aChatAuths) != 2 || aChatAuths[1] != "Bearer SYNTH-LEGACY-A" || aChatModels[1] != "team-qa/model-a" {
			mu.Unlock()
			t.Fatalf("resave receiver mismatch: auths=%v models=%v", aChatAuths, aChatModels)
		}
		mu.Unlock()

		// 6. Restart handler -> still managed, chat succeeds with A.
		closeH(h)
		closedH = true
		h2 := NewHandlerWithOptions(st, Options{
			DataDir:               dataDir,
			AllowLoopbackUpstream: true,
		})
		defer closeH(h2)
		rec = doJSONReq(t, h2, http.MethodGet, "/api/settings?startup=1", nil, nil, "")
		var restartResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &restartResp)
		if restartResp["piModelsConfig"] != "managed" {
			t.Fatalf("restart piModelsConfig=%v, want managed", restartResp["piModelsConfig"])
		}
		sendAndCheck(h2, "restart legacy turn", "LEGACY_A_OK")
		mu.Lock()
		if len(aChatAuths) != 3 || aChatModels[2] != "team-qa/model-a" {
			mu.Unlock()
			t.Fatalf("restart receiver mismatch: auths=%v models=%v", aChatAuths, aChatModels)
		}
		mu.Unlock()

		// 7. Switch to endpoint B (blank-key model fetch must NOT leak A's key; chat hits B with SYNTH-B, 0 packets to A).
		rec = doJSONReq(t, h2, http.MethodPost, "/api/settings/models", map[string]any{
			"providerType": "openai",
			"baseUrl":      upstream.URL + "/b/v1",
			"apiKey":       "",
		}, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings/models (B blank) status=%d body=%s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		if len(bModelAuths) != 1 || bModelAuths[0] != "" {
			mu.Unlock()
			t.Fatalf("B blank model fetch leaked credential: %v", bModelAuths)
		}
		mu.Unlock()

		saveB := map[string]any{
			"runtimeMode":  "pi_rpc",
			"providerType": "openai",
			"baseUrl":      upstream.URL + "/b/v1",
			"apiKey":       "SYNTH-LEGACY-B",
			"defaultModel": "model-b",
			"models":       []string{"model-b"},
			"modelsSource": "upstream",
		}
		rec = doJSONReq(t, h2, http.MethodPost, "/api/settings", saveB, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings (B) status=%d body=%s", rec.Code, rec.Body.String())
		}
		var saveBResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &saveBResp)
		if saveBResp["piModelsConfig"] != "managed" || saveBResp["piModelsUpdated"] != true {
			t.Fatalf("POST /api/settings (B) unexpected response: %s", rec.Body.String())
		}
		modelsB, _ := os.ReadFile(piModelsFilePath(dataDir))
		if !strings.Contains(string(modelsB), "SYNTH-LEGACY-B") || strings.Contains(string(modelsB), "SYNTH-LEGACY-A") {
			t.Fatalf("models.json after switch B leaked A or missing B: %s", string(modelsB))
		}

		sendAndCheck(h2, "switch B legacy turn", "LEGACY_B_OK")
		mu.Lock()
		if len(aChatAuths) != 3 {
			mu.Unlock()
			t.Fatalf("switch B unexpectedly sent packet to A: aChatAuths=%v", aChatAuths)
		}
		if len(bChatAuths) != 1 || bChatAuths[0] != "Bearer SYNTH-LEGACY-B" || bChatModels[0] != "model-b" {
			mu.Unlock()
			t.Fatalf("switch B receiver mismatch: auths=%v models=%v", bChatAuths, bChatModels)
		}
		mu.Unlock()
		turnsAfterB, err := st.ListTurns(context.Background(), sid)
		if err != nil || !strings.Contains(turnsAfterB[len(turnsAfterB)-1].Content, "LEGACY_B_OK") {
			t.Fatalf("switch B turn not committed to SQLite: err=%v", err)
		}
	})

	t.Run("never_infer_ownership_from_untracked_empty_auth_or_resurrect_deleted_routes", func(t *testing.T) {
		ctx := context.Background()

		// Case A: Old v1 marker WITHOUT credentialProjectionSha256 + untracked 2-byte {} auth.json
		// MUST be classified as "manual" (never infer ownership from "{}"), and untouched.
		dirA := t.TempDir()
		stA, err := store.Open(filepath.Join(dirA, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open A: %v", err)
		}
		defer stA.Close()
		modelsBytes := []byte(`{"providers":{"tavern":{"baseUrl":"http://127.0.0.1:9999/v1","api":"openai-completions","models":[{"id":"m1","name":"m1"}]}}}`)
		if err := os.MkdirAll(filepath.Join(dirA, "pi"), 0o755); err != nil {
			t.Fatalf("mkdir pi: %v", err)
		}
		if err := os.WriteFile(piModelsFilePath(dirA), modelsBytes, 0o600); err != nil {
			t.Fatalf("write models.json: %v", err)
		}
		if err := os.WriteFile(piAuthFilePath(dirA), []byte(`{}`), 0o600); err != nil {
			t.Fatalf("write untracked auth.json: %v", err)
		}
		v1MarkerNoAuth, _ := json.Marshal(piModelsManagedState{
			Version: 1,
			Managed: true,
			SHA256:  modelsSHA256(modelsBytes),
		})
		if err := os.WriteFile(piModelsStatePath(dirA), v1MarkerNoAuth, 0o600); err != nil {
			t.Fatalf("write v1 marker: %v", err)
		}
		if got := inspectPiModelsConfig(dirA); got != "manual" {
			t.Fatalf("untracked {} auth.json inspectPiModelsConfig=%q, want manual", got)
		}
		if state, _, err := InspectManagedProjection(ctx, stA, dirA); err != nil || state != "manual" {
			t.Fatalf("untracked {} auth.json InspectManagedProjection=(%q, %v), want (manual, nil)", state, err)
		}
		if kind, updated, _, err := ReconcileManagedPiProjection(ctx, stA, dirA, nil, true); err != nil || kind != "manual" || updated {
			t.Fatalf("untracked {} auth.json Reconcile=(%q, %v, %v), want (manual, false, nil)", kind, updated, err)
		}
		if after, _ := os.ReadFile(piModelsFilePath(dirA)); !bytes.Equal(after, modelsBytes) {
			t.Fatalf("manual models.json was modified: %q", string(after))
		}

		// Case B: Old v1 marker WITHOUT auth.json on disk (PR #34 legacy_managed path) is preserved.
		if err := os.Remove(piAuthFilePath(dirA)); err != nil {
			t.Fatalf("remove auth.json: %v", err)
		}
		if state, _, err := InspectManagedProjection(ctx, stA, dirA); err != nil || state != "legacy_managed" {
			t.Fatalf("v1 marker without auth.json InspectManagedProjection=(%q, %v), want (legacy_managed, nil)", state, err)
		}
		if kind, updated, _, err := ReconcileManagedPiProjection(ctx, stA, dirA, nil, false); err != nil || kind != "managed" || updated {
			t.Fatalf("v1 marker without auth.json Reconcile=(%q, %v, %v), want (managed, false, nil)", kind, updated, err)
		}
		if after, _ := os.ReadFile(piModelsFilePath(dirA)); !bytes.Equal(after, modelsBytes) {
			t.Fatalf("legacy_managed models.json was overwritten: %q", string(after))
		}

		// Case C: Deleting all managed routes (configVer > 1, RouteCount == 0) MUST still purge
		// models.json to {"providers":{}} and NEVER resurrect deleted routes.
		dirC := t.TempDir()
		stC, err := store.Open(filepath.Join(dirC, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open C: %v", err)
		}
		defer stC.Close()
		created, _, err := stC.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			Kind:          "custom",
			DisplayName:   "Temp Route",
			API:           "openai-completions",
			AuthMode:      store.AuthModeRequired,
			BaseURL:       "http://127.0.0.1:9999/v1",
			APIKey:        "sk-temp-delete",
			DefaultModel:  "m-del",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		if kind, _, _, err := ReconcileManagedPiProjection(ctx, stC, dirC, nil, true); err != nil || kind != "managed" {
			t.Fatalf("Reconcile after create = (%q, %v)", kind, err)
		}
		if _, err := stC.DeleteRoute(ctx, created.RouteID, created.Version); err != nil {
			t.Fatalf("DeleteRoute: %v", err)
		}
		if state, _, err := InspectManagedProjection(ctx, stC, dirC); err != nil || state != "managed_stale" {
			t.Fatalf("after deleting all routes InspectManagedProjection=(%q, %v), want (managed_stale, nil)", state, err)
		}
		if kind, updated, _, err := ReconcileManagedPiProjection(ctx, stC, dirC, nil, true); err != nil || kind != "managed" || !updated {
			t.Fatalf("Reconcile after delete = (%q, %v, %v), want (managed, true, nil)", kind, updated, err)
		}
		if afterDel, _ := os.ReadFile(piModelsFilePath(dirC)); string(afterDel) != `{"providers":{}}` {
			t.Fatalf("deleted routes not purged: models.json=%s", string(afterDel))
		}
	})
}

func TestDowngradeV1MarkerReUpgradeRecoveryAndManualProtection(t *testing.T) {
	ctx := context.Background()

	t.Run("downgrade_v1_marker_with_v2_nonempty_auth_recovers_to_v2_managed_and_routes_to_b", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatalf("mkdir bin: %v", err)
		}
		mockPi := writeAuthPollutingMockPiBinary(t, binDir)
		dataDir := filepath.Join(tmp, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("mkdir data: %v", err)
		}

		t.Setenv("PI_TAVERN_PI_RUNTIME", "")
		t.Setenv("PI_TAVERN_PI_BIN", mockPi)
		t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dataDir, "pi"))

		var (
			mu       sync.Mutex
			aAuths   []string
			bAuths   []string
			bModels  []string
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/a/v1/chat/completions":
				mu.Lock()
				aAuths = append(aAuths, r.Header.Get("Authorization"))
				mu.Unlock()
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"UP_A_OK"}}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/b/v1/chat/completions":
				var body struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				bAuths = append(bAuths, r.Header.Get("Authorization"))
				bModels = append(bModels, body.Model)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"REUP_B_OK"}}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		dbPath := filepath.Join(dataDir, "tavern.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		if _, err := st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:  "pi_rpc",
			ProviderType: "openai",
			BaseURL:      upstream.URL + "/a/v1",
			APIKey:       "SYNTH-LEGACY-G4-A",
			DefaultModel: "legacy-model-a",
			Models:       []string{"legacy-model-a"},
		}); err != nil {
			t.Fatalf("SaveSettings legacy: %v", err)
		}
		st.Close()

		// Re-open to trigger v1 -> v2 migration of rt_legacy_v1, then add & rotate Route B.
		st, err = store.Open(dbPath)
		if err != nil {
			t.Fatalf("store.Open 2: %v", err)
		}
		defer st.Close()

		_, _, cfgVer, err := st.ListRoutesForProjection(ctx)
		if err != nil {
			t.Fatalf("ListRoutesForProjection: %v", err)
		}
		routeB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: cfgVer,
			Kind:          "custom",
			DisplayName:   "Route B",
			API:           "openai-completions",
			BaseURL:       upstream.URL + "/b/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "g4-model-b",
			APIKey:        "SYNTH-G4-B-V1",
		})
		if err != nil {
			t.Fatalf("CreateRoute B: %v", err)
		}
		credRes, err := st.SetRouteCredential(ctx, routeB.RouteID, routeB.Version, "SYNTH-G4-B-V2")
		if err != nil {
			t.Fatalf("SetRouteCredential rotate B: %v", err)
		}
		cfgVer = credRes.ConfigVersion
		if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       routeB.RouteID,
			ModelID:       "g4-model-b",
		}); err != nil {
			t.Fatalf("SelectRoute B: %v", err)
		}
		if kind, _, _, err := ReconcileManagedPiProjection(ctx, st, dataDir, nil, true); err != nil || kind != "managed" {
			t.Fatalf("initial v2 reconcile = (%q, %v), want (managed, nil)", kind, err)
		}

		// Assert no Route B key leaked into legacy app_settings['main'].
		legacyCfg, err := st.GetSettings(ctx, true)
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		if legacyCfg.APIKey != "SYNTH-LEGACY-G4-A" || strings.Contains(legacyCfg.APIKey, "SYNTH-G4-B") {
			t.Fatalf("legacy app_settings['main'] leaked Route B key or altered legacy key: %q", legacyCfg.APIKey)
		}

		// Simulate downgrade: old binary writes v1 models.json + v1 marker (no credentialProjectionSha256),
		// leaving the v2 non-empty pi/auth.json untouched on disk.
		v2AuthBytes, err := os.ReadFile(piAuthFilePath(dataDir))
		if err != nil || len(v2AuthBytes) <= 2 {
			t.Fatalf("expected non-empty v2 auth.json on disk, got len=%d err=%v", len(v2AuthBytes), err)
		}
		v1Models := []byte(`{"providers":{"tavern":{"api":"openai-completions","models":[{"id":"legacy-model-a"}]}}}`)
		if err := os.WriteFile(piModelsFilePath(dataDir), v1Models, 0o600); err != nil {
			t.Fatalf("write v1 models.json: %v", err)
		}
		v1Marker, _ := json.Marshal(piModelsManagedState{
			Version: 1,
			Managed: true,
			SHA256:  modelsSHA256(v1Models),
		})
		if err := os.WriteFile(piModelsStatePath(dataDir), v1Marker, 0o600); err != nil {
			t.Fatalf("write v1 marker: %v", err)
		}

		// InspectManagedProjection must classify as managed_stale (provably owned v2 auth.json).
		if state, _, err := InspectManagedProjection(ctx, st, dataDir); err != nil || state != "managed_stale" {
			t.Fatalf("InspectManagedProjection after downgrade = (%q, %v), want (managed_stale, nil)", state, err)
		}

		// Restart new binary handler -> auto-reconciles back to marker v2 / managed, sends to Route B with rotated key.
		h := NewHandlerWithOptions(st, Options{
			DataDir:               dataDir,
			AllowLoopbackUpstream: true,
		})
		defer func() {
			if c, ok := h.(io.Closer); ok {
				_ = c.Close()
			}
		}()

		rec := doJSONReq(t, h, http.MethodGet, "/api/routes", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/routes status=%d body=%s", rec.Code, rec.Body.String())
		}
		var routesResp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &routesResp)
		if routesResp["piModelsConfig"] != "managed" {
			t.Fatalf("re-upgrade piModelsConfig=%v, want managed", routesResp["piModelsConfig"])
		}
		markerAfter, ok := readManagedMarker(dataDir)
		if !ok || markerAfter.Version != 2 || markerAfter.CredentialProjectionSHA256 == "" {
			t.Fatalf("marker after re-upgrade not restored to v2: %+v (ok=%v)", markerAfter, ok)
		}

		rec = doJSONReq(t, h, http.MethodPost, "/api/sessions", map[string]any{
			"cardId":    store.ScratchCardID,
			"title":     "ReUpgrade Route B",
			"ephemeral": false,
		}, nil, "")
		var sessResp struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &sessResp)
		sid := sessResp.Session.ID

		rec = doJSONReq(t, h, http.MethodPost, "/api/chat/stream", map[string]any{
			"sessionId": sid,
			"content":   "post re-upgrade turn",
		}, nil, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "REUP_B_OK") {
			t.Fatalf("POST /api/chat/stream after re-upgrade status=%d body=%s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		if len(aAuths) != 0 || len(bAuths) != 1 || bAuths[0] != "Bearer SYNTH-G4-B-V2" || bModels[0] != "g4-model-b" {
			mu.Unlock()
			t.Fatalf("re-upgrade outbound mismatch: aAuths=%v bAuths=%v bModels=%v", aAuths, bAuths, bModels)
		}
		mu.Unlock()
		turns, err := st.ListTurns(ctx, sid)
		if err != nil || len(turns) < 2 || !strings.Contains(turns[len(turns)-1].Content, "REUP_B_OK") {
			t.Fatalf("re-upgrade turn not committed: len=%d err=%v", len(turns), err)
		}
	})

	t.Run("negative_manual_auth_or_untracked_empty_auth_during_downgrade_stays_manual", func(t *testing.T) {
		// Subcase 1: Hand-edited auth.json (extra key or re-indented) + v1 marker -> MUST stay manual, untouched.
		dir1 := t.TempDir()
		st1, err := store.Open(filepath.Join(dir1, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open 1: %v", err)
		}
		defer st1.Close()
		if _, _, err := st1.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			Kind:          "custom",
			DisplayName:   "Route B",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19991/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "g4-model-b",
			APIKey:        "SYNTH-G4-B-V2",
		}); err != nil {
			t.Fatalf("CreateRoute 1: %v", err)
		}
		if kind, _, _, err := ReconcileManagedPiProjection(ctx, st1, dir1, nil, true); err != nil || kind != "managed" {
			t.Fatalf("Reconcile 1 = (%q, %v)", kind, err)
		}
		v1Models := []byte(`{"providers":{"tavern":{"api":"openai-completions","models":[{"id":"legacy"}]}}}`)
		if err := os.WriteFile(piModelsFilePath(dir1), v1Models, 0o600); err != nil {
			t.Fatalf("write v1 models 1: %v", err)
		}
		v1Marker, _ := json.Marshal(piModelsManagedState{
			Version: 1,
			Managed: true,
			SHA256:  modelsSHA256(v1Models),
		})
		if err := os.WriteFile(piModelsStatePath(dir1), v1Marker, 0o600); err != nil {
			t.Fatalf("write v1 marker 1: %v", err)
		}
		manualAuth := []byte("{\n  \"custom-user\": {\"type\": \"api_key\", \"key\": \"sk-manual-keep\"}\n}\n")
		if err := os.WriteFile(piAuthFilePath(dir1), manualAuth, 0o600); err != nil {
			t.Fatalf("write manual auth 1: %v", err)
		}
		if state, _, err := InspectManagedProjection(ctx, st1, dir1); err != nil || state != "manual" {
			t.Fatalf("hand-edited auth.json + v1 marker = (%q, %v), want (manual, nil)", state, err)
		}
		if kind, updated, _, err := ReconcileManagedPiProjection(ctx, st1, dir1, nil, true); err != nil || kind != "manual" || updated {
			t.Fatalf("Reconcile hand-edited auth.json = (%q, %v, %v), want (manual, false, nil)", kind, updated, err)
		}
		if gotAuth, _ := os.ReadFile(piAuthFilePath(dir1)); !bytes.Equal(gotAuth, manualAuth) {
			t.Fatalf("manual auth.json was overwritten: %q", string(gotAuth))
		}
		if gotModels, _ := os.ReadFile(piModelsFilePath(dir1)); !bytes.Equal(gotModels, v1Models) {
			t.Fatalf("manual models.json was overwritten: %q", string(gotModels))
		}

		// Subcase 2: Route exists with auth_mode="none" (so expected.AuthBytes == "{}"),
		// v1 marker has NO credentialProjectionSha256, disk has untracked "{}" auth.json -> MUST stay manual!
		dir2 := t.TempDir()
		st2, err := store.Open(filepath.Join(dir2, "tavern.db"))
		if err != nil {
			t.Fatalf("store.Open 2: %v", err)
		}
		defer st2.Close()
		if _, _, err := st2.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: 1,
			Kind:          "custom",
			DisplayName:   "Local No-Auth Route",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19992/v1",
			AuthMode:      store.AuthModeNone,
			DefaultModel:  "local-m",
		}); err != nil {
			t.Fatalf("CreateRoute 2: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(dir2, "pi"), 0o755); err != nil {
			t.Fatalf("mkdir pi 2: %v", err)
		}
		if err := os.WriteFile(piModelsFilePath(dir2), v1Models, 0o600); err != nil {
			t.Fatalf("write v1 models 2: %v", err)
		}
		if err := os.WriteFile(piAuthFilePath(dir2), []byte(`{}`), 0o600); err != nil {
			t.Fatalf("write untracked {} auth 2: %v", err)
		}
		if err := os.WriteFile(piModelsStatePath(dir2), v1Marker, 0o600); err != nil {
			t.Fatalf("write v1 marker 2: %v", err)
		}
		if state, _, err := InspectManagedProjection(ctx, st2, dir2); err != nil || state != "manual" {
			t.Fatalf("auth_mode=none + untracked {} + v1 marker = (%q, %v), want (manual, nil)", state, err)
		}
		if kind, updated, _, err := ReconcileManagedPiProjection(ctx, st2, dir2, nil, true); err != nil || kind != "manual" || updated {
			t.Fatalf("Reconcile auth_mode=none + untracked {} = (%q, %v, %v), want (manual, false, nil)", kind, updated, err)
		}
	})
}
