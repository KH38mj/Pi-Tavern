package agent

import (
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestUsePiRPCExplicitBundledRuntimeDoesNotSilentlyFallback(t *testing.T) {
	// Missing manifest under an explicitly selected bundled runtime must remain
	// a Pi selection so the diagnostic is surfaced instead of silently replaying
	// the turn through direct mode or personal Pi.
	t.Setenv(pirpc.EnvPiRuntimeDir, t.TempDir())
	e := &Engine{piClient: new(pirpc.Client)}
	if !e.UsePiRPC(store.AppSettings{RuntimeMode: ""}) {
		t.Fatalf("expected auto mode with explicit bundled runtime to stay on Pi RPC")
	}
	if !e.UsePiRPC(store.AppSettings{RuntimeMode: "pi_rpc"}) {
		t.Fatalf("expected explicit pi_rpc to stay on Pi RPC")
	}
	if e.UsePiRPC(store.AppSettings{RuntimeMode: "direct"}) {
		t.Fatalf("explicit direct must still win")
	}
}
