package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func strictRetrievalCardDoc() map[string]any {
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "店员阿澄",
			"description": "街角小店的店员。",
			"first_mes":   "欢迎光临。",
			"character_book": map[string]any{
				"name": "分级世界书",
				"entries": []map[string]any{
					{
						"id":       1,
						"comment":  "公开营业时间",
						"keys":     []string{"规则", "小店"},
						"enabled":  true,
						"content":  "PUBLIC-LORE-HOURS-1111 变量测试=<%= getvar('secret_var') || 'EMPTY' %>",
						"audience": map[string]any{"public": true},
					},
					{
						"id":       2,
						"comment":  "店员私密账本",
						"keys":     []string{"规则", "账本"},
						"enabled":  true,
						"content":  "PRIVATE-LORE-LEDGER-2222",
						"audience": map[string]any{"readers": []string{"player", "clerk"}},
					},
					{
						"id":      3,
						"comment": "未标注旧词条",
						"keys":    []string{"规则", "旧词条"},
						"enabled": true,
						"content": "UNTAGGED-LEGACY-LORE-3333",
					},
				},
			},
		},
	}
}

func TestStrictViewAllowlistToolFilteringAndFailClosed(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	sid := "strict_tools_filter"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "小店", "开场。", `{"secret_var":"TOP-SECRET-VAR-9999"}`); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := env.st.AppendTurn(ctx, sid, "assistant", "UNTAGGED-RAW-TURN-4444", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.AppendTurn(ctx, sid, "user", "帮我查一下规则和对话", ""); err != nil {
		t.Fatal(err)
	}
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 30)
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player", "messenger"},
		Text: "PUBLIC-SPEECH-HELLO-5555", Scope: world.Audience{Public: true},
	})
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: "PRIVATE-SPEECH-SECRET-6666", Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})

	// Seed memories: public, private (player+clerk), and untagged.
	pubMem, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "world", "PUBLIC-MEMORY-7777 规则", sid, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetMemoryAudience(ctx, pubMem.ID, world.Audience{Public: true}); err != nil {
		t.Fatal(err)
	}
	privMem, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "secret", "PRIVATE-MEMORY-8888 规则", sid, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetMemoryAudience(ctx, privMem.ID, world.Audience{Readers: []string{"player", "clerk"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "legacy", "UNTAGGED-MEMORY-9999 规则", sid, 0, 0, 0); err != nil {
		t.Fatal(err)
	}

	cardPath, err := env.st.GetCardPath(ctx, env.cardID)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatal(err)
	}
	allTurns, _ := env.st.ListTurns(ctx, sid)
	strictView, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"messenger"}, Strict: true})
	if err != nil {
		t.Fatalf("prepareStrictTurnView: %v", err)
	}
	strictCtx := withStrictTurnView(ctx, strictView)

	// 1. card_lore returns ONLY public entry, hides private & untagged, and EJS sees no secret_var.
	loreOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{"secret_var":"TOP-SECRET-VAR-9999"}`, "规则", "旅人", toolCall{
		ID:       "c_lore",
		Type:     "function",
		Function: toolFunction{Name: "card_lore", Arguments: `{"query":"规则"}`},
	})
	if !strings.Contains(loreOut, "PUBLIC-LORE-HOURS-1111") || !strings.Contains(loreOut, "EMPTY") {
		t.Fatalf("strict card_lore missing public entry or leaked EJS var: %s", loreOut)
	}
	for _, forbidden := range []string{"PRIVATE-LORE-LEDGER-2222", "UNTAGGED-LEGACY-LORE-3333", "TOP-SECRET-VAR-9999"} {
		if strings.Contains(loreOut, forbidden) {
			t.Fatalf("strict card_lore leaked %q: %s", forbidden, loreOut)
		}
	}

	// 2. recall_history returns ONLY visible speech, never private speech or untagged turns.
	recallOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "对话", "旅人", toolCall{
		ID:       "c_recall",
		Type:     "function",
		Function: toolFunction{Name: "recall_history", Arguments: `{"query":""}`},
	})
	if !strings.Contains(recallOut, "PUBLIC-SPEECH-HELLO-5555") {
		t.Fatalf("strict recall_history missing public speech: %s", recallOut)
	}
	for _, forbidden := range []string{"PRIVATE-SPEECH-SECRET-6666", "UNTAGGED-RAW-TURN-4444"} {
		if strings.Contains(recallOut, forbidden) {
			t.Fatalf("strict recall_history leaked %q: %s", forbidden, recallOut)
		}
	}

	// 3. memory_store search returns ONLY public memory, hiding private & untagged.
	memOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", "旅人", toolCall{
		ID:       "c_mem_search",
		Type:     "function",
		Function: toolFunction{Name: "memory_store", Arguments: `{"action":"search","query":"规则"}`},
	})
	if !strings.Contains(memOut, "PUBLIC-MEMORY-7777") {
		t.Fatalf("strict memory_store search missing public memory: %s", memOut)
	}
	for _, forbidden := range []string{"PRIVATE-MEMORY-8888", "UNTAGGED-MEMORY-9999"} {
		if strings.Contains(memOut, forbidden) {
			t.Fatalf("strict memory_store search leaked %q: %s", forbidden, memOut)
		}
	}

	// 4. Mutating actions & disallowed tools fail closed.
	for _, tc := range []toolCall{
		{ID: "c_save", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: `{"action":"save","content":"hack"}`}},
		{ID: "c_forget", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: fmt.Sprintf(`{"action":"forget","id":%d}`, pubMem.ID)}},
		{ID: "c_vars", Type: "function", Function: toolFunction{Name: "update_vars", Arguments: `{"patch":{"x":1}}`}},
		{ID: "c_preset", Type: "function", Function: toolFunction{Name: "preset_tool", Arguments: `{"name":"foo","arguments":{}}`}},
		{ID: "c_unknown", Type: "function", Function: toolFunction{Name: "bash", Arguments: `{}`}},
	} {
		out, _, nextVars := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", "旅人", tc)
		if !strings.Contains(out, "被拒绝") || nextVars != "" {
			t.Fatalf("strict view must reject %s (%s), got out=%q nextVars=%q", tc.Function.Name, tc.Function.Arguments, out, nextVars)
		}
	}
}

func TestStrictViewDirectMidTurnAnchorChangeAbortsBeforeContinuation(t *testing.T) {
	ctx := context.Background()
	var reqCount int32
	var env *wvEnv
	sid := "strict_midturn_abort"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&reqCount, 1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Advance world clock mid-turn before tool execution runs!
			wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 5)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"card_lore","arguments":"{\"query\":\"规则\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"不应到达第二轮"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env = newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic-model",
		UserName:     "旅人",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "小店", "开场。", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.AppendTurn(ctx, sid, "user", "查一下规则", ""); err != nil {
		t.Fatal(err)
	}
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 10)

	strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true})
	err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "锚点") {
		t.Fatalf("expected mid-turn anchor change to abort strict turn, got %v", err)
	}
	if got := atomic.LoadInt32(&reqCount); got != 1 {
		t.Fatalf("aborted mid-turn must not dispatch continuation request, got %d requests", got)
	}
}

func TestStrictViewPiRPCAllowlistParity(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	sid := "strict_pi_allowlist"
	wvSeedPrivateScene(t, env, sid)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:  "pi_rpc",
		ProviderType: "openai",
		BaseURL:      "http://127.0.0.1:1/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic-model",
		UserName:     "旅人",
	}); err != nil {
		t.Fatal(err)
	}
	fake := pirpc.NewFakeRuntime()
	fake.QueueTurn(pirpc.TurnResult{FinalText: "好的。"}, nil)
	env.eng.SetRuntime(fake)

	strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true})
	if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn strict pi: %v", err)
	}
	if len(fake.Requests) != 1 {
		t.Fatalf("expected 1 Pi request, got %d", len(fake.Requests))
	}
	req := fake.Requests[0]
	wantTools := toolcontract.StrictViewToolNames()
	if len(req.StrictAllowedTools) != len(wantTools) {
		t.Fatalf("StrictAllowedTools = %v, want %v", req.StrictAllowedTools, wantTools)
	}
	for i, name := range wantTools {
		if req.StrictAllowedTools[i] != name {
			t.Fatalf("StrictAllowedTools[%d] = %q, want %q", i, req.StrictAllowedTools[i], name)
		}
	}
	if req.Handlers.OnCardLoreCall == nil || req.Handlers.OnRecallHistoryCall == nil || req.Handlers.OnMemoryStoreCall == nil {
		t.Fatal("strict Pi request must bind allowlisted read-only handlers")
	}
	if req.Handlers.OnUpdateVars != nil || req.Handlers.OnUpdateVarsCall != nil || req.Handlers.OnPresetTool != nil || req.Handlers.OnPresetToolCall != nil {
		t.Fatal("strict Pi request must never bind mutating or preset handlers")
	}
	if req.Callbacks.OnBeforeRequest == nil || req.Callbacks.OnBeforeTool == nil {
		t.Fatal("strict Pi request must wire OnBeforeRequest and OnBeforeTool callbacks")
	}
	// After RunTurn committed a new assistant turn, the frozen anchor moved,
	// so both OnBeforeRequest and OnBeforeTool must fail closed on stale anchor.
	if err := req.Callbacks.OnBeforeRequest(); err == nil || !strings.Contains(err.Error(), "锚点") {
		t.Fatalf("expected stale-anchor rejection from OnBeforeRequest after turn commit, got %v", err)
	}
	if err := req.Callbacks.OnBeforeTool("c3", "memory_store", map[string]any{"action": "search", "query": "规则"}); err == nil || !strings.Contains(err.Error(), "锚点") {
		t.Fatalf("expected stale-anchor rejection from OnBeforeTool after turn commit, got %v", err)
	}
	// Verify Direct and Pi RPC strict bridge schemas match 1:1.
	var bridgeSpecs []map[string]any
	if err := json.Unmarshal([]byte(toolcontract.StrictBridgeSpecsJSON()), &bridgeSpecs); err != nil {
		t.Fatalf("unmarshal StrictBridgeSpecsJSON: %v", err)
	}
	directDefs := toolcontract.StrictViewOpenAIToolDefs()
	if len(bridgeSpecs) != len(directDefs) {
		t.Fatalf("strict bridge specs (%d) != direct defs (%d)", len(bridgeSpecs), len(directDefs))
	}
}
