package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func setupDeclarativeHooksFixture(t *testing.T, wsHooksJSON string, presetRaw map[string]any) (*store.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "hooks.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name":        "钩子测试角色",
			"description": "稳定角色设定 Token-0",
			"first_mes":   "欢迎来到酒馆。",
		},
	})
	if err := os.WriteFile(filepath.Join(tmp, "hook_card.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	cardID := summaries[0].ID

	if wsHooksJSON != "" {
		wsDir := filepath.Join(tmp, "cards", cardID, "workspace")
		if err := os.MkdirAll(filepath.Join(wsDir, "logs"), 0755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "index.md"), []byte("WORKSPACE_INDEX_CONTENT"), 0644); err != nil {
			t.Fatalf("write index.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "logs", "recap.txt"), []byte("old-1\nold-2\nRECAP_TAIL_LINE_1\nRECAP_TAIL_LINE_2\n"), 0644); err != nil {
			t.Fatalf("write recap.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "hooks.json"), []byte(wsHooksJSON), 0644); err != nil {
			t.Fatalf("write hooks.json: %v", err)
		}
	}

	presetName := ""
	if presetRaw != nil {
		presetBytes, _ := json.Marshal(presetRaw)
		parsed, err := card.ParsePresetBytes(presetBytes, "DeclarativeHooksPreset")
		if err != nil {
			t.Fatalf("ParsePresetBytes: %v", err)
		}
		if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
			t.Fatalf("UpsertParsedPreset: %v", err)
		}
		presetName = parsed.Name
	}
	return st, cardID, presetName
}

func TestDeclarativeHooksDirectAndPiRPCParity(t *testing.T) {
	ctx := context.Background()
	wsHooks := `{
		"version": 1,
		"workspace": {
			"allowExtensions": [".md", ".txt"],
			"denyPatterns": ["drafts/**"],
			"maxReadLines": 100,
			"maxReadBytes": 8192
		},
		"sessionStart": {
			"injectFiles": ["index.md"],
			"injectTailLines": [{"path": "logs/recap.txt", "lines": 2}]
		}
	}`
	presetRaw := map[string]any{
		"temperature": 0.75,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "稳定文风前缀", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{
				{
					"id":        "boss_alert",
					"lifecycle": "before_send",
					"when": map[string]any{
						"vars": []map[string]any{
							{"key": "stats.hp", "op": "lt", "value": 50},
						},
						"userMessageRegex": "(?i)belltower|钟楼",
					},
					"inject": map[string]any{
						"slot":    "tail_required",
						"content": "PRESET_REQUIRED_ALERT for {{user}}",
					},
					"sampling": map[string]any{
						"maxTokens": 777,
						"stop":      []string{"</HOOK_STOP>"},
					},
				},
				{
					"id":        "scene_flavor",
					"lifecycle": "after_worldinfo",
					"inject": map[string]any{
						"slot":    "tail_optional",
						"content": "PRESET_OPTIONAL_FLAVOR",
					},
				},
				{
					"id":        "audit_after",
					"lifecycle": "after_response",
					"afterResponse": map[string]any{
						"traceNote": "Parity turn audited",
					},
				},
			},
		},
	}

	st, cardID, presetName := setupDeclarativeHooksFixture(t, wsHooks, presetRaw)

	var directBodies []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		directBodies = append(directBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"direct reply\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	settings := store.AppSettings{
		RuntimeMode:      "direct",
		ProviderType:     "openai",
		BaseURL:          upstream.URL + "/v1",
		APIKey:           "sk-test",
		DefaultModel:     "mock-model",
		UserName:         "冒险者",
		Temperature:      0.7,
		ActivePresetName: presetName,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	makeSess := func(id string) string {
		s, err := st.CreateSession(ctx, id, cardID, "Parity", "欢迎来到酒馆。", `{"stats":{"hp":25}}`)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "我推开了钟楼的大门。", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		return s.ID
	}
	directSess := makeSess("s_hooks_direct")
	piSess := makeSess("s_hooks_pi")

	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	var directEvents []StreamEvent
	if err := eng.RunTurn(ctx, directSess, "", false, func(ev StreamEvent) {
		directEvents = append(directEvents, ev)
	}); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}

	piSettings := settings
	piSettings.RuntimeMode = "pi_rpc"
	if _, err := st.SaveSettings(ctx, piSettings); err != nil {
		t.Fatalf("SaveSettings pi: %v", err)
	}
	fake := pirpc.NewFakeRuntime()
	var piReqs []pirpc.TurnRequest
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		piReqs = append(piReqs, req)
		return pirpc.TurnResult{FinalText: "pi reply", ActiveModel: req.Model}, nil
	}
	eng.SetRuntime(fake)
	var piEvents []StreamEvent
	if err := eng.RunTurn(ctx, piSess, "", false, func(ev StreamEvent) {
		piEvents = append(piEvents, ev)
	}); err != nil {
		t.Fatalf("pi RunTurn: %v", err)
	}

	if len(directBodies) != 1 || len(piReqs) != 1 {
		t.Fatalf("expected 1 direct and 1 pi request, got %d / %d", len(directBodies), len(piReqs))
	}

	// Verify Token-0 system prompt is identical and free of dynamic hook content.
	directMsgs, _ := directBodies[0]["messages"].([]any)
	sys0, _ := directMsgs[0].(map[string]any)
	directSys := fmt.Sprint(sys0["content"])
	if directSys != piReqs[0].SystemPrompt {
		t.Fatalf("system prompt diverged between Direct and Pi RPC")
	}
	for _, dynamicMarker := range []string{"WORKSPACE_INDEX_CONTENT", "RECAP_TAIL_LINE_1", "PRESET_REQUIRED_ALERT", "PRESET_OPTIONAL_FLAVOR"} {
		if strings.Contains(directSys, dynamicMarker) {
			t.Fatalf("dynamic hook content %q leaked into Token-0 system prompt", dynamicMarker)
		}
	}

	// Verify Direct dynamic tail and Pi RPC TailContext are byte-identical and contain all hook injections.
	var directTail string
	for i, raw := range directMsgs {
		m, _ := raw.(map[string]any)
		if i > 0 && m["role"] == "system" {
			directTail = fmt.Sprint(m["content"])
		}
	}
	if directTail != piReqs[0].TailContext {
		t.Fatalf("dynamic tail diverged:\nDIRECT=%q\nPI=%q", directTail, piReqs[0].TailContext)
	}
	for _, want := range []string{
		"WORKSPACE_INDEX_CONTENT",
		"RECAP_TAIL_LINE_1",
		"RECAP_TAIL_LINE_2",
		"PRESET_REQUIRED_ALERT for 冒险者",
		"PRESET_OPTIONAL_FLAVOR",
	} {
		if !strings.Contains(directTail, want) {
			t.Fatalf("tail missing expected hook content %q:\n%s", want, directTail)
		}
	}
	if strings.Contains(directTail, "old-1") {
		t.Fatalf("injectTailLines should only include trailing 2 lines, found old-1:\n%s", directTail)
	}

	// Verify sampling overrides (max_tokens + stop) are identical across Direct and Pi RPC.
	if gotMax, _ := directBodies[0]["max_tokens"].(float64); int(gotMax) != 777 {
		t.Fatalf("direct max_tokens = %v, want 777", directBodies[0]["max_tokens"])
	}
	if piReqs[0].ProviderParams == nil || piReqs[0].ProviderParams.MaxTokens == nil || *piReqs[0].ProviderParams.MaxTokens != 777 {
		t.Fatalf("pi max_tokens = %+v, want 777", piReqs[0].ProviderParams)
	}
	directStops, _ := directBodies[0]["stop"].([]any)
	if len(directStops) != 1 || fmt.Sprint(directStops[0]) != "</HOOK_STOP>" {
		t.Fatalf("direct stop = %+v, want [</HOOK_STOP>]", directStops)
	}
	if len(piReqs[0].ProviderParams.Stop) != 1 || piReqs[0].ProviderParams.Stop[0] != "</HOOK_STOP>" {
		t.Fatalf("pi stop = %+v, want [</HOOK_STOP>]", piReqs[0].ProviderParams.Stop)
	}

	// Verify both pre_send and after_response declarative_hooks tool traces were emitted.
	checkTraces := func(label string, evs []StreamEvent) {
		sawPre, sawAfter := false, false
		for _, ev := range evs {
			if ev.Type == "tool_trace" && ev.ToolName == "declarative_hooks" {
				if strings.Contains(ev.ToolTitle, "pre_send") {
					sawPre = true
				}
				if strings.Contains(ev.ToolTitle, "after_response") {
					sawAfter = true
				}
			}
		}
		if !sawPre || !sawAfter {
			t.Fatalf("%s missing declarative_hooks traces: sawPre=%v sawAfter=%v", label, sawPre, sawAfter)
		}
	}
	checkTraces("direct", directEvents)
	checkTraces("pi_rpc", piEvents)
}

