package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	svSentinelUserName       = "USER-NAME-SECRET-u9x2"
	svSentinelCharName       = "CHAR-NAME-SECRET-c8y3"
	svSentinelSecretVar      = "SECRET-VAR-v7z4"
	svSentinelUntaggedTurn   = "UNTAGGED-HISTORY-h6w5"
	svSentinelNestedGetWI    = "NESTED-GETWI-n4r7"
	svSentinelPrivateLore    = "PRIVATE-LORE-LEDGER-2222"
	svSentinelUntaggedLore   = "UNTAGGED-LEGACY-LORE-3333"
	svSentinelPrivateSpeech  = "PRIVATE-SPEECH-SECRET-6666"
	svSentinelPrivateMemory  = "PRIVATE-MEMORY-8888"
	svSentinelUntaggedMemory = "UNTAGGED-MEMORY-9999"

	svPositivePublicLore   = "PUBLIC-STATIC-LORE-OK-1111"
	svPositivePublicSpeech = "PUBLIC-SPEECH-HELLO-5555"
	svPositivePublicMemory = "PUBLIC-MEMORY-7777"
)

func strictRetrievalCardDoc() map[string]any {
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        svSentinelCharName,
			"description": "街角小店的店员。",
			"first_mes":   "欢迎光临。",
			"character_book": map[string]any{
				"name": "分级世界书",
				"entries": []map[string]any{
					{
						"id":       1,
						"comment":  "公开静态营业时间",
						"keys":     []string{"规则", "小店"},
						"enabled":  true,
						"content":  svPositivePublicLore,
						"audience": map[string]any{"public": true},
					},
					{
						"id":       2,
						"comment":  "公开动态模板词条",
						"keys":     []string{"规则", "动态", "身份"},
						"enabled":  true,
						"content":  "动态模板=<%= userName %>|<%= charName %>|<%= getvar('secret_var') %>|<%= await getwi('私密子表') %>",
						"audience": map[string]any{"public": true},
					},
					{
						"id":       3,
						"comment":  "公开宏词条",
						"keys":     []string{"规则", "宏"},
						"enabled":  true,
						"content":  "宏模板={{user}}|{{char}}|{{getvar::secret_var}}",
						"audience": map[string]any{"public": true},
					},
					{
						"id":       7,
						"comment":  "公开旧标签宏词条",
						"keys":     []string{"规则", "旧标签"},
						"enabled":  true,
						"content":  "旧标签=<USER>|<CHAR>",
						"audience": map[string]any{"public": true},
					},
					{
						"id":       4,
						"comment":  "私密子表",
						"keys":     []string{"子表"},
						"enabled":  true,
						"content":  svSentinelNestedGetWI,
						"audience": map[string]any{"readers": []string{"player", "clerk"}},
					},
					{
						"id":       5,
						"comment":  "店员私密账本",
						"keys":     []string{"规则", "账本"},
						"enabled":  true,
						"content":  svSentinelPrivateLore,
						"audience": map[string]any{"readers": []string{"player", "clerk"}},
					},
					{
						"id":      6,
						"comment": "未标注旧词条",
						"keys":    []string{"规则", "旧词条"},
						"enabled": true,
						"content": svSentinelUntaggedLore,
					},
				},
			},
		},
	}
}

