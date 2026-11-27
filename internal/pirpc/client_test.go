package pirpc

import (
	"context"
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
