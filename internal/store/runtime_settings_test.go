package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestLegacyRuntimeSettingsPreserveSourceUntilExplicitMigration(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	legacy := `{"runtimeMode":"pi_rpc","providerType":"openai","baseUrl":"http://127.0.0.1:8790/v1","defaultModel":"one/deepseek-flash","hasApiKey":false}`
	if _, err := st.db.ExecContext(ctx, `INSERT INTO app_settings (key, value) VALUES ('main', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, legacy); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.GetSettings(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeMode != "pi_rpc" || cfg.RuntimePolicyVersion != 0 || cfg.RuntimeSource != "" {
		t.Fatalf("legacy settings were silently migrated: %+v", cfg)
	}
	// Saving unrelated fields without the policy marker must keep legacy behavior.
	cfg.Temperature = 0.6
	saved, err := st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.RuntimePolicyVersion != 0 || saved.RuntimeSource != "" {
		t.Fatalf("legacy policy lost after save: %+v", saved)
	}
	// Explicit migration to the packaged-first policy.
	cfg.RuntimePolicyVersion = 1
	cfg.RuntimeSource = "bundled"
	migrated, err := st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.RuntimePolicyVersion != 1 || migrated.RuntimeSource != "bundled" {
		t.Fatalf("explicit migration failed: %+v", migrated)
	}
}