func seedStrictRetrievalScene(t *testing.T, st *store.Store, cardID, sid string) *store.MemoryItem {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, sid, cardID, "小店", "开场。", fmt.Sprintf(`{"secret_var":%q}`, svSentinelSecretVar)); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sid, "assistant", svSentinelUntaggedTurn, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sid, "user", "帮我查一下规则和对话", ""); err != nil {
		t.Fatal(err)
	}
	wvApplyRule(t, st, sid, world.AdvanceClock, "", 30)
	wvApplyNote(t, st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player", "messenger"},
		Text: svPositivePublicSpeech, Scope: world.Audience{Public: true},
	})
	wvApplyNote(t, st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: svSentinelPrivateSpeech, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	pubMem, err := st.AddMemoryWithMeta(ctx, cardID, "world", svPositivePublicMemory+" 规则", sid, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMemoryAudience(ctx, pubMem.ID, world.Audience{Public: true}); err != nil {
		t.Fatal(err)
	}
	privMem, err := st.AddMemoryWithMeta(ctx, cardID, "secret", svSentinelPrivateMemory+" 规则", sid, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMemoryAudience(ctx, privMem.ID, world.Audience{Readers: []string{"player", "clerk"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "legacy", svSentinelUntaggedMemory+" 规则", sid, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	return pubMem
}

func TestStrictViewDefaultToolsDisabled(t *testing.T) {
	ctx := context.Background()
	var captured []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		// Attempt to force a tool call even when tools are disabled.
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_forced","function":{"name":"card_lore","arguments":"{\"query\":\"规则\"}"}}]}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic-model",
		UserName:     svSentinelUserName,
	}); err != nil {
		t.Fatal(err)
	}
	sid := "strict_default_disabled"
	seedStrictRetrievalScene(t, env.st, env.cardID, sid)

	// Default strict view (AllowRetrieval=false) must send 0 tools and abort forced tool calls.
	strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true})
	err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {})
	if err == nil || !strings.Contains(err.Error(), "禁止工具调用") {
		t.Fatalf("default strict view must reject forced tool calls, got %v", err)
	}
	mu.Lock()
	reqs := append([]string(nil), captured...)
	mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request before abort, got %d", len(reqs))
	}
	decoded := wvDecodeBody(t, reqs[0])
	if decoded.tools != 0 {
		t.Fatalf("default strict view must declare 0 tools, got %v", decoded.toolNames)
	}
	for _, forbidden := range []string{svSentinelUserName, svSentinelCharName, svSentinelSecretVar, svSentinelUntaggedTurn} {
		if strings.Contains(reqs[0], forbidden) {
			t.Fatalf("default strict request leaked %q", forbidden)
		}
	}

	// Default Pi RPC strict view must also disable tools & handlers.
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:  "pi_rpc",
		ProviderType: "openai",
		BaseURL:      "http://127.0.0.1:1/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic-model",
		UserName:     svSentinelUserName,
	}); err != nil {
		t.Fatal(err)
	}
	fake := pirpc.NewFakeRuntime()
	fake.QueueTurn(pirpc.TurnResult{FinalText: "好的。"}, nil)
	env.eng.SetRuntime(fake)
	if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("default strict pi RunTurn: %v", err)
	}
	if len(fake.Requests) != 1 {
		t.Fatalf("expected 1 Pi request, got %d", len(fake.Requests))
	}
	if len(fake.Requests[0].StrictAllowedTools) != 0 || fake.Requests[0].Handlers.OnCardLoreCall != nil || fake.Requests[0].ResourceApproval != nil {
		t.Fatalf("default strict Pi request must disable tools/handlers/approval: %+v", fake.Requests[0])
	}
}

