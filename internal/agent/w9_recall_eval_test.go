package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	w9SVUserName        = "W9-SV-USER-SECRET-u1"
	w9SVCharName        = "W9-SV-CHAR-SECRET-c1"
	w9SVSecretVar       = "W9-SV-VAR-SECRET-v1"
	w9SVUntaggedTurn    = "W9-SV-UNTAGGED-TURN-t1"
	w9SVPrivTitleSecret = "W9-SV-PRIV-TITLE-SECRET-99"
	w9SVPrivLore        = "W9-SV-PRIV-LORE-CONTENT-22"
	w9SVUntaggedLore    = "W9-SV-UNTAGGED-LORE-33"
	w9SVPrivSpeech      = "W9-SV-PRIV-SPEECH-44"
	w9SVPrivMemory      = "W9-SV-PRIV-MEMORY-55"
	w9SVUntaggedMemory  = "W9-SV-UNTAGGED-MEMORY-66"

	w9SVPubLore   = "W9-SV-PUB-LORE-OK-11"
	w9SVPubSpeech = "W9-SV-PUB-SPEECH-OK-77"
	w9SVPubMemory = "W9-SV-PUB-MEMORY-OK-88"
)

func w9StrictCardDoc() map[string]any {
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        w9SVCharName,
			"description": "北境档案室严格视角合成角色。",
			"first_mes":   "欢迎来到档案室。",
			"character_book": map[string]any{
				"name": "W9严格视角分级世界书",
				"entries": []map[string]any{
					{
						"id":       1,
						"comment":  "公开档案通则",
						"keys":     []string{"北境档案"},
						"enabled":  true,
						"content":  w9SVPubLore,
						"audience": map[string]any{"public": true},
					},
					{
						"id":       2,
						"comment":  w9SVPrivTitleSecret,
						"keys":     []string{"北境档案", "密匣"},
						"enabled":  true,
						"content":  w9SVPrivLore,
						"audience": map[string]any{"readers": []string{"player", "clerk"}},
					},
					{
						"id":      3,
						"comment": "未标注旧条目",
						"keys":    []string{"北境档案"},
						"enabled": true,
						"content": w9SVUntaggedLore,
					},
				},
			},
		},
	}
}

