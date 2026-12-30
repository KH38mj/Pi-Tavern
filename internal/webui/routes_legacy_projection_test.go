package webui

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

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

	t.Run("legacy_v1_with_empty_auth_json_from_pi_boot_preserved", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "legacy-pi-auth.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer st.Close()
		h := NewHandlerWithOptions(st, Options{DataDir: dir, AllowLoopbackUpstream: true})
		defer func() {
			if c, ok := h.(io.Closer); ok {
				_ = c.Close()
			}
		}()

		rec := doJSONReq(t, h, http.MethodPost, "/api/settings", map[string]any{
			"runtimeMode":  "pi_rpc",
			"providerType": "gemini",
			"baseUrl":      "http://127.0.0.1:19895/v1beta",
			"apiKey":       "sk-synth-pilot",
			"defaultModel": "w9-6-pilot-synth",
		}, nil, "127.0.0.1:53011")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings = %d (%s)", rec.Code, rec.Body.String())
		}
		beforeModels, err := os.ReadFile(piModelsFilePath(dir))
		if err != nil {
			t.Fatalf("read models.json: %v", err)
		}

		// Simulate Pi 1.3.0 AuthStorage writing a 2-byte "{}" auth.json on boot.
		if err := os.WriteFile(piAuthFilePath(dir), []byte(`{}`), 0o600); err != nil {
			t.Fatalf("write empty auth.json: %v", err)
		}
		kind, _, err := InspectManagedProjection(ctx, st, dir)
		if err != nil || kind != "legacy_managed" {
			t.Fatalf("InspectManagedProjection with Pi boot {} auth.json = (%q, %v), want (legacy_managed, nil)", kind, err)
		}
		recKind, updated, _, err := ReconcileManagedPiProjection(ctx, st, dir, nil, false)
		if err != nil || recKind != "managed" || updated {
			t.Fatalf("ReconcileManagedPiProjection = (%q, %v, %v), want (managed, false, nil)", recKind, updated, err)
		}
		afterModels, err := os.ReadFile(piModelsFilePath(dir))
		if err != nil || !bytes.Equal(beforeModels, afterModels) {
			t.Fatalf("models.json was altered after Pi boot {} auth.json: err=%v", err)
		}
	})

	t.Run("pr35_manual_protection_preserved_for_preexisting_auth_and_nonempty_auth", func(t *testing.T) {
		// Case A: Pre-existing manual 2-byte "{}" auth.json with no models.json/marker -> manual, untouched.
		dirA := t.TempDir()
		stA, err := store.Open(filepath.Join(dirA, "manual-a.db"))
		if err != nil {
			t.Fatalf("open A: %v", err)
		}
		defer stA.Close()
		if err := os.MkdirAll(filepath.Join(dirA, "pi"), 0o755); err != nil {
			t.Fatalf("mkdir pi A: %v", err)
		}
		manualEmpty := []byte(`{}`)
		if err := os.WriteFile(piAuthFilePath(dirA), manualEmpty, 0o600); err != nil {
			t.Fatalf("write auth A: %v", err)
		}
		kindA, _, err := InspectManagedProjection(ctx, stA, dirA)
		if err != nil || kindA != "manual" {
			t.Fatalf("preexisting manual {} auth.json = (%q, %v), want (manual, nil)", kindA, err)
		}
		recKindA, updatedA, _, err := ReconcileManagedPiProjection(ctx, stA, dirA, nil, true)
		if err != nil || recKindA != "manual" || updatedA {
			t.Fatalf("Reconcile manual A = (%q, %v, %v), want (manual, false, nil)", recKindA, updatedA, err)
		}
		if _, statErr := os.Stat(piModelsFilePath(dirA)); !os.IsNotExist(statErr) {
			t.Fatalf("models.json must not be created when manual auth.json exists: %v", statErr)
		}

		// Case B: Legacy v1 models.json + manual non-empty auth.json -> manual, both untouched.
		dirB := t.TempDir()
		stB, err := store.Open(filepath.Join(dirB, "manual-b.db"))
		if err != nil {
			t.Fatalf("open B: %v", err)
		}
		defer stB.Close()
		hB := NewHandlerWithOptions(stB, Options{DataDir: dirB, AllowLoopbackUpstream: true})
		defer func() {
			if c, ok := hB.(io.Closer); ok {
				_ = c.Close()
			}
		}()
		rec := doJSONReq(t, hB, http.MethodPost, "/api/settings", map[string]any{
			"runtimeMode":  "pi_rpc",
			"providerType": "openai",
			"baseUrl":      "http://127.0.0.1:19895/v1",
			"apiKey":       "sk-synth-b",
			"defaultModel": "w9-6-pilot-synth",
		}, nil, "127.0.0.1:53012")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings B = %d", rec.Code)
		}
		manualCreds := []byte(`{"anthropic":{"type":"api_key","key":"sk-manual-user"}}`)
		if err := os.WriteFile(piAuthFilePath(dirB), manualCreds, 0o600); err != nil {
			t.Fatalf("write manual auth B: %v", err)
		}
		kindB, _, err := InspectManagedProjection(ctx, stB, dirB)
		if err != nil || kindB != "manual" {
			t.Fatalf("legacy models + manual non-empty auth.json = (%q, %v), want (manual, nil)", kindB, err)
		}
		gotAuthB, err := os.ReadFile(piAuthFilePath(dirB))
		if err != nil || !bytes.Equal(gotAuthB, manualCreds) {
			t.Fatalf("manual auth.json B altered: err=%v got=%q", err, string(gotAuthB))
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
