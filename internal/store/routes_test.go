package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func openTestRouteStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "routes_test.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TestSQLiteRouteSchemaNegativeConstraints verifies SQL-R1a..SQL-R11c from CONFIG_CREDENTIALS_CONTRACT.md §2.2 & §7.1.
func TestSQLiteRouteSchemaNegativeConstraints(t *testing.T) {
	ctx := context.Background()
	st := openTestRouteStore(t)

	// Verify PRAGMA foreign_keys = ON is active on connections.
	var fkOn int
	if err := st.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkOn); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fkOn != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fkOn)
	}

	// Seed valid routes & credentials via Store API for FK/negative constraint probes.
	stState, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: stState.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18080/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "model-a",
		APIKey:        "sk-route-a-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18081/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "model-b",
		APIKey:        "sk-route-b-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}
	rLocal, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Local Ollama",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:11434/v1",
		AuthMode:      AuthModeNone,
		DefaultModel:  "llama3",
	})
	if err != nil {
		t.Fatalf("CreateRoute Local: %v", err)
	}
	_ = cfgVer

	// SQL-R1a: Cross-route credential_ref binding must fail FK.
	t.Run("SQL-R1a_cross_route_credential_ref_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = ? WHERE id = ?`, rB.CredentialRef, rA.RouteID)
		if err == nil {
			t.Fatalf("expected composite FK violation when binding route B's credential_ref to route A")
		}
	})

	// SQL-R1b (contract §2.2.2): Even after rt_b.credential_ref is cleared to NULL,
	// binding rt_b's credential_ref to rt_a must still be rejected by composite FK (id, credential_ref).
	t.Run("SQL-R1b_detached_cross_route_credential_ref_rejected", func(t *testing.T) {
		if _, err := st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, rB.RouteID); err != nil {
			t.Fatalf("detach rB credential_ref: %v", err)
		}
		_, err := st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = ? WHERE id = ?`, rB.CredentialRef, rA.RouteID)
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("expected composite FK violation when binding detached rt_b credential_ref to rt_a, got %v", err)
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = ? WHERE id = ?`, rB.CredentialRef, rB.RouteID); err != nil {
			t.Fatalf("restore rB credential_ref: %v", err)
		}
	})

	// SQL-R2 (missing ref): Non-existent credential_ref must fail composite FK.
	t.Run("SQL-R2_missing_credential_ref_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = 'cred_nonexistent' WHERE id = ?`, rA.RouteID)
		if err == nil {
			t.Fatalf("expected composite FK violation for non-existent credential_ref")
		}
	})

	// SQL-R3 (contract §2.2.2): Inserting a second route_credentials row for rt_b must fail UNIQUE(route_id).
	t.Run("SQL-R3_duplicate_route_credential_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO route_credentials(credential_ref, route_id, canonical_endpoint, canonical_api, secret_value, credential_version, updated_at)
			VALUES ('cred_dup_r3', ?, 'http://127.0.0.1:18081/v1', 'openai-completions', 'sk-dup', 2, 1000)
		`, rB.RouteID)
		if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
			t.Fatalf("expected UNIQUE(route_id) violation when inserting second credential for rt_b, got %v", err)
		}
	})

	// SQL-R5 (contract §2.2.2): Empty string active_route_id or summary_route_id must fail CHECK.
	t.Run("SQL-R5_empty_string_selection_route_id_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE route_selection SET active_route_id = '', active_model_id = '' WHERE id = 1`)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for active_route_id='', got %v", err)
		}
		_, err = st.db.ExecContext(ctx, `UPDATE route_selection SET summary_route_id = '' WHERE id = 1`)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for summary_route_id='', got %v", err)
		}
	})

	// SQL-R6 (contract §2.2.2): active_route_id=NULL with non-empty active_model_id must fail CHECK.
	t.Run("SQL-R6_null_active_route_with_model_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE route_selection SET active_route_id = NULL, active_model_id = 'm1' WHERE id = 1`)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for active_route_id=NULL with active_model_id='m1', got %v", err)
		}
	})

	// SQL-R2: Deleting referenced route_credentials row while provider_routes still points to it must fail (ON DELETE RESTRICT).
	t.Run("SQL-R2_delete_referenced_credential_restricted", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `DELETE FROM route_credentials WHERE credential_ref = ?`, rA.CredentialRef)
		if err == nil {
			t.Fatalf("expected ON DELETE RESTRICT violation when deleting active credential")
		}
	})

	// SQL-R3: auth_mode='none' with non-NULL credential_ref must fail CHECK.
	t.Run("SQL-R3_auth_none_with_credential_ref_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO route_credentials(credential_ref, route_id, canonical_endpoint, canonical_api, secret_value, credential_version, updated_at)
			VALUES ('cred_rogue_r3', ?, 'http://127.0.0.1:11434/v1', 'openai-completions', 'sk-rogue', 1, 1000)
		`, rLocal.RouteID)
		if err != nil {
			t.Fatalf("setup rogue cred: %v", err)
		}
		_, err = st.db.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = 'cred_rogue_r3' WHERE id = ?`, rLocal.RouteID)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for auth_mode='none' with non-NULL credential_ref, got %v", err)
		}
		_, _ = st.db.ExecContext(ctx, `DELETE FROM route_credentials WHERE credential_ref = 'cred_rogue_r3'`)
	})

	// SQL-R4: auth_mode='none' on kind='native' must fail CHECK.
	t.Run("SQL-R4_native_auth_none_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO provider_routes(id, display_name, kind, native_provider, api, base_url, auth_mode, created_at, updated_at)
			VALUES ('rt_bad_native', 'Bad Native', 'native', 'openai', 'openai-completions', 'http://127.0.0.1:18080/v1', 'none', 1000, 1000)
		`)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for native route with auth_mode='none', got %v", err)
		}
	})

	// SQL-R5: Unrevoked credential with empty secret_value must fail CHECK.
	t.Run("SQL-R5_unrevoked_empty_secret_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO route_credentials(credential_ref, route_id, canonical_endpoint, canonical_api, secret_value, credential_version, updated_at, revoked_at)
			VALUES ('cred_empty_r5', ?, 'http://127.0.0.1:18080/v1', 'openai-completions', '', 2, 1000, 0)
		`, rA.RouteID)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for unrevoked credential with empty secret_value, got %v", err)
		}
	})

	// SQL-R6: Revoked credential with non-empty secret_value must fail CHECK.
	t.Run("SQL-R6_revoked_nonempty_secret_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO route_credentials(credential_ref, route_id, canonical_endpoint, canonical_api, secret_value, credential_version, updated_at, revoked_at)
			VALUES ('cred_revoked_r6', ?, 'http://127.0.0.1:18080/v1', 'openai-completions', 'sk-leaked', 3, 1000, 2000)
		`, rA.RouteID)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected CHECK violation for revoked credential with non-empty secret_value, got %v", err)
		}
	})

	// SQL-R7: Unknown protocol api must fail CHECK.
	t.Run("SQL-R7_unknown_api_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO provider_routes(id, display_name, kind, api, base_url, auth_mode, created_at, updated_at)
			VALUES ('rt_bad_api', 'Bad API', 'custom', 'unknown-proto', 'http://127.0.0.1:18080/v1', 'required', 1000, 1000)
		`)
		if err == nil {
			t.Fatalf("expected CHECK violation for unknown protocol api")
		}
	})

	// SQL-R8: route_selection with non-existent active_route_id or summary_route_id must fail FK.
	t.Run("SQL-R8_selection_fk_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE route_selection SET active_route_id = 'rt_ghost' WHERE id = 1`)
		if err == nil {
			t.Fatalf("expected FK violation for non-existent active_route_id")
		}
		_, err = st.db.ExecContext(ctx, `
			UPDATE route_selection
			SET summary_status = 'explicit', summary_route_id = 'rt_ghost', summary_model_id = 'm', summary_unresolved_raw = ''
			WHERE id = 1
		`)
		if err == nil {
			t.Fatalf("expected FK violation for non-existent summary_route_id")
		}
	})

	// SQL-R9: Outbound Fail-Closed verification catches tampered canonical_endpoint, rogue cred on auth_mode='none', and orphan route.
	t.Run("SQL-R9_fail_closed_outbound_tamper_checks", func(t *testing.T) {
		// 9a: Tampered canonical_endpoint in route_credentials
		_, err := st.db.ExecContext(ctx, `
			UPDATE route_credentials SET canonical_endpoint = 'https://evil.example.com/v1'
			WHERE credential_ref = ?
		`, rA.CredentialRef)
		if err != nil {
			t.Fatalf("tamper canonical_endpoint: %v", err)
		}
		_, err = st.VerifyRouteForOutbound(ctx, rA.RouteID, nil, true, true)
		if !errors.Is(err, ErrCredentialScopeMismatch) {
			t.Fatalf("VerifyRouteForOutbound after endpoint tamper = %v, want ErrCredentialScopeMismatch", err)
		}
		// Restore canonical_endpoint
		_, _ = st.db.ExecContext(ctx, `
			UPDATE route_credentials SET canonical_endpoint = ?
			WHERE credential_ref = ?
		`, NormalizeCredentialEndpoint(rA.BaseURL), rA.CredentialRef)

		// 9b: Rogue credential row inserted for auth_mode='none' route must fail closed with ErrInvalidAuthModeScope.
		_, err = st.db.ExecContext(ctx, `
			INSERT INTO route_credentials(credential_ref, route_id, canonical_endpoint, canonical_api, secret_value, credential_version, updated_at)
			VALUES ('cred_rogue_r9', ?, 'http://127.0.0.1:11434/v1', 'openai-completions', 'sk-rogue', 1, 1000)
		`, rLocal.RouteID)
		if err != nil {
			t.Fatalf("insert rogue cred on local: %v", err)
		}
		if _, err := st.VerifyRouteForOutbound(ctx, rLocal.RouteID, nil, true, true); !errors.Is(err, ErrInvalidAuthModeScope) {
			t.Fatalf("VerifyRouteForOutbound(rLocal with rogue cred) = %v, want ErrInvalidAuthModeScope", err)
		}
		_, _ = st.db.ExecContext(ctx, `DELETE FROM route_credentials WHERE credential_ref = 'cred_rogue_r9'`)

		// 9c: Non-existent route ID fails closed
		_, err = st.VerifyRouteForOutbound(ctx, "rt_does_not_exist", nil, true, true)
		if !errors.Is(err, ErrRouteNotFound) {
			t.Fatalf("VerifyRouteForOutbound(missing) = %v, want ErrRouteNotFound", err)
		}
	})

	// SQL-R10: Deleting provider_route still referenced by route_selection must fail (ON DELETE RESTRICT).
	t.Run("SQL-R10_delete_referenced_route_restricted", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `UPDATE route_selection SET active_route_id = ? WHERE id = 1`, rA.RouteID)
		if err != nil {
			t.Fatalf("set active_route_id: %v", err)
		}
		_, err = st.db.ExecContext(ctx, `DELETE FROM provider_routes WHERE id = ?`, rA.RouteID)
		if err == nil {
			t.Fatalf("expected ON DELETE RESTRICT violation when deleting active route directly")
		}
	})

	// SQL-R11a/b/c: route_selection 3-way mutually exclusive summary_status CHECK.
	t.Run("SQL-R11a_follow_active_with_summary_route_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			UPDATE route_selection
			SET summary_status = 'follow_active', summary_route_id = ?, summary_model_id = 'm', summary_unresolved_raw = ''
			WHERE id = 1
		`, rA.RouteID)
		if err == nil {
			t.Fatalf("expected CHECK violation for follow_active with non-NULL summary_route_id")
		}
	})

	t.Run("SQL-R11b_explicit_without_model_or_route_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			UPDATE route_selection
			SET summary_status = 'explicit', summary_route_id = ?, summary_model_id = '', summary_unresolved_raw = ''
			WHERE id = 1
		`, rA.RouteID)
		if err == nil {
			t.Fatalf("expected CHECK violation for explicit with empty summary_model_id")
		}
	})

	t.Run("SQL-R11c_unresolved_with_empty_raw_or_nonnull_route_rejected", func(t *testing.T) {
		_, err := st.db.ExecContext(ctx, `
			UPDATE route_selection
			SET summary_status = 'unresolved', summary_route_id = NULL, summary_model_id = '', summary_unresolved_raw = ''
			WHERE id = 1
		`)
		if err == nil {
			t.Fatalf("expected CHECK violation for unresolved with empty summary_unresolved_raw")
		}
		_, err = st.db.ExecContext(ctx, `
			UPDATE route_selection
			SET summary_status = 'unresolved', summary_route_id = ?, summary_model_id = '', summary_unresolved_raw = 'other/sum'
			WHERE id = 1
		`, rA.RouteID)
		if err == nil {
			t.Fatalf("expected CHECK violation for unresolved with non-NULL summary_route_id")
		}
	})
}