func seedW9StrictScene(t *testing.T, st *store.Store, cardID, sid string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, sid, cardID, "W9严格视角场景", "开场。", fmt.Sprintf(`{"secret_var":%q}`, w9SVSecretVar)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sid, "assistant", w9SVUntaggedTurn, "{}"); err != nil {
		t.Fatalf("AppendTurn assistant: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sid, "user", "请核对北境档案和对话记录。", ""); err != nil {
		t.Fatalf("AppendTurn user: %v", err)
	}
	wvApplyRule(t, st, sid, world.AdvanceClock, "", 15)
	wvApplyNote(t, st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player", "messenger"},
		Text: w9SVPubSpeech, Scope: world.Audience{Public: true},
	})
	wvApplyNote(t, st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: w9SVPrivSpeech, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	pubMem, err := st.AddMemoryWithMeta(ctx, cardID, "fact", w9SVPubMemory+" 北境档案", sid, 0, 0, 0)
	if err != nil {
		t.Fatalf("AddMemory pub: %v", err)
	}
	if err := st.SetMemoryAudience(ctx, pubMem.ID, world.Audience{Public: true}); err != nil {
		t.Fatalf("SetMemoryAudience pub: %v", err)
	}
	privMem, err := st.AddMemoryWithMeta(ctx, cardID, "secret", w9SVPrivMemory+" 北境档案", sid, 0, 0, 0)
	if err != nil {
		t.Fatalf("AddMemory priv: %v", err)
	}
	if err := st.SetMemoryAudience(ctx, privMem.ID, world.Audience{Readers: []string{"player", "clerk"}}); err != nil {
		t.Fatalf("SetMemoryAudience priv: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "legacy", w9SVUntaggedMemory+" 北境档案", sid, 0, 0, 0); err != nil {
		t.Fatalf("AddMemory untagged: %v", err)
	}
}

// TestW9StrictViewAwareVsUnawareRetrieval verifies strict-view opt-in retrieval
// (TurnView{Strict: true, AllowRetrieval: true}, not exposed on POST /api/chat/stream)
// across aware, unaware, empty, and intersection views, inspecting EVERY upstream
// HTTP request and tool result for content, title, and disallowed tool leaks.
func TestW9StrictViewAwareVsUnawareRetrieval(t *testing.T) {
	ctx := context.Background()
	alwaysForbidden := []string{
		w9SVUserName,
		w9SVCharName,
		w9SVSecretVar,
		w9SVUntaggedTurn,
		w9SVUntaggedLore,
		w9SVUntaggedMemory,
	}

	cases := []struct {
		name         string
		present      []string
		wantInRound2 []string
		forbidAll    []string
	}{
		{
			name:         "aware_player_clerk",
			present:      []string{"player", "clerk"},
			wantInRound2: []string{w9SVPubLore, w9SVPubSpeech, w9SVPubMemory, w9SVPrivLore, w9SVPrivSpeech, w9SVPrivMemory},
			forbidAll:    nil,
		},
		{
			name:         "unaware_messenger",
			present:      []string{"messenger"},
			wantInRound2: []string{w9SVPubLore, w9SVPubSpeech, w9SVPubMemory},
			forbidAll:    []string{w9SVPrivTitleSecret, w9SVPrivLore, w9SVPrivSpeech, w9SVPrivMemory},
		},
		{
			name:         "empty_view",
			present:      []string{},
			wantInRound2: []string{w9SVPubLore, w9SVPubMemory},
			forbidAll:    []string{w9SVPrivTitleSecret, w9SVPrivLore, w9SVPrivSpeech, w9SVPrivMemory},
		},
		{
			name:         "intersection_player_messenger",
			present:      []string{"player", "messenger"},
			wantInRound2: []string{w9SVPubLore, w9SVPubSpeech, w9SVPubMemory},
			forbidAll:    []string{w9SVPrivTitleSecret, w9SVPrivLore, w9SVPrivSpeech, w9SVPrivMemory},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				requests = append(requests, string(raw))
				step := len(requests)
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				if step == 1 {
					// Step 1: call all 3 strict-view allowlisted tools + 1 disallowed workspace_read tool.
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[`+
						`{"index":0,"id":"w9_lore","function":{"name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}},`+
						`{"index":1,"id":"w9_recall","function":{"name":"recall_history","arguments":"{\"query\":\"\"}"}},`+
						`{"index":2,"id":"w9_mem","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"北境档案\"}"}},`+
						`{"index":3,"id":"w9_ws_denied","function":{"name":"workspace_read","arguments":"{\"path\":\"archives/doc_001.md\"}"}}`+
						`]}}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: [DONE]`)
					fmt.Fprintln(w)
					return
				}
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"严格视角核验完成。"}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			}))
			defer srv.Close()

			env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
			if _, err := env.st.SaveSettings(ctx, store.AppSettings{
				ProviderType: "openai",
				BaseURL:      srv.URL + "/v1",
				APIKey:       "fixture-only",
				DefaultModel: "w9-synth",
				UserName:     w9SVUserName,
			}); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			sid := "w9_sv_" + tc.name
			seedW9StrictScene(t, env.st, env.cardID, sid)

			var traceDetails []string
			strictCtx := WithTurnView(ctx, TurnView{
				Present:        tc.present,
				Strict:         true,
				AllowRetrieval: true,
			})
			if err := env.eng.RunTurn(strictCtx, sid, "", false, func(ev StreamEvent) {
				if ev.Type == "tool_trace" {
					traceDetails = append(traceDetails, ev.ToolTitle+"\n"+ev.ToolDetail)
				}
			}); err != nil {
				t.Fatalf("RunTurn(%s): %v", tc.name, err)
			}

			mu.Lock()
			gotReqs := append([]string(nil), requests...)
			mu.Unlock()
			if len(gotReqs) != 2 {
				t.Fatalf("expected 2 upstream HTTP requests, got %d", len(gotReqs))
			}

			// Verify workspace_read is NEVER declared in strict-view tools.
			decoded0 := wvDecodeBody(t, gotReqs[0])
			for _, tn := range decoded0.toolNames {
				if strings.HasPrefix(tn, "workspace_") {
					t.Fatalf("strict view must not declare workspace tool %q", tn)
				}
			}

			// Inspect EVERY upstream HTTP request and tool trace for forbidden markers (content + titles).
			forbidList := append(append([]string(nil), alwaysForbidden...), tc.forbidAll...)
			for i, reqBody := range gotReqs {
				for _, f := range forbidList {
					if strings.Contains(reqBody, f) {
						t.Fatalf("%s request[%d] leaked forbidden marker %q", tc.name, i, f)
					}
				}
			}
			allTraces := strings.Join(traceDetails, "\n")
			for _, f := range forbidList {
				if strings.Contains(allTraces, f) {
					t.Fatalf("%s tool_trace leaked forbidden marker %q", tc.name, f)
				}
			}

			// Verify authorized evidence reached Stage 4 (next actual HTTP request).
			for _, want := range tc.wantInRound2 {
				if !strings.Contains(gotReqs[1], want) {
					t.Fatalf("%s request[1] missing authorized evidence %q", tc.name, want)
				}
			}
			// Verify disallowed workspace_read failed closed in tool output.
			if !strings.Contains(gotReqs[1], "被拒绝") {
				t.Fatalf("%s request[1] expected fail-closed rejection for workspace_read", tc.name)
			}
		})
	}
}