func TestStrictViewAllowlistToolFilteringAndFailClosed(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	sid := "strict_tools_filter"
	pubMem := seedStrictRetrievalScene(t, env.st, env.cardID, sid)

	cardPath, err := env.st.GetCardPath(ctx, env.cardID)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatal(err)
	}
	allTurns, _ := env.st.ListTurns(ctx, sid)
	strictView, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"messenger"}, Strict: true, AllowRetrieval: true})
	if err != nil {
		t.Fatalf("prepareStrictTurnView: %v", err)
	}
	strictCtx := withStrictTurnView(ctx, strictView)

	// 1. card_lore returns ONLY static public entry, rejects EJS/macro entries, and never leaks identity/vars/nested getwi.
	loreOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, fmt.Sprintf(`{"secret_var":%q}`, svSentinelSecretVar), "规则", svSentinelUserName, toolCall{
		ID:       "c_lore",
		Type:     "function",
		Function: toolFunction{Name: "card_lore", Arguments: `{"query":"规则"}`},
	})
	if !strings.Contains(loreOut, svPositivePublicLore) {
		t.Fatalf("strict card_lore missing static public entry: %s", loreOut)
	}
	for _, forbidden := range []string{
		svSentinelUserName, svSentinelCharName, svSentinelSecretVar,
		svSentinelNestedGetWI, svSentinelPrivateLore, svSentinelUntaggedLore,
		"动态模板=", "宏模板=", "旧标签=",
	} {
		if strings.Contains(loreOut, forbidden) {
			t.Fatalf("strict card_lore leaked %q: %s", forbidden, loreOut)
		}
	}

	// Querying ONLY the dynamic EJS entry must fail closed without leaking userName/charName/Preview.
	dynOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "身份", svSentinelUserName, toolCall{
		ID:       "c_lore_dyn",
		Type:     "function",
		Function: toolFunction{Name: "card_lore", Arguments: `{"query":"身份"}`},
	})
	if !strings.Contains(dynOut, "拒绝渲染") {
		t.Fatalf("dynamic EJS lore entry must be rejected in strict view, got: %s", dynOut)
	}
	for _, forbidden := range []string{svSentinelUserName, svSentinelCharName, svSentinelSecretVar, svSentinelNestedGetWI, "userName"} {
		if strings.Contains(dynOut, forbidden) {
			t.Fatalf("rejected dynamic lore entry leaked %q: %s", forbidden, dynOut)
		}
	}

	// 2. recall_history returns ONLY visible speech, never private speech or untagged turns.
	recallOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "对话", svSentinelUserName, toolCall{
		ID:       "c_recall",
		Type:     "function",
		Function: toolFunction{Name: "recall_history", Arguments: `{"query":""}`},
	})
	if !strings.Contains(recallOut, svPositivePublicSpeech) {
		t.Fatalf("strict recall_history missing public speech: %s", recallOut)
	}
	for _, forbidden := range []string{svSentinelPrivateSpeech, svSentinelUntaggedTurn} {
		if strings.Contains(recallOut, forbidden) {
			t.Fatalf("strict recall_history leaked %q: %s", forbidden, recallOut)
		}
	}

	// 3. memory_store search returns ONLY public memory, hiding private & untagged.
	memOut, _, _ := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", svSentinelUserName, toolCall{
		ID:       "c_mem_search",
		Type:     "function",
		Function: toolFunction{Name: "memory_store", Arguments: `{"action":"search","query":"规则"}`},
	})
	if !strings.Contains(memOut, svPositivePublicMemory) {
		t.Fatalf("strict memory_store search missing public memory: %s", memOut)
	}
	for _, forbidden := range []string{svSentinelPrivateMemory, svSentinelUntaggedMemory} {
		if strings.Contains(memOut, forbidden) {
			t.Fatalf("strict memory_store search leaked %q: %s", forbidden, memOut)
		}
	}

	// 4. Mutating actions & disallowed tools fail closed.
	for _, tc := range []toolCall{
		{ID: "c_save", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: `{"action":"save","content":"hack"}`}},
		{ID: "c_forget", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: fmt.Sprintf(`{"action":"forget","id":%d}`, pubMem.ID)}},
		{ID: "c_vars", Type: "function", Function: toolFunction{Name: "update_vars", Arguments: `{"patch":{"x":1}}`}},
		{ID: "c_ws_read", Type: "function", Function: toolFunction{Name: "workspace_read", Arguments: `{"path":"a.md"}`}},
		{ID: "c_preset", Type: "function", Function: toolFunction{Name: "preset_tool", Arguments: `{"name":"foo","arguments":{}}`}},
		{ID: "c_unknown", Type: "function", Function: toolFunction{Name: "bash", Arguments: `{}`}},
	} {
		out, _, nextVars := env.eng.executeTool(strictCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", svSentinelUserName, tc)
		if !strings.Contains(out, "被拒绝") || nextVars != "" {
			t.Fatalf("strict view must reject %s (%s), got out=%q nextVars=%q", tc.Function.Name, tc.Function.Arguments, out, nextVars)
		}
	}
}

