package agent

import (
	"context"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"os"
	"testing"
)

func TestCatchupNoExternalPi(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.CreateSession(ctx, "synthetic", "card", "test", "", "{}")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(pirpc.EnvPiRuntimeDir, "")
	t.Setenv(pirpc.EnvPiBin, exe)
	e := &Engine{store: db, piClient: &pirpc.Client{}}
	cfg, _ := db.GetSettings(ctx, false)
	cfg.DefaultModel = "synthetic"
	cfg.MagicContextEnabled = true
	cfg.SummaryModel = ""
	for _, mode := range []string{"pi_rpc", "direct"} {
		cfg.RuntimeMode = mode
		for range 2 {
			cfg.ContextWindow = 8192
			if _, err = db.SaveSettings(ctx, cfg); err != nil {
				t.Fatal(err)
			}
		}
		_, _, scope := e.CatchupScope(ctx, "synthetic")
		if (scope != "") != (mode == "direct") {
			t.Fatalf("unexpected eligibility %s", mode)
		}
	}
}
