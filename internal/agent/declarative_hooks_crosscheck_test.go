package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// Only an optional hook is present (no worldbook/recall/flashback/required hook).
// A local budget overflow must shrink the optional tail away, leave no empty
// tail message behind, and not consume the rule's once history.
func TestDeclarativeHooksSoleOptionalBudgetDropNoEmptyTail(t *testing.T) {
	ctx := context.Background()
	bigOpt := "SOLE_OPTIONAL_ONCE " + strings.Repeat("SOLE_OPTIONAL_FILLER_", 300)
	presetRaw := map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "短前缀", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{
				{
					"id":        "sole_opt_once",
					"lifecycle": "before_send",
					"when":      map[string]any{"once": true},
					"inject":    map[string]any{"slot": "tail_optional", "content": bigOpt},
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)

	var tails []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		msgs, _ := body["messages"].([]any)
		tails = append(tails, collectSystemTails(msgs))
		if len(raw) > 8000 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"too long"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	settings := store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	}
	// The budget authorization belongs to an existing provider scope, so the
	// scope is saved first and the explicit window/retry opts in within it.
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	settings.ContextWindow = 4200
	settings.ContextRetry = true
	saved, err := st.SaveSettings(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ContextWindow != 4200 || !saved.ContextRetry {
		t.Fatalf("budget authorization not persisted: %+v", saved)
	}
	sess, err := st.CreateSession(ctx, "s_sole_opt_direct", cardID, "SoleOpt", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn 1", ""); err != nil {
		t.Fatal(err)
	}
	sawReduce := false
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "context_reduce" {
			sawReduce = true
		}
	}); err != nil {
		t.Fatalf("direct turn 1: %v", err)
	}
	assertNoSoleOptionalTail(t, "direct turn 1", tails[len(tails)-1])
	assertOnceNotConsumed(t, st, sess.ID, "preset:sole_opt_once")

	// The once rule must still be available once the window fits it.
	cfg2 := settings
	cfg2.ContextWindow = 30000
	if saved2, err := st.SaveSettings(ctx, cfg2); err != nil {
		t.Fatal(err)
	} else if saved2.ContextWindow != 30000 {
		t.Fatalf("turn 2 budget not persisted: %+v", saved2)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn 2", ""); err != nil {
		t.Fatal(err)
	}
	tails = nil
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct turn 2: %v", err)
	}
	hasOnce := false
	for _, tl := range tails {
		if strings.Contains(tl, "SOLE_OPTIONAL_ONCE") {
			hasOnce = true
		}
	}
	if !hasOnce {
		t.Fatalf("direct turn 2 should include the once optional block that was not consumed on turn 1: %v", tails)
	}

	// Pi RPC with the same fixture: the real client reports contextbudget.ErrLocal
	// when its estimate exceeds req.ContextWindow, so the fake mirrors that
	// contract by checking the tail the engine hands it.
	// Switching provider scope clears budget authorization; save the pi_rpc
	// scope first, then opt in to the window within that same scope.
	settings.RuntimeMode = "pi_rpc"
	// Restore the direct scope's test-only budget on the new scope; the direct
	// turn already mutated `settings` in place with its 4200 window.
	settings.ContextWindow = 0
	settings.ContextRetry = false
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	settings.ContextWindow = 4200
	settings.ContextRetry = true
	if savedPi, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	} else if savedPi.ContextWindow != 4200 || !savedPi.ContextRetry {
		t.Fatalf("pi runtime budget not persisted: window=%d retry=%v", savedPi.ContextWindow, savedPi.ContextRetry)
	}
	piSess, err := st.CreateSession(ctx, "s_sole_opt_pi", cardID, "SoleOptPi", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	fake := pirpc.NewFakeRuntime()
	var piTails []string
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		piTails = append(piTails, req.TailContext)
		if req.ContextWindow > 0 && len(req.SystemPrompt)+len(req.TailContext) > req.ContextWindow/3 {
			return pirpc.TurnResult{}, contextbudget.ErrLocal
		}
		return pirpc.TurnResult{FinalText: "pi reply", ActiveModel: req.Model}, nil
	}
	eng.SetRuntime(fake)
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "turn 1", ""); err != nil {
		t.Fatal(err)
	}
	sawReduce = false
	if err := eng.RunTurn(ctx, piSess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "context_reduce" {
			sawReduce = true
		}
	}); err != nil {
		t.Fatalf("pi turn 1: %v", err)
	}
	if !sawReduce || len(piTails) < 2 {
		t.Fatalf("expected local reduction and retry for pi request, sawReduce=%v requests=%d", sawReduce, len(piTails))
	}
	if piTails[len(piTails)-1] != "" {
		t.Fatalf("pi retry should send an empty TailContext after dropping the sole optional hook, got %q", piTails[len(piTails)-1])
	}
	assertOnceNotConsumed(t, st, piSess.ID, "preset:sole_opt_once")

	// Once must still be available on the pi session after its sole optional
	// tail was dropped by the local retry.
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	settings.ContextWindow = 30000
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "turn 2", ""); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunTurn(ctx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi turn 2: %v", err)
	}
	if !strings.Contains(piTails[len(piTails)-1], "SOLE_OPTIONAL_ONCE") {
		t.Fatalf("pi turn 2 should include the once optional block that was not consumed on turn 1: %d bytes", len(piTails[len(piTails)-1]))
	}

	// The optionalTail library itself must refuse to shrink to the same text
	// or drop a tail that carries required content.
	tail := optionalTail{required: "REQ_ONLY", full: "REQ_ONLY"}
	if _, _, ok := tail.shrink([]chatMsg{{Role: "system", Content: "REQ_ONLY", budgetTail: true}}, tail.required); ok {
		t.Fatalf("shrink must not drop a tail that equals required")
	}
	withOpt := optionalTail{required: "REQ_ONLY", full: "REQ_ONLY\n\nOPT", noOptHooks: "REQ_ONLY"}
	shrunk, dyn, ok := withOpt.shrink([]chatMsg{{Role: "system", Content: "REQ_ONLY\n\nOPT", budgetTail: true}}, withOpt.noOptHooks)
	if !ok || len(shrunk) != 1 || shrunk[0].Content != "REQ_ONLY" || dyn != "REQ_ONLY" {
		t.Fatalf("shrink should keep required content, got ok=%v dyn=%q msgs=%+v", ok, dyn, shrunk)
	}
}