// TestW9StrictViewRevocationAndNoPartialCommit verifies that revoking turn approval
// mid-turn stops subsequent tool execution, fails the turn, and commits NO partial turn.
func TestW9StrictViewRevocationAndNoPartialCommit(t *testing.T) {
	ctx := context.Background()
	var revoked atomic.Bool
	var upstreamCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Emit partial text + a tool call, and flip revocation before host executes tool.
			revoked.Store(true)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"撤权前的半截正文...","tool_calls":[{"index":0,"id":"c_rev","function":{"name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"撤权后不应提交的正文。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "fixture-only",
		DefaultModel: "w9-synth",
		UserName:     w9SVUserName,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sid := "w9_sv_revoke_no_commit"
	seedW9StrictScene(t, env.st, env.cardID, sid)
	turnsBefore, err := env.st.ListTurns(ctx, sid)
	if err != nil {
		t.Fatalf("ListTurns before: %v", err)
	}

	strictCtx := WithTurnView(ctx, TurnView{
		Present:        []string{"player", "clerk"},
		Strict:         true,
		AllowRetrieval: true,
	})
	strictCtx = withTurnApprovalCheck(strictCtx, func() error {
		if revoked.Load() {
			return errors.New("authorization revoked mid-turn")
		}
		return nil
	})

	runErr := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {})
	if runErr == nil {
		t.Fatalf("expected revoked turn to fail, got nil")
	}

	turnsAfter, err := env.st.ListTurns(ctx, sid)
	if err != nil {
		t.Fatalf("ListTurns after: %v", err)
	}
	if len(turnsAfter) != len(turnsBefore) {
		t.Fatalf("revoked turn must not commit partial assistant turn: before=%d after=%d", len(turnsBefore), len(turnsAfter))
	}
}

// TestW9DirectFourStepResponsesFallbackBaseline verifies the exact PERF-1 intra-turn
// protocol reuse count on the 4-step fallback loop (reduced from 4 Chat + 4 Responses = 8
// on b9a3980): step 0 Chat Completions rejected with /v1/responses hint -> steps 0-3 use
// Responses (3 read-only tool calls + final text) -> exact 1 Chat + 4 Responses = 5 HTTP attempts.
func TestW9DirectFourStepResponsesFallbackBaseline(t *testing.T) {
	ctx := context.Background()
	var chatAttempts atomic.Int32
	var responsesAttempts atomic.Int32
	var totalAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalAttempts.Add(1)
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatAttempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model requires /v1/responses endpoint","type":"invalid_request_error"}}`))
			return
		case "/v1/responses":
			step := responsesAttempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			switch step {
			case 1:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc1","name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			case 2:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc2","name":"recall_history","arguments":"{\"start_floor\":1,\"end_floor\":2}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":110,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			case 3:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc3","name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"北境档案\"}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			default:
				fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"四步回退基线核验完成。"}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":130,"output_tokens":20}}}`)
				fmt.Fprintln(w)
			}
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "fixture-only",
		DefaultModel: "w9-synth",
		UserName:     "W9Tester",
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sid := "w9_4step_fallback_baseline"
	seedW9StrictScene(t, env.st, env.cardID, sid)
	turnsBefore, _ := env.st.ListTurns(ctx, sid)

	var toolTraceCount int
	if err := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && (ev.ToolName == "card_lore" || ev.ToolName == "recall_history" || ev.ToolName == "memory_store") {
			toolTraceCount++
		}
	}); err != nil {
		t.Fatalf("RunTurn 4-step fallback: %v", err)
	}

	// Exact PERF-1 intra-turn protocol reuse assertion: 1 Chat + 4 Responses = 5 HTTP attempts
	// (reduced from 4 Chat + 4 Responses = 8 on b9a3980; NEVER accept "5 or 8").
	if chatAttempts.Load() != 1 || responsesAttempts.Load() != 4 || totalAttempts.Load() != 5 {
		t.Fatalf("expected exact PERF-1 1 chat + 4 responses = 5 HTTP attempts, got chat=%d responses=%d total=%d",
			chatAttempts.Load(), responsesAttempts.Load(), totalAttempts.Load())
	}
	if toolTraceCount != 3 {
		t.Fatalf("expected 3 read-only tool executions, got %d", toolTraceCount)
	}
	turnsAfter, _ := env.st.ListTurns(ctx, sid)
	if len(turnsAfter) != len(turnsBefore)+1 || turnsAfter[len(turnsAfter)-1].Content != "四步回退基线核验完成。" {
		t.Fatalf("expected 1 committed assistant turn with final text, got delta=%d", len(turnsAfter)-len(turnsBefore))
	}
}

