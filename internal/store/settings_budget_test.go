package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func openBudgetStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, ctx
}

func scopedBudgetSettings() AppSettings {
	cfg := DefaultAppSettings()
	cfg.BaseURL = "http://127.0.0.1:8791/v1"
	cfg.DefaultModel = "model-a"
	cfg.RuntimeMode = "direct"
	cfg.RuntimeSource = "bundled"
	cfg.RuntimePolicyVersion = 1
	return cfg
}

// seedBudgetScope stores the scope first, then the explicit budget authorization
// within that same scope; a single save that switches scope must clear it.
func seedBudgetScope(t *testing.T, st *Store, ctx context.Context, window int, retry bool) AppSettings {
	t.Helper()
	cfg := scopedBudgetSettings()
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.ContextWindow = window
	cfg.ContextRetry = retry
	saved, err := st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ContextWindow != window || saved.ContextRetry != retry {
		t.Fatalf("seed budget not persisted: %+v", saved)
	}
	return cfg
}

func TestSettingsBudgetPersistsAndPreservesExistingSettings(t *testing.T) {
	st, ctx := openBudgetStore(t)

	fresh, err := st.GetSettings(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ContextWindow != 0 || fresh.ContextRetry != false || fresh.IdleRollupEnabled != false {
		t.Fatalf("defaults must be unknown window, no retry, and idle rollup off: %+v", fresh)
	}
	rawFresh, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawFresh), `"contextWindow":0`) || !strings.Contains(string(rawFresh), `"contextRetry":false`) || !strings.Contains(string(rawFresh), `"idleRollupEnabled":false`) {
		t.Fatalf("settings JSON must expose context and idleRollupEnabled fields explicitly: %s", rawFresh)
	}

	cfg := scopedBudgetSettings()
	cfg.UserName = "Tester"
	cfg.Temperature = 0.7
	cfg.HotWindowTurns = 42
	cfg.CacheTTLSeconds = 1800
	cfg.Models = []string{"model-a", "model-b"}
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.ContextWindow = 65536
	cfg.ContextRetry = true
	saved, err := st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ContextWindow != 65536 || !saved.ContextRetry {
		t.Fatalf("budget settings not saved: %+v", saved)
	}
	if saved.UserName != "Tester" || saved.Temperature != 0.7 || saved.HotWindowTurns != 42 || saved.CacheTTLSeconds != 1800 || len(saved.Models) != 2 {
		t.Fatalf("existing settings changed: %+v", saved)
	}

	reloaded, err := st.GetSettings(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ContextWindow != 65536 || !reloaded.ContextRetry || reloaded.UserName != "Tester" || reloaded.DefaultModel != "model-a" {
		t.Fatalf("budget settings did not persist: %+v", reloaded)
	}
	rawSaved, err := json.Marshal(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawSaved), `"contextWindow":65536`) || !strings.Contains(string(rawSaved), `"contextRetry":true`) {
		t.Fatalf("saved JSON missing budget fields: %s", rawSaved)
	}
}

