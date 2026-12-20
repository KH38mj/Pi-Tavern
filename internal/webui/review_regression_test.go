package webui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestReviewFirstUseProvisionPiModelsPreservesExisting(t *testing.T) {
	dataDir := t.TempDir()
	cfg := store.DefaultAppSettings()
	cfg.ProviderType = "openai"
	cfg.BaseURL = "http://127.0.0.1:9999/v1"
	cfg.APIKey = "fixture-key"
	cfg.DefaultModel = "qa/sample"
	cfg.Models = []string{"qa/sample"}
	if err := provisionPiModelsFromSettings(dataDir, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "pi", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	qa, ok := doc.Providers["qa"]
	if !ok || qa.BaseURL != cfg.BaseURL || qa.API != "openai-completions" || qa.APIKey != "fixture-key" || len(qa.Models) != 1 || qa.Models[0].ID != "sample" {
		t.Fatalf("unexpected provisioned models.json: %+v", doc)
	}
	// Existing hand-authored config must never be overwritten.
	if err := os.WriteFile(filepath.Join(dataDir, "pi", "models.json"), []byte(`{"providers":{"custom":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.DefaultModel = "other/new"
	if err := provisionPiModelsFromSettings(dataDir, cfg); err != nil {
		t.Fatal(err)
	}
	raw2, _ := os.ReadFile(filepath.Join(dataDir, "pi", "models.json"))
	if string(raw2) != `{"providers":{"custom":{}}}` {
		t.Fatalf("existing models.json was overwritten: %s", raw2)
	}
}