// collectSystemTails joins every non-Token-0 system message so an empty
// budget-dropped tail cannot hide before the trailing user message.
func collectSystemTails(msgs []any) string {
	var parts []string
	for i, raw := range msgs {
		m, _ := raw.(map[string]any)
		if i > 0 && m["role"] == "system" {
			parts = append(parts, fmt.Sprintf("%q", fmt.Sprint(m["content"])))
		}
	}
	return strings.Join(parts, "|")
}

func assertNoSoleOptionalTail(t *testing.T, label, observed string) {
	t.Helper()
	if strings.Contains(observed, "SOLE_OPTIONAL_") {
		t.Fatalf("%s: optional hook content was not removed: %s", label, observed)
	}
	if strings.Contains(observed, `""`) {
		t.Fatalf("%s: empty system tail message was sent after shrink: %s", label, observed)
	}
}

func assertOnceNotConsumed(t *testing.T, st *store.Store, sessionID, ruleID string) {
	t.Helper()
	turns, err := st.ListTurns(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if turn.Role != "assistant" || turn.StateJSON == "" {
			continue
		}
		var state store.TurnState
		if json.Unmarshal([]byte(turn.StateJSON), &state) != nil {
			continue
		}
		for _, id := range state.AppliedHookRules {
			if id == ruleID {
				t.Fatalf("session %s: budget-dropped optional hook consumed once history: %+v", sessionID, state.AppliedHookRules)
			}
		}
	}
}

// after_response rules with no traceNote (and no other action) must not count
// as fired; otherwise they would burn once/cooldown history for an observation
// no host or model can see.
func TestDeclarativeHooksEmptyAfterResponseNotFired(t *testing.T) {
	ctx := context.Background()
	presetRaw := map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "文风", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{
				{
					"id":            "silent_once",
					"lifecycle":     "after_response",
					"when":          map[string]any{"once": true},
					"afterResponse": map[string]any{},
				},
				{
					"id":            "blank_note_once",
					"lifecycle":     "after_response",
					"when":          map[string]any{"once": true},
					"afterResponse": map[string]any{"traceNote": "   "},
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	_, _ = st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	sess, err := st.CreateSession(ctx, "s_after_empty", cardID, "AfterEmpty", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn 1", ""); err != nil {
		t.Fatal(err)
	}
	var afterTraces int
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "declarative_hooks" && strings.Contains(ev.ToolTitle, "after_response") {
			afterTraces++
		}
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if afterTraces != 0 {
		t.Fatalf("empty after_response actions must not emit a trace, got %d", afterTraces)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if turn.Role != "assistant" || turn.StateJSON == "" {
			continue
		}
		var state store.TurnState
		_ = json.Unmarshal([]byte(turn.StateJSON), &state)
		if len(state.AppliedHookRules) != 0 {
			t.Fatalf("empty after_response actions must not be recorded as fired: %+v", state.AppliedHookRules)
		}
	}
}
