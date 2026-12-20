package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func runFakePiTurn(t *testing.T, e *Engine, ctx context.Context, cfg store.AppSettings) (bool, error, string, []StreamEvent) {
	t.Helper()
	var (
		currVarsJSON = "{}"
		varsDirty    bool
		traces       []TraceRecord
		finalBuilder strings.Builder
		events       []StreamEvent
	)
	sess := &store.Session{ID: "synthetic-session", CardID: "synthetic-card"}
	pc := &card.ParsedCard{}
	handled, err := e.runTurnViaPiRPC(
		ctx, cfg, "test/model", sess, false, pc, nil, 0,
		"system", "", nil, &currVarsJSON, &varsDirty, &traces,
		&finalBuilder, "hello", "", nil,
		func(ev StreamEvent) { events = append(events, ev) },
	)
	return handled, err, finalBuilder.String(), events
}

func TestRunTurnViaRuntimeContractHandledCommandHasNoFakeReply(t *testing.T) {
	fake := pirpc.NewFakeRuntime().QueueTurn(pirpc.TurnResult{Handled: true, ActiveModel: "test/model"}, nil)
	e := &Engine{}
	e.SetRuntime(fake)

	handled, err, text, events := runFakePiTurn(t, e, context.Background(), store.AppSettings{})
	if err != nil {
		t.Fatalf("handled command returned error: %v", err)
	}
	if !handled {
		t.Fatal("handled disposition was not propagated through the runtime adapter")
	}
	if text != "" {
		t.Fatalf("handled command synthesized a reply: %q", text)
	}
	if len(events) != 0 {
		t.Fatalf("handled command emitted fake stream events: %+v", events)
	}
	if len(fake.Requests) != 1 || fake.Requests[0].UserMessage == "" {
		t.Fatalf("runtime did not receive the turn request: %+v", fake.Requests)
	}
}

func TestRunTurnViaRuntimeContractDropsLateDeltaAfterCancel(t *testing.T) {
	fake := pirpc.NewFakeRuntime()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		cancel()
		if req.Callbacks.OnTextDelta != nil {
			req.Callbacks.OnTextDelta("late-delta")
		}
		return pirpc.TurnResult{FinalText: "late-final"}, nil
	}
	e := &Engine{}
	e.SetRuntime(fake)

	handled, err, text, events := runFakePiTurn(t, e, ctx, store.AppSettings{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
	if handled {
		t.Fatal("cancelled turn reported handled")
	}
	if text != "" {
		t.Fatalf("late text leaked after cancel: %q", text)
	}
	for _, ev := range events {
		if ev.Type == "delta" && strings.Contains(ev.Delta, "late") {
			t.Fatalf("late delta emitted after cancel: %+v", ev)
		}
	}
}
