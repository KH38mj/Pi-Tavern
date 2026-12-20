package pirpc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLivePiRPCListModelsAndBridge(t *testing.T) {
	_, _, display, err := DiscoverPiCommand()
	if err != nil {
		t.Skipf("skipping live pi rpc test (pi CLI not found): %v", err)
	}
	t.Logf("Discovered local Pi launcher: %s", display)

	dir := t.TempDir()
	if src, sErr := ResolvePiSource(); sErr == nil && src.Isolated {
		// Bundled runs are isolated from personal Pi configuration by design;
		// provide a synthetic provider so this live-process check never depends
		// on the developer's personal model registry.
		piDir := filepath.Join(dir, "pi")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fixture := `{"providers":{"qa":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai-completions","apiKey":"fixture","models":[{"id":"qa-model","name":"QA Model"}]}}}`
		if err := os.WriteFile(filepath.Join(piDir, "models.json"), []byte(fixture), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cli, err := NewClient(dir)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	models, active, err := cli.ListModels(ctx)
	if err != nil {
		t.Fatalf("ListModels failed: %v", err)
	}
	if len(models) == 0 {
		t.Fatalf("expected non-empty models from local Pi installation")
	}
	providers := make(map[string]int)
	for _, m := range models {
		providers[m.Provider]++
		if !strings.Contains(m.ID, "/") {
			t.Fatalf("expected provider/modelId format, got %q", m.ID)
		}
	}
	t.Logf("Synced %d models across %d providers (active=%q): %v", len(models), len(providers), active, providers)

	st := cli.GetStatus(ctx)
	if !st.Available || !st.Running {
		t.Fatalf("expected Pi RPC daemon running, got %+v", st)
	}
}