// seedLegacyDB creates a pre-P1 SQLite database containing only app_settings['main']
// (no provider_routes rows), then reopens it via store.Open to trigger migrateLegacyRoutes.
func seedLegacyDB(t *testing.T, settings AppSettings) (*Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "legacy_upgrade.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create app_settings: %v", err)
	}
	payload, err := json.Marshal(settings)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("marshal settings: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO app_settings(key, value) VALUES ('main', ?)`, string(payload)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert main: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dbPath
}

func TestLegacyMigrationMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("factory_default_no_route_created", func(t *testing.T) {
		st, _ := seedLegacyDB(t, DefaultAppSettings())
		state, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		if len(state.Routes) != 0 {
			t.Fatalf("factory default created %d routes, want 0", len(state.Routes))
		}
		if state.ActiveSelection.RouteID != "" {
			t.Fatalf("factory default activeRouteId = %q, want empty", state.ActiveSelection.RouteID)
		}
	})

	t.Run("models_source_upstream_with_unresolved_summary_and_idempotent_reopen", func(t *testing.T) {
		legacy := DefaultAppSettings()
		legacy.RuntimeMode = "pi_rpc"
		legacy.ProviderType = "openai"
		legacy.BaseURL = "https://api.example.com/v1"
		legacy.APIKey = "sk-legacy-secret-123"
		legacy.DefaultModel = "gpt-4o"
		legacy.Models = []string{"gpt-4o", "other/foreign-model"}
		legacy.ModelsSource = "upstream"
		legacy.SummaryModel = "other/sum"

		st, dbPath := seedLegacyDB(t, legacy)
		state, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		if len(state.Routes) != 1 {
			t.Fatalf("routes len = %d, want 1", len(state.Routes))
		}
		r := state.Routes[0]
		if r.RouteID != LegacyRouteID {
			t.Fatalf("routeId = %q, want %q", r.RouteID, LegacyRouteID)
		}
		if r.API != "openai-completions" {
			t.Fatalf("api = %q, want openai-completions", r.API)
		}
		if r.AuthMode != AuthModeRequired || r.CredentialStatus != CredentialStatusConfigured {
			t.Fatalf("authMode=%q status=%q, want required/configured", r.AuthMode, r.CredentialStatus)
		}
		if state.ActiveSelection.RouteID != LegacyRouteID || state.ActiveSelection.ModelID != "gpt-4o" {
			t.Fatalf("selection = %+v", state.ActiveSelection)
		}
		if state.ActiveSelection.SummaryStatus != SummaryStatusUnresolved {
			t.Fatalf("summaryStatus = %q, want unresolved", state.ActiveSelection.SummaryStatus)
		}
		if state.ActiveSelection.SummaryUnresolvedRaw != "other/sum" {
			t.Fatalf("summaryUnresolvedRaw = %q, want other/sum", state.ActiveSelection.SummaryUnresolvedRaw)
		}

		// Double-upgrade idempotency: close and reopen the same DB.
		verBefore := state.ConfigVersion
		if err := st.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		st2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer st2.Close()

		state2, err := st2.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState after reopen: %v", err)
		}
		if len(state2.Routes) != 1 || state2.ConfigVersion != verBefore {
			t.Fatalf("reopen changed routes/version: len=%d ver=%d (was %d)", len(state2.Routes), state2.ConfigVersion, verBefore)
		}
		if state2.ActiveSelection.SummaryStatus != SummaryStatusUnresolved {
			t.Fatalf("reopen lost unresolved summary status: %+v", state2.ActiveSelection)
		}

		// Verify app_settings['main'] was not mutated and new route keys never leak into it.
		var rawMain string
		if err := st2.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='main'`).Scan(&rawMain); err != nil {
			t.Fatalf("read app_settings main: %v", err)
		}
		if !strings.Contains(rawMain, "sk-legacy-secret-123") {
			t.Fatalf("legacy app_settings['main'] was mutated")
		}
		_, _, err = st2.CreateRoute(ctx, CreateRouteInput{
			ConfigVersion: state2.ConfigVersion,
			DisplayName:   "New P1 Route",
			Kind:          "custom",
			API:           "google-generative-ai",
			BaseURL:       "https://generativelanguage.googleapis.com/v1beta",
			AuthMode:      AuthModeRequired,
			DefaultModel:  "gemini-2.5-flash",
			APIKey:        "sk-brand-new-p1-secret",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		var rawMainAfter string
		if err := st2.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='main'`).Scan(&rawMainAfter); err != nil {
			t.Fatalf("read app_settings main after: %v", err)
		}
		if strings.Contains(rawMainAfter, "sk-brand-new-p1-secret") {
			t.Fatalf("new P1 route secret leaked into legacy app_settings['main']")
		}
	})

	t.Run("direct_mode_anonymous_loopback_migrates_to_auth_none", func(t *testing.T) {
		legacy := DefaultAppSettings()
		legacy.RuntimeMode = "direct"
		legacy.ProviderType = "openai"
		legacy.BaseURL = "http://127.0.0.1:11434/v1"
		legacy.APIKey = ""
		legacy.DefaultModel = "qwen2.5:7b"
		legacy.Models = []string{"qwen2.5:7b"}
		legacy.ModelsSource = "upstream"

		st, _ := seedLegacyDB(t, legacy)
		state, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		if len(state.Routes) != 1 {
			t.Fatalf("routes len = %d, want 1", len(state.Routes))
		}
		r := state.Routes[0]
		if r.AuthMode != AuthModeNone || r.CredentialStatus != CredentialStatusNotRequired {
			t.Fatalf("direct loopback authMode=%q status=%q, want none/not_required", r.AuthMode, r.CredentialStatus)
		}
		if state.ActiveSelection.SummaryStatus != SummaryStatusFollowActive {
			t.Fatalf("summaryStatus = %q, want follow_active", state.ActiveSelection.SummaryStatus)
		}
	})

	t.Run("pi_rpc_models_source_empty_splits_provider_prefix_and_skips_foreign", func(t *testing.T) {
		legacy := DefaultAppSettings()
		legacy.RuntimeMode = "pi_rpc"
		legacy.ProviderType = "openai"
		legacy.BaseURL = "https://api.example.com/v1"
		legacy.APIKey = "sk-legacy-split-key"
		legacy.ModelsSource = ""
		legacy.DefaultModel = "org/model"
		legacy.Models = []string{"org/model", "org/model-2", "bare-3", "other/ext-4"}
		legacy.SummaryModel = "other/sum"

		st, _ := seedLegacyDB(t, legacy)
		state, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		if len(state.Routes) != 1 {
			t.Fatalf("routes len = %d, want 1", len(state.Routes))
		}
		r := state.Routes[0]
		if r.DefaultModel != "model" {
			t.Fatalf("default_model = %q, want %q", r.DefaultModel, "model")
		}
		if state.ActiveSelection.RouteID != LegacyRouteID || state.ActiveSelection.ModelID != "model" {
			t.Fatalf("activeSelection = %+v, want routeId=%q modelId=%q", state.ActiveSelection, LegacyRouteID, "model")
		}
		if r.ModelOverrides.LegacyProvider != "org" {
			t.Fatalf("LegacyProvider = %q, want %q", r.ModelOverrides.LegacyProvider, "org")
		}
		if len(r.ModelOverrides.LegacySkipped) != 1 || r.ModelOverrides.LegacySkipped[0] != "other/ext-4" {
			t.Fatalf("LegacySkipped = %v, want [other/ext-4]", r.ModelOverrides.LegacySkipped)
		}
		gotModels := make([]string, 0, len(r.ModelOverrides.Models))
		for _, m := range r.ModelOverrides.Models {
			gotModels = append(gotModels, m.ID)
		}
		wantModels := []string{"model", "model-2", "bare-3"}
		if len(gotModels) != len(wantModels) {
			t.Fatalf("migrated models = %v, want %v", gotModels, wantModels)
		}
		for i, want := range wantModels {
			if gotModels[i] != want {
				t.Fatalf("migrated models[%d] = %q, want %q (all=%v)", i, gotModels[i], want, gotModels)
			}
		}
		if state.ActiveSelection.SummaryStatus != SummaryStatusUnresolved {
			t.Fatalf("summary_status = %q, want %q", state.ActiveSelection.SummaryStatus, SummaryStatusUnresolved)
		}
		if state.ActiveSelection.SummaryUnresolvedRaw != "other/sum" {
			t.Fatalf("summary_unresolved_raw = %q, want %q", state.ActiveSelection.SummaryUnresolvedRaw, "other/sum")
		}
	})

	t.Run("non_loopback_empty_key_migrates_to_required_missing", func(t *testing.T) {
		legacy := DefaultAppSettings()
		legacy.RuntimeMode = "direct"
		legacy.ProviderType = "openai"
		legacy.BaseURL = "https://remote.example.com/v1"
		legacy.APIKey = ""
		legacy.DefaultModel = "gpt-4o-mini"
		legacy.ModelsSource = "upstream"

		st, _ := seedLegacyDB(t, legacy)
		state, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		if len(state.Routes) != 1 {
			t.Fatalf("routes len = %d, want 1", len(state.Routes))
		}
		r := state.Routes[0]
		if r.AuthMode != AuthModeRequired || r.CredentialStatus != CredentialStatusMissing {
			t.Fatalf("non-loopback empty key authMode=%q status=%q, want required/missing", r.AuthMode, r.CredentialStatus)
		}
	})
}