func TestSettingsBudgetWindowBoundaries(t *testing.T) {
	st, ctx := openBudgetStore(t)
	cfg := seedBudgetScope(t, st, ctx, 4096, true)

	cases := []struct {
		in   int
		want int
	}{
		{-1024, 0},
		{-1, 0},
		{1, 0},
		{1023, 0},
		{1024, 1024},
		{4096, 4096},
		{10000000, 10000000},
		{10000001, 0},
		{100000000, 0},
		{0, 0},
	}
	for _, tc := range cases {
		cfg.ContextWindow = tc.in
		saved, err := st.SaveSettings(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if saved.ContextWindow != tc.want {
			t.Fatalf("contextWindow %d: got %d want %d", tc.in, saved.ContextWindow, tc.want)
		}
		reloaded, err := st.GetSettings(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.ContextWindow != tc.want {
			t.Fatalf("reloaded contextWindow %d: got %d want %d", tc.in, reloaded.ContextWindow, tc.want)
		}
	}
}

func TestSettingsBudgetReadNormalizesInvalidStoredWindow(t *testing.T) {
	st, ctx := openBudgetStore(t)

	legacy := `{"runtimeMode":"direct","providerType":"openai","baseUrl":"http://127.0.0.1:8791/v1","defaultModel":"model-a","runtimePolicyVersion":1,"runtimeSource":"bundled"}`
	if _, err := st.db.ExecContext(ctx, `INSERT INTO app_settings (key, value) VALUES ('main', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, legacy); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.GetSettings(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContextWindow != 0 || cfg.ContextRetry {
		t.Fatalf("legacy settings without budget keys must read as unknown/no retry: %+v", cfg)
	}

	for _, rawWindow := range []int{-5, 1023, 10000001} {
		raw := `{"baseUrl":"http://127.0.0.1:8791/v1","providerType":"openai","defaultModel":"model-a","runtimePolicyVersion":1,"runtimeSource":"bundled","contextWindow":` + strconv.Itoa(rawWindow) + `,"contextRetry":true}`
		if _, err := st.db.ExecContext(ctx, `INSERT INTO app_settings (key, value) VALUES ('main', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, raw); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSettings(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.ContextWindow != 0 || !got.ContextRetry {
			t.Fatalf("invalid stored window %d: got window=%d retry=%v", rawWindow, got.ContextWindow, got.ContextRetry)
		}
	}
}

func TestSettingsBudgetClearsOnScopeSwitch(t *testing.T) {
	type mutation struct {
		name  string
		apply func(*AppSettings)
	}
	mutations := []mutation{
		{"model", func(c *AppSettings) { c.DefaultModel = "model-b" }},
		{"endpoint", func(c *AppSettings) { c.BaseURL = "http://127.0.0.1:8792/v1" }},
		{"protocol", func(c *AppSettings) { c.ProviderType = "gemini" }},
		{"modelsSource", func(c *AppSettings) { c.ModelsSource = "upstream" }},
		{"runtimeSource", func(c *AppSettings) { c.RuntimeSource = "external" }},
		{"runtimeMode", func(c *AppSettings) { c.RuntimeMode = "pi_rpc" }},
	}

	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			st, ctx := openBudgetStore(t)
			cfg := seedBudgetScope(t, st, ctx, 40000, true)

			next := cfg
			m.apply(&next)
			// Same save still carries the old authorization values; they must be dropped.
			switched, err := st.SaveSettings(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			if switched.ContextWindow != 0 || switched.ContextRetry {
				t.Fatalf("switch %s kept old budget authorization: %+v", m.name, switched)
			}
			if reloaded, err := st.GetSettings(ctx, false); err != nil || reloaded.ContextWindow != 0 || reloaded.ContextRetry {
				t.Fatalf("switch %s persisted old authorization: %+v err=%v", m.name, reloaded, err)
			}

			// A second explicit save within the new scope is required and accepted.
			next.ContextWindow = 40000
			next.ContextRetry = true
			reauthorized, err := st.SaveSettings(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			if reauthorized.ContextWindow != 40000 || !reauthorized.ContextRetry {
				t.Fatalf("second same-scope save rejected: %+v", reauthorized)
			}

			// Unrelated edits in the same scope keep the authorization.
			next.UserName = "Renamed"
			next.Temperature = 0.5
			next.Models = []string{"model-b", "model-c"}
			next.SummaryModel = "model-b"
			kept, err := st.SaveSettings(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			if kept.ContextWindow != 40000 || !kept.ContextRetry {
				t.Fatalf("unrelated edit cleared authorization: %+v", kept)
			}
		})
	}
}

func TestSettingsBudgetFirstSaveWithScopeSwitchNeedsSecondSave(t *testing.T) {
	st, ctx := openBudgetStore(t)

	initial := DefaultAppSettings()
	initial.BaseURL = "http://127.0.0.1:8793/v1"
	initial.DefaultModel = "model-first"
	initial.ContextWindow = 8192
	initial.ContextRetry = true
	saved, err := st.SaveSettings(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ContextWindow != 0 || saved.ContextRetry {
		t.Fatalf("initial scope switch must not adopt budget values from same request: %+v", saved)
	}

	initial.ContextWindow = 8192
	initial.ContextRetry = true
	second, err := st.SaveSettings(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	if second.ContextWindow != 8192 || !second.ContextRetry {
		t.Fatalf("second same-scope save should persist budget values: %+v", second)
	}
}