func TestStrictViewDirectFinalRequestMultiRoundZeroLeak(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		present       []string
		allowPrivate  bool
		extraForbid   []string
		wantPositive2 []string
	}{
		{
			name:          "unknown_empty",
			present:       []string{},
			allowPrivate:  false,
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicMemory},
		},
		{
			name:          "offstage_messenger",
			present:       []string{"messenger"},
			allowPrivate:  false,
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory},
		},
		{
			name:          "intersection_player_messenger",
			present:       []string{"player", "messenger"},
			allowPrivate:  false,
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory},
		},
		{
			name:          "authorized_player_clerk",
			present:       []string{"player", "clerk"},
			allowPrivate:  true,
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory, svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
		},
	}

	alwaysForbidden := []string{
		svSentinelUserName,
		svSentinelCharName,
		svSentinelSecretVar,
		svSentinelUntaggedTurn,
		svSentinelNestedGetWI,
		svSentinelUntaggedLore,
		svSentinelUntaggedMemory,
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var rounds []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				rounds = append(rounds, string(raw))
				n := len(rounds)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				if n == 1 {
					// Request card_lore (both general and dynamic-identity), recall_history, and memory_store search.
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[`+
						`{"index":0,"id":"c_lore_all","function":{"name":"card_lore","arguments":"{\"query\":\"规则\"}"}},`+
						`{"index":1,"id":"c_lore_dyn","function":{"name":"card_lore","arguments":"{\"query\":\"身份\"}"}},`+
						`{"index":2,"id":"c_recall","function":{"name":"recall_history","arguments":"{\"query\":\"\"}"}},`+
						`{"index":3,"id":"c_mem","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"规则\"}"}}`+
						`]}}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: [DONE]`)
					fmt.Fprintln(w)
					if flusher != nil {
						flusher.Flush()
					}
					return
				}
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"已核对。"}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
				if flusher != nil {
					flusher.Flush()
				}
			}))
			defer srv.Close()

			env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
			if _, err := env.st.SaveSettings(ctx, store.AppSettings{
				ProviderType: "openai",
				BaseURL:      srv.URL + "/v1",
				APIKey:       "sk-test",
				DefaultModel: "synthetic-model",
				UserName:     svSentinelUserName,
			}); err != nil {
				t.Fatal(err)
			}
			sid := "strict_direct_multi_" + tc.name
			seedStrictRetrievalScene(t, env.st, env.cardID, sid)

			strictCtx := WithTurnView(ctx, TurnView{Present: tc.present, Strict: true, AllowRetrieval: true})
			if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("RunTurn (%s): %v", tc.name, err)
			}
			mu.Lock()
			gotRounds := append([]string(nil), rounds...)
			mu.Unlock()
			if len(gotRounds) != 2 {
				t.Fatalf("%s: expected 2 upstream rounds (initial + continuation), got %d", tc.name, len(gotRounds))
			}

			forbid := append(append([]string(nil), alwaysForbidden...), tc.extraForbid...)
			for roundIdx, body := range gotRounds {
				for _, sentinel := range forbid {
					if strings.Contains(body, sentinel) {
						t.Fatalf("%s round %d leaked unauthorized sentinel %q: %s", tc.name, roundIdx+1, sentinel, body)
					}
				}
			}
			for _, want := range tc.wantPositive2 {
				if !strings.Contains(gotRounds[1], want) {
					t.Fatalf("%s round 2 missing authorized positive control %q: %s", tc.name, want, gotRounds[1])
				}
			}
		})
	}
}

func TestStrictViewToolApprovalRevocation(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
	sid := "strict_approval_revoke"
	seedStrictRetrievalScene(t, env.st, env.cardID, sid)

	cardPath, err := env.st.GetCardPath(ctx, env.cardID)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatal(err)
	}
	allTurns, _ := env.st.ListTurns(ctx, sid)
	strictView, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"messenger"}, Strict: true, AllowRetrieval: true})
	if err != nil {
		t.Fatal(err)
	}
	turnTx, err := env.st.BeginTurnTransaction(ctx, sid, "send", strictView.allowedTools)
	if err != nil {
		t.Fatal(err)
	}
	revoked := false
	txCtx := store.WithTurnTransaction(withStrictTurnView(ctx, strictView), turnTx)
	txCtx = withTurnApprovalCheck(txCtx, func() error {
		if revoked {
			return errors.New("approval revoked mid-turn")
		}
		return nil
	})

	// Before revocation: allowed.
	okOut, _, _ := env.eng.executeTool(txCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", svSentinelUserName, toolCall{
		ID:       "c_before_revoke",
		Type:     "function",
		Function: toolFunction{Name: "card_lore", Arguments: `{"query":"规则"}`},
	})
	if !strings.Contains(okOut, svPositivePublicLore) {
		t.Fatalf("expected card_lore before revocation to succeed, got %s", okOut)
	}

	// After revocation: rejected AND transaction revoked.
	revoked = true
	rejOut, _, _ := env.eng.executeTool(txCtx, sid, env.cardID, pc, allTurns, 0, `{}`, "规则", svSentinelUserName, toolCall{
		ID:       "c_after_revoke",
		Type:     "function",
		Function: toolFunction{Name: "card_lore", Arguments: `{"query":"规则"}`},
	})
	if !strings.Contains(rejOut, "被拒绝") || !strings.Contains(rejOut, "revoked") {
		t.Fatalf("expected revoked tool call to be rejected, got %s", rejOut)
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
		UserName:     svSentinelUserName,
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

	strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true, AllowRetrieval: true})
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
		UserName:     svSentinelUserName,
	}); err != nil {
		t.Fatal(err)
	}
	fake := pirpc.NewFakeRuntime()
	fake.QueueTurn(pirpc.TurnResult{FinalText: "好的。"}, nil)
	env.eng.SetRuntime(fake)

	strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true, AllowRetrieval: true})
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

func TestStrictViewBundledPiFinalRequestRegression(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	ctx := context.Background()
	t.Run("default_disabled", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		agentDir := filepath.Join(dataDir, "pi")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var rounds []string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			rounds = append(rounds, string(raw))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv-def\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"默认无工具。\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv-def\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()
		models := map[string]any{"providers": map[string]any{"qa": map[string]any{
			"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
			"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
		}}}
		mb, _ := json.Marshal(models)
		if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
			t.Fatal(err)
		}
		env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
		if _, err := env.st.SaveSettings(ctx, store.AppSettings{
			ProviderType: "openai",
			BaseURL:      upstream.URL + "/v1",
			APIKey:       "sk-fixture",
			DefaultModel: "qa/qa-model",
			UserName:     svSentinelUserName,
			Temperature:  0.7,
			RuntimeMode:  "pi_rpc",
		}); err != nil {
			t.Fatal(err)
		}
		sid := "strict_bundled_pi_default_disabled"
		seedStrictRetrievalScene(t, env.st, env.cardID, sid)
		cli, err := pirpc.NewClient(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		env.eng.SetPiClient(cli)

		strictCtx := WithTurnView(ctx, TurnView{Present: []string{"messenger"}, Strict: true})
		if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("bundled Pi default strict RunTurn: %v", err)
		}
		mu.Lock()
		gotRounds := append([]string(nil), rounds...)
		mu.Unlock()
		if len(gotRounds) != 1 {
			t.Fatalf("default strict bundled Pi expected 1 round, got %d", len(gotRounds))
		}
		decoded := wvDecodeBody(t, gotRounds[0])
		if decoded.tools != 0 {
			t.Fatalf("default strict bundled Pi must expose 0 tools, got %v", decoded.toolNames)
		}
		for _, forbidden := range []string{svSentinelUserName, svSentinelCharName, svSentinelSecretVar, svSentinelUntaggedTurn} {
			if strings.Contains(gotRounds[0], forbidden) {
				t.Fatalf("default strict bundled Pi leaked %q", forbidden)
			}
		}
	})
	cases := []struct {
		name          string
		present       []string
		extraForbid   []string
		wantPositive2 []string
	}{
		{
			name:          "unknown_empty",
			present:       []string{},
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicMemory},
		},
		{
			name:          "offstage_messenger",
			present:       []string{"messenger"},
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory},
		},
		{
			name:          "intersection_player_messenger",
			present:       []string{"player", "messenger"},
			extraForbid:   []string{svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory},
		},
		{
			name:          "authorized_player_clerk",
			present:       []string{"player", "clerk"},
			wantPositive2: []string{svPositivePublicLore, svPositivePublicSpeech, svPositivePublicMemory, svSentinelPrivateLore, svSentinelPrivateSpeech, svSentinelPrivateMemory},
		},
	}
	alwaysForbidden := []string{
		svSentinelUserName,
		svSentinelCharName,
		svSentinelSecretVar,
		svSentinelUntaggedTurn,
		svSentinelNestedGetWI,
		svSentinelUntaggedLore,
		svSentinelUntaggedMemory,
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			dataDir := filepath.Join(tmp, "data")
			agentDir := filepath.Join(dataDir, "pi")
			if err := os.MkdirAll(agentDir, 0o755); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var rounds []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				rounds = append(rounds, string(raw))
				n := len(rounds)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				if n == 1 {
					fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":["+
						"{\"index\":0,\"id\":\"call_sv_1\",\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"规则\\\"}\"}},"+
						"{\"index\":1,\"id\":\"call_sv_2\",\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"身份\\\"}\"}},"+
						"{\"index\":2,\"id\":\"call_sv_3\",\"type\":\"function\",\"function\":{\"name\":\"recall_history\",\"arguments\":\"{\\\"query\\\":\\\"\\\"}\"}},"+
						"{\"index\":3,\"id\":\"call_sv_4\",\"type\":\"function\",\"function\":{\"name\":\"memory_store\",\"arguments\":\"{\\\"action\\\":\\\"search\\\",\\\"query\\\":\\\"规则\\\"}\"}}"+
						"]},\"finish_reason\":null}]}\n\n")
					fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n")
				} else {
					fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"已核对。\"},\"finish_reason\":null}]}\n\n")
					fmt.Fprint(w, "data: {\"id\":\"chatcmpl-sv\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}))
			defer upstream.Close()

			models := map[string]any{"providers": map[string]any{"qa": map[string]any{
				"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
				"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
			}}}
			mb, _ := json.Marshal(models)
			if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
				t.Fatal(err)
			}

			env := newWVEnvWithCard(t, strictRetrievalCardDoc(), nil)
			if _, err := env.st.SaveSettings(ctx, store.AppSettings{
				ProviderType: "openai",
				BaseURL:      upstream.URL + "/v1",
				APIKey:       "sk-fixture",
				DefaultModel: "qa/qa-model",
				UserName:     svSentinelUserName,
				Temperature:  0.7,
				RuntimeMode:  "pi_rpc",
			}); err != nil {
				t.Fatal(err)
			}
			sid := "strict_bundled_pi_" + tc.name
			seedStrictRetrievalScene(t, env.st, env.cardID, sid)

			cli, err := pirpc.NewClient(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			env.eng.SetPiClient(cli)

			strictCtx := WithTurnView(ctx, TurnView{Present: tc.present, Strict: true, AllowRetrieval: true})
			if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("bundled Pi strict RunTurn (%s): %v", tc.name, err)
			}
			mu.Lock()
			gotRounds := append([]string(nil), rounds...)
			mu.Unlock()
			if len(gotRounds) < 2 {
				t.Fatalf("%s: expected >=2 bundled Pi rounds, got %d", tc.name, len(gotRounds))
			}

			forbid := append(append([]string(nil), alwaysForbidden...), tc.extraForbid...)
			for roundIdx, body := range gotRounds {
				for _, sentinel := range forbid {
					if strings.Contains(body, sentinel) {
						t.Fatalf("%s bundled Pi round %d leaked unauthorized sentinel %q: %s", tc.name, roundIdx+1, sentinel, body)
					}
				}
			}
			for _, want := range tc.wantPositive2 {
				if !strings.Contains(gotRounds[1], want) {
					t.Fatalf("%s bundled Pi round 2 missing authorized positive control %q: %s", tc.name, want, gotRounds[1])
				}
			}
		})
	}
}
