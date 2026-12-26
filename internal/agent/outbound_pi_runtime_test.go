package agent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// The Pi RPC runtime dials the configured provider from its child process, so the
// same outbound URL policy must gate the handoff before Pi is invoked.
func TestPiRuntimeRejectsBlockedOutboundBaseURLBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "pi-outbound.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "pi_rpc"
	cfg.ProviderType = "openai"
	cfg.BaseURL = "http://169.254.169.254/latest"
	cfg.DefaultModel = "tavern/mock-model"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(st)
	fake := pirpc.NewFakeRuntime()
	fake.RunTurnFn = func(context.Context, pirpc.TurnRequest) (pirpc.TurnResult, error) {
		return pirpc.TurnResult{FinalText: "pi-ok", ActiveModel: "mock-model"}, nil
	}
	eng.SetRuntime(fake)

	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: "hi"}); !errors.Is(err, ErrOutboundBlocked) {
		t.Fatalf("GenerateRaw(pi_rpc) link-local baseURL err=%v, want ErrOutboundBlocked", err)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("blocked Pi runtime request must not reach piClient, got %d calls", len(fake.Requests))
	}

	// Loopback opt-in for local servers never widens link-local/private targets.
	eng.SetAllowLoopbackUpstream(true)
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: "hi"}); !errors.Is(err, ErrOutboundBlocked) {
		t.Fatalf("loopback opt-in must still block link-local on pi_rpc, got %v", err)
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("blocked Pi runtime request must not reach piClient, got %d calls", len(fake.Requests))
	}

	// Explicit loopback endpoint is permitted once opted in (desktop / loopback dev default).
	cfg.BaseURL = "http://127.0.0.1:11434/v1"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	out, err := eng.GenerateRaw(ctx, GenerateRawRequest{Prompt: "hi"})
	if err != nil || out != "pi-ok" {
		t.Fatalf("loopback opt-in pi_rpc GenerateRaw = %q err=%v, want pi-ok", out, err)
	}
	if len(fake.Requests) != 1 {
		t.Fatalf("expected exactly one piClient call after opt-in, got %d", len(fake.Requests))
	}

	// Default (non-opted-in) engine still blocks the explicitly configured loopback endpoint.
	strict := NewEngine(st)
	strict.SetRuntime(pirpc.NewFakeRuntime())
	if _, err := strict.GenerateRaw(ctx, GenerateRawRequest{Prompt: "hi"}); !errors.Is(err, ErrOutboundBlocked) {
		t.Fatalf("strict pi_rpc default must block loopback baseURL, got %v", err)
	}
}