// TestW9PreSendContextBudgetStopZeroUpstreamHTTP verifies that insufficient local
// context budget stops BEFORE sending any HTTP packet (0 upstream hits) and commits nothing.
func TestW9PreSendContextBudgetStopZeroUpstreamHTTP(t *testing.T) {
	ctx := context.Background()
	var upstreamHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
	baseCfg := store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "fixture-only",
		DefaultModel: "w9-synth",
		UserName:     "W9Tester",
	}
	if _, err := env.st.SaveSettings(ctx, baseCfg); err != nil {
		t.Fatalf("SaveSettings base: %v", err)
	}
	baseCfg.ContextWindow = 1024
	baseCfg.ContextRetry = false
	savedCfg, err := env.st.SaveSettings(ctx, baseCfg)
	if err != nil {
		t.Fatalf("SaveSettings contextWindow: %v", err)
	}
	if savedCfg.ContextWindow != 1024 {
		t.Fatalf("expected saved ContextWindow=1024, got %d", savedCfg.ContextWindow)
	}
	sid := "w9_presend_budget_stop"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "预算预检", "开场。", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := env.st.AppendTurn(ctx, sid, "user", strings.Repeat("超长预检拦截测试负载。", 600), ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	turnsBefore, _ := env.st.ListTurns(ctx, sid)

	err = env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {})
	if !errors.Is(err, contextbudget.ErrLocal) {
		t.Fatalf("expected contextbudget.ErrLocal pre-send stop, got %v", err)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("pre-send budget stop must send 0 HTTP requests, got %d", upstreamHits.Load())
	}
	turnsAfter, _ := env.st.ListTurns(ctx, sid)
	if len(turnsAfter) != len(turnsBefore) {
		t.Fatalf("pre-send budget stop must not commit any assistant turn")
	}
}

var errW9PreSendBudgetExceeded = errors.New("w9_presend_budget_exceeded_before_send")

type w9PreSendBudgetTransport struct {
	base        http.RoundTripper
	capAttempts int32
	reserved    atomic.Int32
	intercepted atomic.Int32
}