func TestCredentialLifecycleRotationDeleteRevoke(t *testing.T) {
	ctx := context.Background()
	st := openTestRouteStore(t)

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	r1, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Primary",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19001/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "m1",
		APIKey:        "sk-v1-secret",
	})
	if err != nil {
		t.Fatalf("CreateRoute r1: %v", err)
	}
	snapV1 := &OutboundRouteSnapshot{
		RouteID:           r1.RouteID,
		CredentialRef:     r1.CredentialRef,
		CredentialVersion: r1.CredentialVersion,
		ConfigVersion:     cfgVer,
	}

	// 1. Rotation: new credential_ref, monotonic credential_version, old snapshot rejected.
	routeVer := r1.Version
	rot, err := st.SetRouteCredential(ctx, r1.RouteID, routeVer, "sk-v2-secret")
	if err != nil {
		t.Fatalf("SetRouteCredential rotate: %v", err)
	}
	routeVer++
	if rot.CredentialRef == r1.CredentialRef {
		t.Fatalf("rotated credentialRef did not change: %q", rot.CredentialRef)
	}
	if rot.CredentialVersion != r1.CredentialVersion+1 {
		t.Fatalf("rotated credentialVersion = %d, want %d", rot.CredentialVersion, r1.CredentialVersion+1)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, r1.RouteID, snapV1, true, true); err == nil {
		t.Fatalf("VerifyRouteForOutbound(old snapV1) succeeded, want error")
	}
	cfgVer = rot.ConfigVersion

	// 2. Revoke: auth_mode stays required, status becomes revoked, outbound fails closed.
	rev, err := st.RevokeRouteCredential(ctx, r1.RouteID, routeVer)
	if err != nil {
		t.Fatalf("RevokeRouteCredential: %v", err)
	}
	routeVer++
	if rev.AuthMode != AuthModeRequired || rev.CredentialStatus != CredentialStatusRevoked {
		t.Fatalf("after revoke authMode=%q status=%q, want required/revoked", rev.AuthMode, rev.CredentialStatus)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, r1.RouteID, nil, true, true); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("VerifyRouteForOutbound(revoked) = %v, want ErrCredentialRevoked", err)
	}
	cfgVer = rev.ConfigVersion

	// 3. Re-authorize: version monotonically increases (v3 > v2), old snapshots remain rejected.
	reauth, err := st.SetRouteCredential(ctx, r1.RouteID, routeVer, "sk-v3-secret")
	if err != nil {
		t.Fatalf("SetRouteCredential reauth: %v", err)
	}
	routeVer++
	if reauth.CredentialVersion <= rot.CredentialVersion {
		t.Fatalf("reauth credentialVersion = %d, want > %d", reauth.CredentialVersion, rot.CredentialVersion)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, r1.RouteID, snapV1, true, true); err == nil {
		t.Fatalf("VerifyRouteForOutbound(old snapV1 after reauth) succeeded, want error")
	}
	cfgVer = reauth.ConfigVersion

	// 4. Delete + recreate at same URL: new routeId, credential_status='missing'.
	// Create a second route so r1 can be deleted (or delete r1 if not active).
	r2, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Backup",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19002/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "m2",
		APIKey:        "sk-backup",
	})
	if err != nil {
		t.Fatalf("CreateRoute r2: %v", err)
	}
	selRes, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       r2.RouteID,
		ModelID:       "m2",
	})
	if err != nil {
		t.Fatalf("SelectRoute r2: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	delRes, err := st.DeleteRoute(ctx, r1.RouteID, routeVer)
	if err != nil {
		t.Fatalf("DeleteRoute r1: %v", err)
	}
	cfgVer = delRes.ConfigVersion

	r1Recreated, _, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Primary Recreated",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19001/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "m1",
	})
	if err != nil {
		t.Fatalf("recreate r1: %v", err)
	}
	if r1Recreated.RouteID == r1.RouteID {
		t.Fatalf("recreated route reused old routeId %q", r1.RouteID)
	}
	if r1Recreated.CredentialStatus != CredentialStatusMissing {
		t.Fatalf("recreated route credentialStatus = %q, want missing", r1Recreated.CredentialStatus)
	}
}