func TestDeclarativeHooksPreservePrefixCacheStability(t *testing.T) {
	ctx := context.Background()
	presetRaw := map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "固定前缀", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{
				{
					"id":        "dynamic_turn_note",
					"lifecycle": "before_send",
					"inject": map[string]any{
						"slot":    "tail_optional",
						"content": "Dynamic user input echo: {{lastUserMessage}}",
					},
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	_, _ = st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	sess, err := st.CreateSession(ctx, "s_prefix_hooks", cardID, "Prefix", "开场白", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.

	for i, msg := range []string{"第一轮消息", "第二轮完全不同的消息", "第三轮继续推进"} {
		if _, err := st.AppendTurn(ctx, sess.ID, "user", msg, ""); err != nil {
			t.Fatal(err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && ev.ToolName == "context_prefix" {
				t.Fatalf("turn %d reported unexpected Token-0 prefix mutation: %s | %s", i+1, ev.ToolTitle, ev.ToolDetail)
			}
		}); err != nil {
			t.Fatalf("turn %d failed: %v", i+1, err)
		}
	}
}

func TestDeclarativeHooksBudgetShrinkAndRecoveryLedger(t *testing.T) {
	// 1. Unit check on optionalTail ranked reduction with noOptHooks.
	plan := optionalTail{
		required:   "world\n\nhook_req",
		full:       "world\n\nhook_req\n\nflash\n\nrecall12\n\nhook_opt",
		noOptHooks: "world\n\nhook_req\n\nflash\n\nrecall12",
		noFlash:    "world\n\nhook_req\n\nrecall12",
		prefixes:   []string{"world\n\nhook_req\n\nrecall1"},
	}
	for _, want := range []string{
		"world\n\nhook_req\n\nflash\n\nrecall12",
		"world\n\nhook_req\n\nrecall12",
		"world\n\nhook_req\n\nrecall1",
		"world\n\nhook_req",
	} {
		got, _ := plan.next(true)
		if got != want {
			t.Fatalf("local next = %q, want %q", got, want)
		}
	}
	// Provider overflow retry jumps straight to required (preserving tail_required).
	plan.noOptHooks = "world\n\nhook_req\n\nflash\n\nrecall12"
	if got, _ := plan.next(false); got != "world\n\nhook_req" {
		t.Fatalf("provider next = %q, want required", got)
	}

	// 2. End-to-end RunTurn budget overflow test: large tail_optional is shrunk while tail_required stays.
	ctx := context.Background()
	bigOpt := strings.Repeat("OPTIONAL_FILLER_", 300) // ~4800 bytes (~1600 est tokens)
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
					"id": "req_rule",
					"inject": map[string]any{
						"slot":    "tail_required",
						"content": "MUST_KEEP_REQUIRED_HOOK",
					},
				},
				{
					"id": "opt_rule",
					"inject": map[string]any{
						"slot":    "tail_optional",
						"content": bigOpt,
					},
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)

	var seenTail string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		for i, raw := range msgs {
			m, _ := raw.(map[string]any)
			if i > 0 && m["role"] == "system" {
				seenTail = fmt.Sprint(m["content"])
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"shrunk ok\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	// ContextWindow=4200 forces local preflight overflow when bigOpt is present,
	// and succeeds once optionalTail.shrink drops tail_optional (#15 workspace
	// tool declarations enlarge the base request).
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
	sess, err := st.CreateSession(ctx, "s_budget_hooks", cardID, "Budget", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "测试预算缩减", ""); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	sawReduce := false
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "context_reduce" {
			sawReduce = true
		}
	}); err != nil {
		t.Fatalf("RunTurn under budget pressure failed: %v", err)
	}
	if !sawReduce {
		t.Fatalf("expected context_reduce trace when tail_optional exceeded budget")
	}
	if !strings.Contains(seenTail, "MUST_KEEP_REQUIRED_HOOK") {
		t.Fatalf("tail_required was dropped during shrink: %q", seenTail)
	}
	if strings.Contains(seenTail, "OPTIONAL_FILLER_") {
		t.Fatalf("tail_optional was not removed during shrink: %q", seenTail)
	}
}

func TestDeclarativeHooksOnceCooldownAndStrictViewGating(t *testing.T) {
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
					"id":   "only_once",
					"when": map[string]any{"once": true},
					"inject": map[string]any{
						"slot":    "tail_required",
						"content": "ONCE_MARKER",
					},
				},
				{
					"id":   "cool_rule",
					"when": map[string]any{"cooldownTurns": 1},
					"inject": map[string]any{
						"slot":    "tail_optional",
						"content": "COOLDOWN_MARKER",
					},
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

	_, _ = st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	sess, err := st.CreateSession(ctx, "s_once_cd", cardID, "OnceCD", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.

	for i := 1; i <= 3; i++ {
		if _, err := st.AppendTurn(ctx, sess.ID, "user", fmt.Sprintf("turn %d", i), ""); err != nil {
			t.Fatal(err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	if len(tails) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(tails))
	}
	// Turn 1: both ONCE_MARKER and COOLDOWN_MARKER fire.
	if !strings.Contains(tails[0], "ONCE_MARKER") || !strings.Contains(tails[0], "COOLDOWN_MARKER") {
		t.Fatalf("turn 1 missing markers: %q", tails[0])
	}
	// Turn 2: ONCE_MARKER skipped, COOLDOWN_MARKER in cooldown.
	if strings.Contains(tails[1], "ONCE_MARKER") || strings.Contains(tails[1], "COOLDOWN_MARKER") {
		t.Fatalf("turn 2 should skip once and cooldown rules: %q", tails[1])
	}
	// Turn 3: ONCE_MARKER still skipped, COOLDOWN_MARKER fires again.
	if strings.Contains(tails[2], "ONCE_MARKER") || !strings.Contains(tails[2], "COOLDOWN_MARKER") {
		t.Fatalf("turn 3 expected COOLDOWN_MARKER only: %q", tails[2])
	}

	// Verify strictView suppresses declarative hooks completely.
	strictRes := evaluatePreSendHooks(hookEvalInput{
		StrictView: true,
		TurnDepth:  1,
	}, nil, &card.HooksConfig{
		Version: 1,
		Rules: []card.DeclarativeHookRule{{
			ID:     "strict_blocked",
			Inject: &card.HookInjectAction{Slot: card.HookSlotTailRequired, Content: "SHOULD_NOT_LEAK"},
		}},
	})
	if len(strictRes.TailRequired) != 0 || len(strictRes.TailOptional) != 0 {
		t.Fatalf("strictView must suppress declarative hooks, got %+v", strictRes)
	}
}

func TestDeclarativeHooksInvalidWorkspaceFailsClosedAndLegacyFallback(t *testing.T) {
	ctx := context.Background()
	// Invalid workspace hooks.json with unsafe shell command must fail closed with trace warning.
	badWSHooks := `{"version":1,"command":"echo pwned"}`
	// Preset without declarative hooks, using legacy FinalRequestProcessing -> must still run!
	legacyPreset := map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "文风", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  "({ request }) => { request.messages.push({ role: 'system', content: 'LEGACY_FRP_APPLIED' }); return request; }",
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, badWSHooks, legacyPreset)

	var seenBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"legacy ok\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	_, _ = st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	sess, err := st.CreateSession(ctx, "s_legacy_fb", cardID, "Legacy", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "测试回退", ""); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	sawRejectTrace := false
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "declarative_hooks" && strings.Contains(ev.ToolTitle, "拒绝加载") {
			sawRejectTrace = true
		}
	}); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !sawRejectTrace {
		t.Fatalf("expected fail-closed declarative_hooks rejection trace for invalid workspace hooks.json")
	}
	rawBody, _ := json.Marshal(seenBody)
	if !strings.Contains(string(rawBody), "LEGACY_FRP_APPLIED") {
		t.Fatalf("legacy FinalRequestProcessing fallback did not execute: %s", string(rawBody))
	}
}

func TestDeclarativeHooksTemplatesStayReadOnly(t *testing.T) {
	nested := map[string]any{"hp": float64(25)}
	vars := map[string]any{"stat_data": nested, "top": "keep"}
	env := &macros.Env{UserName: "玩家", Vars: vars}
	in := hookEvalInput{Vars: vars, MacroEnv: env, RuntimeMode: "direct", TurnDepth: 1}
	presetHooks := &card.HooksConfig{
		Version: 1,
		Rules: []card.DeclarativeHookRule{{
			ID:        "template_write_attempt",
			Lifecycle: card.HookLifecycleBeforeSend,
			Inject: &card.HookInjectAction{
				Slot:    card.HookSlotTailRequired,
				Content: "{{setvar::stat_data.hp::999}}{{setvar::injected_top::1}}{{setvar::nested_path::new.deep.value}}TAIL",
			},
		}},
	}
	res := evaluatePreSendHooks(in, nil, presetHooks)
	if len(res.TailRequired) != 1 || !strings.Contains(res.TailRequired[0], "TAIL") {
		t.Fatalf("expected injected tail content, got %+v", res.TailRequired)
	}
	if got := nested["hp"]; got != float64(25) {
		t.Fatalf("hook template mutated shared nested session var: stat_data.hp=%v", got)
	}
	if got := vars["top"]; got != "keep" {
		t.Fatalf("hook template mutated shared session vars: top=%v", got)
	}
	if _, exists := vars["injected_top"]; exists {
		t.Fatalf("hook template authored a top-level session var: %+v", vars)
	}
	if _, exists := vars["nested_path"]; exists {
		t.Fatalf("hook template authored a nested session var: %+v", vars)
	}
	if len(vars) != 2 {
		t.Fatalf("session vars gained entries from a hook template: %+v", vars)
	}
	if env.VarsChanged {
		t.Fatalf("hook template must not mark the shared macro env dirty")
	}
}

func TestDeclarativeHooksAfterResponseOnceAndCooldownPersist(t *testing.T) {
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
					"id":            "audit_once",
					"lifecycle":     "after_response",
					"when":          map[string]any{"once": true},
					"afterResponse": map[string]any{"traceNote": "audited once"},
				},
				{
					"id":            "audit_cooldown",
					"lifecycle":     "after_response",
					"when":          map[string]any{"cooldownTurns": 1},
					"afterResponse": map[string]any{"traceNote": "cooled"},
				},
			},
		},
	}
	st, cardID, presetName := setupDeclarativeHooksFixture(t, "", presetRaw)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\ndata: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	_, _ = st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", ActivePresetName: presetName,
	})
	sess, err := st.CreateSession(ctx, "s_after_once", cardID, "AfterOnce", "开场", "{}")
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	var hits []int
	for i := 1; i <= 3; i++ {
		if _, err := st.AppendTurn(ctx, sess.ID, "user", fmt.Sprintf("turn %d", i), ""); err != nil {
			t.Fatal(err)
		}
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("turn %d RunTurn: %v", i, err)
		}
		turns, err := st.ListTurns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, turn := range turns {
			if turn.Role != "assistant" || turn.StateJSON == "" {
				continue
			}
			var state store.TurnState
			if json.Unmarshal([]byte(turn.StateJSON), &state) != nil {
				continue
			}
			var traces []store.ToolTrace
			if json.Unmarshal(state.Traces, &traces) != nil {
				continue
			}
			for _, tr := range traces {
				if tr.ToolName == "declarative_hooks" && strings.Contains(tr.Title, "after_response") {
					count++
				}
			}
		}
		hits = append(hits, count)
	}
	if hits[0] != 1 {
		t.Fatalf("turn 1 should record one after_response trace, got %d", hits[0])
	}
	if hits[1] != 1 {
		t.Fatalf("turn 2 should skip once rule and cooled rule, trace count = %d", hits[1])
	}
	if hits[2] != 2 {
		t.Fatalf("turn 3 should fire cooled rule again while once stays spent, trace count = %d", hits[2])
	}
}