func (tr *w9PreSendBudgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for {
		cur := tr.reserved.Load()
		if cur >= tr.capAttempts {
			tr.intercepted.Add(1)
			return nil, fmt.Errorf("%w: reserved=%d cap=%d", errW9PreSendBudgetExceeded, cur, tr.capAttempts)
		}
		if tr.reserved.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	base := tr.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// TestW9PreSendPerAttemptBudgetGuardFourStepFallback verifies per-attempt pre-send
// reservation on the 4-step Chat->Responses fallback loop with PERF-1 intra-turn
// protocol reuse (reduced from b9a3980 cap=7/8 to exact PERF-1 boundary cap=4/5):
//   - cap=4: exactly 4 HTTP attempts reach upstream (1 Chat + 3 Responses), the 5th
//     attempt is intercepted BEFORE send (intercepted=1), and NO assistant turn is committed.
//   - cap=5: exact PERF-1 1 Chat + 4 Responses = 5 HTTP attempts, 3 tool calls,
//     0 interceptions, and 1 normal commit.
func TestW9PreSendPerAttemptBudgetGuardFourStepFallback(t *testing.T) {
	runCase := func(t *testing.T, capAttempts int32, wantErr bool, wantChat, wantResp, wantTotal, wantIntercepted int32, wantCommitDelta int) {
		t.Helper()
		ctx := context.Background()
		var chatAttempts atomic.Int32
		var responsesAttempts atomic.Int32
		var totalAttempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalAttempts.Add(1)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatAttempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"This model requires /v1/responses endpoint","type":"invalid_request_error"}}`))
				return
			case "/v1/responses":
				step := responsesAttempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				switch step {
				case 1:
					fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc1","name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":15}}}`)
					fmt.Fprintln(w)
				case 2:
					fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc2","name":"recall_history","arguments":"{\"start_floor\":1,\"end_floor\":2}"}}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":110,"output_tokens":15}}}`)
					fmt.Fprintln(w)
				case 3:
					fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc3","name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"北境档案\"}"}}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"output_tokens":15}}}`)
					fmt.Fprintln(w)
				default:
					fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"逐次预扣核验完成。"}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":130,"output_tokens":20}}}`)
					fmt.Fprintln(w)
				}
				return
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
		guard := &w9PreSendBudgetTransport{
			base:        env.eng.httpClient.Transport,
			capAttempts: capAttempts,
		}
		env.eng.httpClient.Transport = guard

		if _, err := env.st.SaveSettings(ctx, store.AppSettings{
			ProviderType: "openai",
			BaseURL:      srv.URL + "/v1",
			APIKey:       "fixture-only",
			DefaultModel: "w9-synth",
			UserName:     "W9Tester",
		}); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		sid := fmt.Sprintf("w9_presend_per_attempt_cap_%d", capAttempts)
		seedW9StrictScene(t, env.st, env.cardID, sid)
		turnsBefore, _ := env.st.ListTurns(ctx, sid)

		var toolTraceCount int
		runErr := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && (ev.ToolName == "card_lore" || ev.ToolName == "recall_history" || ev.ToolName == "memory_store") {
				toolTraceCount++
			}
		})

		if wantErr {
			if runErr == nil {
				t.Fatalf("cap=%d: expected pre-send budget error, got nil", capAttempts)
			}
			if !errors.Is(runErr, errW9PreSendBudgetExceeded) && !strings.Contains(runErr.Error(), errW9PreSendBudgetExceeded.Error()) {
				t.Fatalf("cap=%d: expected pre-send budget error, got %v", capAttempts, runErr)
			}
		} else if runErr != nil {
			t.Fatalf("cap=%d: unexpected error: %v", capAttempts, runErr)
		}

		if chatAttempts.Load() != wantChat || responsesAttempts.Load() != wantResp || totalAttempts.Load() != wantTotal {
			t.Fatalf("cap=%d: upstream attempts mismatch: got chat=%d resp=%d total=%d, want chat=%d resp=%d total=%d",
				capAttempts, chatAttempts.Load(), responsesAttempts.Load(), totalAttempts.Load(), wantChat, wantResp, wantTotal)
		}
		if guard.reserved.Load() != wantTotal || guard.intercepted.Load() != wantIntercepted {
			t.Fatalf("cap=%d: guard counters mismatch: reserved=%d intercepted=%d, want reserved=%d intercepted=%d",
				capAttempts, guard.reserved.Load(), guard.intercepted.Load(), wantTotal, wantIntercepted)
		}
		if toolTraceCount != 3 {
			t.Fatalf("cap=%d: expected 3 tool executions before 5th attempt, got %d", capAttempts, toolTraceCount)
		}
		turnsAfter, _ := env.st.ListTurns(ctx, sid)
		if len(turnsAfter)-len(turnsBefore) != wantCommitDelta {
			t.Fatalf("cap=%d: commit delta=%d, want %d", capAttempts, len(turnsAfter)-len(turnsBefore), wantCommitDelta)
		}
	}

	t.Run("cap_4_intercepts_5th_before_send_no_extra_commit", func(t *testing.T) {
		runCase(t, 4, true, 1, 3, 4, 1, 0)
	})
	t.Run("cap_5_sufficient_allows_exact_1chat_4responses", func(t *testing.T) {
		runCase(t, 5, false, 1, 4, 5, 0, 1)
	})
}