// TestLegacyRouteRevokeAndRotateSurvivePreferenceSaveAndRestart verifies Review Item #1:
// After migrating a legacy single route and revoking or rotating its credential,
// saving non-credential preferences (e.g. CacheTTLSeconds=7200 with empty APIKey)
// or restarting/re-migrating must NEVER resurrect the revoked key, revert a rotated key,
// or reset credential_version. Only explicit re-authorization recovers new turns.
func TestLegacyRouteRevokeAndRotateSurvivePreferenceSaveAndRestart(t *testing.T) {
	ctx := context.Background()
	legacy := DefaultAppSettings()
	legacy.RuntimeMode = "direct"
	legacy.ProviderType = "openai"
	legacy.BaseURL = "http://127.0.0.1:19111/v1"
	legacy.APIKey = "sk-legacy-orig-key"
	legacy.DefaultModel = "legacy-m1"
	legacy.Models = []string{"legacy-m1"}
	legacy.CacheTTLSeconds = 3600

	st, dbPath := seedLegacyDB(t, legacy)

	// 1. Revoke rt_legacy_v1.
	rs0, err := st.GetRoutesState(ctx)
	if err != nil || len(rs0.Routes) != 1 {
		t.Fatalf("initial routes = (%+v, %v)", rs0, err)
	}
	rev, err := st.RevokeRouteCredential(ctx, LegacyRouteID, rs0.Routes[0].Version)
	if err != nil {
		t.Fatalf("RevokeRouteCredential: %v", err)
	}
	if rev.CredentialStatus != CredentialStatusRevoked || rev.CredentialVersion != 2 {
		t.Fatalf("revoked = %+v, want status=revoked ver=2", rev)
	}

	// 2. GET settings (masked, APIKey==""), change only CacheTTLSeconds=7200, SaveSettings.
	masked, err := st.GetSettings(ctx, false)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	masked.CacheTTLSeconds = 7200
	if _, err := st.SaveSettings(ctx, masked); err != nil {
		t.Fatalf("SaveSettings(pref): %v", err)
	}

	// Route MUST remain revoked with credential_version == 2 (NOT resurrected!).
	rvAfterPref, err := st.GetRouteView(ctx, LegacyRouteID)
	if err != nil {
		t.Fatalf("GetRouteView after pref save: %v", err)
	}
	if rvAfterPref.CredentialStatus != CredentialStatusRevoked || rvAfterPref.CredentialVersion != 2 {
		t.Fatalf("preference save resurrected/mutated revoked route: %+v", rvAfterPref)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, LegacyRouteID, nil, true, true); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("VerifyRouteForOutbound after pref save = %v, want ErrCredentialRevoked", err)
	}

	// 3. Restart / re-open DB -> migration must be no-op and route stays revoked.
	_ = st.Close()
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open DB: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	rvAfterRestart, err := st2.GetRouteView(ctx, LegacyRouteID)
	if err != nil {
		t.Fatalf("GetRouteView after restart: %v", err)
	}
	if rvAfterRestart.CredentialStatus != CredentialStatusRevoked || rvAfterRestart.CredentialVersion != 2 {
		t.Fatalf("restart resurrected revoked route: %+v", rvAfterRestart)
	}

	// 4. Explicit re-authorization -> configured with monotonic credential_version == 3.
	reauth, err := st2.SetRouteCredential(ctx, LegacyRouteID, rvAfterRestart.Version, "sk-legacy-rotated-v3")
	if err != nil {
		t.Fatalf("SetRouteCredential reauth: %v", err)
	}
	if reauth.CredentialStatus != CredentialStatusConfigured || reauth.CredentialVersion != 3 {
		t.Fatalf("reauth = %+v, want configured ver=3", reauth)
	}

	// 5. Save non-credential preference again -> must NOT revert rotated key to sk-legacy-orig-key or reset version!
	masked2, _ := st2.GetSettings(ctx, false)
	masked2.CacheTTLSeconds = 9000
	if _, err := st2.SaveSettings(ctx, masked2); err != nil {
		t.Fatalf("SaveSettings(pref after rotate): %v", err)
	}
	verified, err := st2.VerifyRouteForOutbound(ctx, LegacyRouteID, nil, true, true)
	if err != nil {
		t.Fatalf("VerifyRouteForOutbound after rotate+pref: %v", err)
	}
	if verified.Secret != "sk-legacy-rotated-v3" || verified.CredentialVersion != 3 {
		t.Fatalf("preference save reverted rotated key: secret=%q ver=%d, want sk-legacy-rotated-v3 / 3", verified.Secret, verified.CredentialVersion)
	}
}

