package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestDeclarativeHooksOptionalBudgetDoesNotConsumeOnce(t *testing.T) {
	ctx := context.Background()
	bigOpt := "OPTIONAL_ONCE_MARKER " + strings.Repeat("OPTIONAL_FILLER_", 180)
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
					"id":        "opt_once",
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
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		tail := ""
		for i, raw := range msgs {
			m, _ := raw.(map[string]any)
			if i > 0 && m["role"] == "system" {
				tail = fmt.Sprint(m["content"])
			}
		}
		tails = append(tails, tail)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	cfg, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ContextWindow = 4200
	cfg.ContextRetry = true
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "s_opt_once_budget", cardID, "OptOnce", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn 1", ""); err != nil {
		t.Fatal(err)
	}
	sawReduce := false
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "context_reduce" {
			sawReduce = true
		}
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if !sawReduce {
		t.Fatalf("expected optional hook to be dropped by local budget reduction")
	}
	if len(tails) != 1 || strings.Contains(tails[0], "OPTIONAL_ONCE_MARKER") {
		t.Fatalf("turn 1 should omit the budget-dropped optional marker: %q", tails)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var st1 store.TurnState
	for _, turn := range turns {
		if turn.Role == "assistant" && turn.StateJSON != "" {
			_ = json.Unmarshal([]byte(turn.StateJSON), &st1)
		}
	}
	for _, id := range st1.AppliedHookRules {
		if id == "preset:opt_once" {
			t.Fatalf("budget-dropped optional hook consumed once history: %+v", st1.AppliedHookRules)
		}
	}

	// Turn 2 with a window large enough for the optional block: once must still fire.
	cfg2, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg2.ContextWindow = 6000
	if _, err := st.SaveSettings(ctx, cfg2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "turn 2", ""); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if len(tails) != 2 || !strings.Contains(tails[1], "OPTIONAL_ONCE_MARKER") {
		t.Fatalf("turn 2 should include optional once marker after turn 1 budget drop: %q", tails)
	}
}

func TestDeclarativeHooksTemplateDoesNotAdvanceSharedRNG(t *testing.T) {
	vars := map[string]any{}
	sharedRNG := macros.DeterministicRNG("sess_rng", "preset_rng")
	controlRNG := macros.DeterministicRNG("sess_rng", "preset_rng")
	env := &macros.Env{UserName: "玩家", ChatID: "sess_rng", Vars: vars, RNG: sharedRNG}
	in := hookEvalInput{Vars: vars, MacroEnv: env, RuntimeMode: "direct", TurnDepth: 1}
	presetHooks := &card.HooksConfig{
		Version: 1,
		Rules: []card.DeclarativeHookRule{{
			ID:        "rng_rule",
			Lifecycle: card.HookLifecycleBeforeSend,
			Inject: &card.HookInjectAction{
				Slot:    card.HookSlotTailRequired,
				Content: "{{roll:1d100}}|{{random::A::B}}|{{user}}",
			},
		}},
	}
	for i := 0; i < 3; i++ {
		res := evaluatePreSendHooks(in, nil, presetHooks)
		if len(res.TailRequired) != 1 || !strings.Contains(res.TailRequired[0], "玩家") {
			t.Fatalf("unexpected rendered hook: %+v", res.TailRequired)
		}
		if strings.Contains(res.TailRequired[0], "{{") {
			t.Fatalf("hook macro was not rendered: %q", res.TailRequired[0])
		}
	}
	for i := 0; i < 8; i++ {
		if got, want := sharedRNG.Intn(1_000_000), controlRNG.Intn(1_000_000); got != want {
			t.Fatalf("hook macro advanced the shared turn RNG at draw %d: got %d want %d", i, got, want)
		}
	}
}