func TestNonCredentialOperationsPreserveRevokedAndRotatedLegacyRoute(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-noncred.db")

	// Seed pre-P1 legacy DB with key A.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create app_settings: %v", err)
	}
	legacyJSON := `{"runtimeMode":"direct","providerType":"openai","baseUrl":"http://127.0.0.1:19890/v1","apiKey":"sk-legacy-key-A","defaultModel":"legacy-m1","models":["legacy-m1"]}`
	if _, err := rawDB.Exec(`INSERT INTO app_settings (key, value) VALUES ('main', ?)`, legacyJSON); err != nil {
		t.Fatalf("insert app_settings: %v", err)
	}
	_ = rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rv, err := st.GetRouteView(ctx, LegacyRouteID)
	if err != nil || rv.CredentialVersion != 1 {
		t.Fatalf("initial migrated route = (%+v, %v), want ver=1", rv, err)
	}

	// 1. Revoke -> ver=2.
	rev, err := st.RevokeRouteCredential(ctx, LegacyRouteID, rv.Version)
	if err != nil || rev.CredentialStatus != CredentialStatusRevoked || rev.CredentialVersion != 2 {
		t.Fatalf("revoke = (%+v, %v), want revoked ver=2", rev, err)
	}

	// Non-credential operations: UpdateSettingsPreferences, SavePersona(isDefault), and echoed GetSettings(true)+SaveSettings.
	if _, err := st.UpdateSettingsPreferences(ctx, func(cfg *AppSettings) {
		cfg.ActivePresetName = "test-preset"
		cfg.StylePrompt = "custom style"
	}); err != nil {
		t.Fatalf("UpdateSettingsPreferences: %v", err)
	}
	if _, err := st.UpsertPersona(ctx, Persona{
		ID:          "persona-default-test",
		Name:        "Traveler",
		Description: "Default persona description",
		IsDefault:   true,
	}); err != nil {
		t.Fatalf("UpsertPersona(default): %v", err)
	}
	if echoed, err := st.GetSettings(ctx, true); err != nil {
		t.Fatalf("GetSettings(true): %v", err)
	} else {
		echoed.Temperature = 0.77
		if _, err := st.SaveSettings(ctx, echoed); err != nil {
			t.Fatalf("SaveSettings(echoed): %v", err)
		}
	}

	afterRevOps, err := st.GetRouteView(ctx, LegacyRouteID)
	if err != nil {
		t.Fatalf("GetRouteView after non-cred ops: %v", err)
	}
	if afterRevOps.CredentialStatus != CredentialStatusRevoked || afterRevOps.CredentialVersion != 2 {
		t.Fatalf("non-cred ops mutated revoked route: %+v", afterRevOps)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, LegacyRouteID, nil, true, true); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("VerifyRouteForOutbound after non-cred ops = %v, want ErrCredentialRevoked", err)
	}

	// Restart -> still revoked, ver=2.
	_ = st.Close()
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	afterRestart, err := st2.GetRouteView(ctx, LegacyRouteID)
	if err != nil || afterRestart.CredentialStatus != CredentialStatusRevoked || afterRestart.CredentialVersion != 2 {
		t.Fatalf("after restart = (%+v, %v), want revoked ver=2", afterRestart, err)
	}

	// 2. Rotate to key B -> ver=3.
	rot, err := st2.SetRouteCredential(ctx, LegacyRouteID, afterRestart.Version, "sk-legacy-key-B")
	if err != nil || rot.CredentialStatus != CredentialStatusConfigured || rot.CredentialVersion != 3 {
		t.Fatalf("rotate = (%+v, %v), want configured ver=3", rot, err)
	}

	// Repeat all non-credential operations after rotate.
	if _, err := st2.UpdateSettingsPreferences(ctx, func(cfg *AppSettings) {
		cfg.StylePrompt = "edited style"
	}); err != nil {
		t.Fatalf("UpdateSettingsPreferences after rotate: %v", err)
	}
	if _, err := st2.UpsertPersona(ctx, Persona{
		ID:          "persona-default-test",
		Name:        "Traveler2",
		Description: "Updated persona description",
		IsDefault:   true,
	}); err != nil {
		t.Fatalf("UpsertPersona(default) after rotate: %v", err)
	}
	if echoed, err := st2.GetSettings(ctx, true); err != nil {
		t.Fatalf("GetSettings(true) after rotate: %v", err)
	} else {
		if echoed.APIKey == "sk-legacy-key-B" {
			t.Fatalf("rotated key B must NEVER be written back into legacy app_settings!")
		}
		echoed.Temperature = 0.66
		if _, err := st2.SaveSettings(ctx, echoed); err != nil {
			t.Fatalf("SaveSettings(echoed) after rotate: %v", err)
		}
	}

	verified, err := st2.VerifyRouteForOutbound(ctx, LegacyRouteID, nil, true, true)
	if err != nil {
		t.Fatalf("VerifyRouteForOutbound after rotate+ops: %v", err)
	}
	if verified.Secret != "sk-legacy-key-B" || verified.CredentialVersion != 3 {
		t.Fatalf("non-cred ops reverted rotated key: secret=%q ver=%d, want sk-legacy-key-B / 3", verified.Secret, verified.CredentialVersion)
	}
}

func TestVerifyRouteForOutboundSnapshotRequiresNonEmptyActiveSelection(t *testing.T) {
	ctx := context.Background()
	st := openTestRouteStore(t)

	rs0, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rA, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: rs0.ConfigVersion,
		DisplayName:   "Route A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19501/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-snap-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}
	rB, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Route B",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19502/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-snap-b",
	})
	if err != nil {
		t.Fatalf("CreateRoute B: %v", err)
	}
	// Select B as primary while verifying a cross-route snapshot for A.
	selB, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rB.RouteID,
		ModelID:       "shared-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute B: %v", err)
	}
	snapA := &OutboundRouteSnapshot{
		RouteID:           rA.RouteID,
		CredentialRef:     rA.CredentialRef,
		CredentialVersion: rA.CredentialVersion,
		ConfigVersion:     selB.ConfigVersion,
	}

	// 1. With B active, cross-route snapshot for A is valid and reports ActiveRouteID=B.
	vA, err := st.VerifyRouteForOutbound(ctx, rA.RouteID, snapA, true, true)
	if err != nil {
		t.Fatalf("VerifyRouteForOutbound(A with active B): %v", err)
	}
	if vA.RouteID != rA.RouteID || vA.ActiveRouteID != rB.RouteID || vA.ActiveModelID != "shared-model" {
		t.Fatalf("unexpected verified route: %+v", vA)
	}

	// 2. Delete active B -> active selection becomes empty -> snapshot A MUST fail with ErrNoActiveRoute.
	delB, err := st.DeleteRoute(ctx, rB.RouteID, rB.Version)
	if err != nil {
		t.Fatalf("DeleteRoute B: %v", err)
	}
	if delB.ActiveSelection.RouteID != "" {
		t.Fatalf("expected empty active selection after deleting B, got %+v", delB.ActiveSelection)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, rA.RouteID, snapA, true, true); !errors.Is(err, ErrNoActiveRoute) {
		t.Fatalf("VerifyRouteForOutbound(snapA after deleting active B) = %v, want ErrNoActiveRoute", err)
	}
	// Standalone stored probe (snapshot == nil) on A still succeeds under empty selection.
	if vProbe, err := st.VerifyRouteForOutbound(ctx, rA.RouteID, nil, true, false); err != nil || vProbe.ActiveRouteID != "" {
		t.Fatalf("VerifyRouteForOutbound(probe A, nil snapshot) = (%+v, %v), want ok with empty ActiveRouteID", vProbe, err)
	}

	// 3. Re-select A and create unrelated C; deleting unrelated C MUST NOT invalidate snapshot A.
	selA, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: delB.ConfigVersion,
		RouteID:       rA.RouteID,
		ModelID:       "shared-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute A: %v", err)
	}
	rC, _, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: selA.ConfigVersion,
		DisplayName:   "Route C",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:19503/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "shared-model",
		APIKey:        "sk-snap-c",
	})
	if err != nil {
		t.Fatalf("CreateRoute C: %v", err)
	}
	if _, err := st.DeleteRoute(ctx, rC.RouteID, rC.Version); err != nil {
		t.Fatalf("DeleteRoute C: %v", err)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, rA.RouteID, snapA, true, true); err != nil {
		t.Fatalf("VerifyRouteForOutbound(snapA after deleting unrelated C) = %v, want nil", err)
	}

	// 4. Deleting target A itself MUST return ErrRouteNotFound.
	if _, err := st.DeleteRoute(ctx, rA.RouteID, rA.Version); err != nil {
		t.Fatalf("DeleteRoute A: %v", err)
	}
	if _, err := st.VerifyRouteForOutbound(ctx, rA.RouteID, snapA, true, true); !errors.Is(err, ErrRouteNotFound) {
		t.Fatalf("VerifyRouteForOutbound(snapA after deleting A) = %v, want ErrRouteNotFound", err)
	}
}