func TestDeclarativeHooksUTF8TruncationBoundaries(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"你好", 3, "你"},
		{"你好", 4, "你"},
		{"a你好", 2, "a"},
		{"你好", 6, "你好"},
		{"你好", 1, ""},
	}
	for _, tc := range cases {
		got := truncateUTF8(tc.in, tc.max)
		if got != tc.want {
			t.Fatalf("truncateUTF8(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("truncateUTF8 produced invalid UTF-8 for %q/%d", tc.in, tc.max)
		}
	}
	longNote := strings.Repeat("灵", 200) // 600 bytes; template itself stays under the 512-byte raw limit
	env := &macros.Env{UserName: "玩家", ChatID: "sess_note", LastMessage: longNote}
	presetHooks := &card.HooksConfig{
		Version: 1,
		Rules: []card.DeclarativeHookRule{{
			ID:            "utf8_note",
			Lifecycle:     card.HookLifecycleAfterResponse,
			AfterResponse: &card.HookAfterResponseAction{TraceNote: "{{lastMessage}}"},
		}},
	}
	traces, applied := evaluateAfterResponseHooks(hookEvalInput{MacroEnv: env, RuntimeMode: "direct", TurnDepth: 1}, nil, presetHooks, "reply")
	if len(traces) != 1 || len(applied) != 1 {
		t.Fatalf("expected after_response trace, got traces=%+v applied=%v", traces, applied)
	}
	if !utf8.ValidString(traces[0].Detail) || strings.Contains(traces[0].Detail, "\ufffd") {
		t.Fatalf("after_response trace note was cut mid-UTF-8 rune: %q", traces[0].Detail)
	}
}

func TestDeclarativeHooksPreserveLegacyPresetScripts(t *testing.T) {
	ctx := context.Background()
	presetRaw := map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "文风", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{{
				"id":     "decl_hook",
				"inject": map[string]any{"slot": "tail_required", "content": "DECLARATIVE_HOOK_MARKER"},
			}},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  "({ request }) => { const last = request.messages[request.messages.length - 1]; last.content = String(last.content) + '[LEGACY_FRP_MARKER]'; return request; }",
				},
			},
			"tavern_helper": map[string]any{
				"scripts": []map[string]any{{
					"id":      "th_stop",
					"name":    "旧停止词脚本",
					"enabled": true,
					"content": "$(() => { eventMakeLast(tavern_events.CHAT_COMPLETION_SETTINGS_READY, gd => { gd.stop = [...(gd.stop || []), '<LEGACY_STOP>']; }); });",
				}},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)
	var seenBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "s_legacy_plus_hooks", cardID, "LegacyPlusHooks", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "测试旧脚本并存", ""); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	seenTools := map[string]bool{}
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" {
			seenTools[ev.ToolName] = true
		}
	}); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	rawBody, _ := json.Marshal(seenBody)
	if !strings.Contains(string(rawBody), "DECLARATIVE_HOOK_MARKER") {
		t.Fatalf("declarative hooks marker missing: %s", rawBody)
	}
	if !strings.Contains(string(rawBody), "LEGACY_FRP_MARKER") {
		t.Fatalf("legacy FinalRequestProcessing was suppressed by declarative hooks: %s", rawBody)
	}
	if !strings.Contains(string(rawBody), "LEGACY_STOP") {
		t.Fatalf("legacy TavernHelper stop hook was suppressed by declarative hooks: %s", rawBody)
	}
	for _, name := range []string{"declarative_hooks", "preset_request_script", "preset_tavern_helper"} {
		if !seenTools[name] {
			t.Fatalf("missing expected trace %q, got %v", name, seenTools)
		}
	}
}

func TestDeclarativeHooksDisabledForScratchAndStrict(t *testing.T) {
	hooks := &card.HooksConfig{
		Version: 1,
		Rules: []card.DeclarativeHookRule{{
			ID:     "blocked_rule",
			Inject: &card.HookInjectAction{Slot: card.HookSlotTailRequired, Content: "SHOULD_NOT_LEAK"},
		}},
	}
	cases := map[string]hookEvalInput{
		"strict":      {StrictView: true, TurnDepth: 1},
		"scratch":     {Scratch: true, TurnDepth: 1},
		"singlebatch": {SingleBatch: true, TurnDepth: 1},
	}
	for name, in := range cases {
		res := evaluatePreSendHooks(in, nil, hooks)
		if len(res.TailRequired) != 0 || len(res.TailOptional) != 0 || len(res.AppliedRules) != 0 {
			t.Fatalf("%s mode must disable declarative hooks, got %+v", name, res)
		}
		traces, applied := evaluateAfterResponseHooks(in, nil, hooks, "reply")
		if len(traces) != 0 || len(applied) != 0 {
			t.Fatalf("%s mode must disable after_response hooks, got %+v %v", name, traces, applied)
		}
	}
}
