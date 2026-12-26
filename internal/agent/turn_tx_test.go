package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestAgentToolsStagePerTurnAndRevokeBlocksLateCalls(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "agent_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	e := newLoopbackTestEngine(st)
	sess, err := st.CreateSession(ctx, "s_agent_tx", "card_agent_tx", "Agent 事务", "", `{"affinity":10}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	purpose := &card.ParsedCard{}
	call := func(txCtx context.Context, id, name, args, vars string) (string, TraceRecord, string) {
		return e.executeTool(txCtx, sess.ID, "card_agent_tx", purpose, nil, 0, vars, "hello", "Player", toolCall{
			ID: id, Type: "function", Function: toolFunction{Name: name, Arguments: args},
		})
	}

	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars", "memory_store"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	txCtx := store.WithTurnTransaction(ctx, tx)
	out, _, nextVars := call(txCtx, "c_vars", "update_vars", `{"patch":{"affinity":42}}`, `{"affinity":10}`)
	if !strings.Contains(out, "当前最新会话变量") || !strings.Contains(nextVars, "42") {
		t.Fatalf("unexpected update_vars result: %q %q", out, nextVars)
	}
	out, _, _ = call(txCtx, "c_mem", "memory_store", `{"action":"save","category":"fact","content":"likes moonlight","importance":80,"confidence":0.9}`, nextVars)
	if !strings.Contains(out, "暂存") {
		t.Fatalf("memory save should be staged: %q", out)
	}
	// The model can see its own staged memory inside this turn only.
	out, _, _ = call(txCtx, "c_search", "memory_store", `{"action":"search","query":"moonlight"}`, nextVars)
	if !strings.Contains(out, "likes moonlight") {
		t.Fatalf("staged memory should be searchable in-turn: %q", out)
	}
	// Same callId+args replays without adding another op.
	beforeOps, _ := st.ListTurnOperations(ctx, tx.RunID)
	out2, _, _ := call(txCtx, "c_vars", "update_vars", `{"patch":{"affinity":42}}`, `{"affinity":10}`)
	afterOps, _ := st.ListTurnOperations(ctx, tx.RunID)
	if out2 != out && !strings.Contains(out2, "42") {
		t.Fatalf("unexpected replay result: %q", out2)
	}
	// Legacy duplicate call returns the original result string; op count must stay stable.
	if strings.Contains(out2, "被拒绝") || len(afterOps) != len(beforeOps) {
		t.Fatalf("duplicate call was not idempotent: out=%q ops %d->%d", out2, len(beforeOps), len(afterOps))
	}
	out, _, _ = call(txCtx, "c_vars", "update_vars", `{"patch":{"affinity":99}}`, nextVars)
	if !strings.Contains(out, "被拒绝") {
		t.Fatalf("same callId with different args must be denied: %q", out)
	}
	out, _, _ = call(txCtx, "c_unknown", "shell", `{}`, nextVars)
	if !strings.Contains(out, "被拒绝") {
		t.Fatalf("tool outside allowed list must be denied: %q", out)
	}

	// Nothing may reach durable tables before commit.
	got, _ := st.GetSession(ctx, sess.ID)
	if got.VarsJSON != `{"affinity":10}` {
		t.Fatalf("staged vars leaked to session: %s", got.VarsJSON)
	}
	mems, _ := st.SearchMemories(ctx, "card_agent_tx", "", 10)
	if len(mems) != 0 {
		t.Fatalf("staged memory leaked to store: %+v", mems)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) != 0 {
		t.Fatalf("turn leaked before commit: %+v", turns)
	}

	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "test revoke"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	out, _, _ = call(txCtx, "c_late", "update_vars", `{"patch":{"affinity":77}}`, nextVars)
	if !strings.Contains(out, "被拒绝") {
		t.Fatalf("late call after revoke must be denied: %q", out)
	}
	got, _ = st.GetSession(ctx, sess.ID)
	mems, _ = st.SearchMemories(ctx, "card_agent_tx", "", 10)
	if got.VarsJSON != `{"affinity":10}` || len(mems) != 0 {
		t.Fatalf("revoked transaction applied facts: vars=%s mems=%+v", got.VarsJSON, mems)
	}

	// A fresh transaction commits both the variable patch and memory atomically.
	tx2, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars", "memory_store"})
	txCtx2 := store.WithTurnTransaction(ctx, tx2)
	_, _, nextVars = call(txCtx2, "d_vars", "update_vars", `{"patch":{"affinity":42}}`, `{"affinity":10}`)
	_, _, _ = call(txCtx2, "d_mem", "memory_store", `{"action":"save","category":"fact","content":"likes moonlight","importance":80,"confidence":0.9}`, nextVars)
	saved, err := st.CommitTurnTransaction(ctx, tx2, store.TurnCommitPayload{Content: "ok", StateJSON: `{}`, VarsJSON: nextVars, PostVarsJSON: nextVars, VarsSource: "agent_tool"})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	got, _ = st.GetSession(ctx, sess.ID)
	mems, _ = st.SearchMemories(ctx, "card_agent_tx", "", 10)
	if !strings.Contains(got.VarsJSON, "42") || len(mems) != 1 || mems[0].Content != "likes moonlight" || saved.ID == 0 {
		t.Fatalf("commit result mismatch: vars=%s mems=%+v saved=%+v", got.VarsJSON, mems, saved)
	}
}

func TestEngineFormalEntryFailureCancellationAndConflict(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "engine_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "事务验收卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "txcard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	targetMem, err := st.AddMemoryWithMeta(ctx, summaries[0].ID, "fact", "existing forget target", "seed_session", 0, 60, 0.8)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta target: %v", err)
	}

	var mode string
	var reqCount int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if reqCount%2 == 1 {
			content := "must not leak"
			patch := `{"credits":50}`
			if mode == "success" {
				content = "remembered truth"
				patch = `{"credits":880}`
			}
			patchEsc := strings.ReplaceAll(patch, `"`, `\"`)
			forgetCall := ""
			if mode != "success" {
				forgetCall = fmt.Sprintf(`,{"index":2,"id":"call_forget_%d","function":{"name":"memory_store","arguments":"{\"action\":\"forget\",\"id\":%d}"}}`, reqCount, targetMem.ID)
			}
			line := fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_vars_%d","function":{"name":"update_vars","arguments":"{\"patch\":%s}"}},{"index":1,"id":"call_mem_%d","function":{"name":"memory_store","arguments":"{\"action\":\"save\",\"category\":\"fact\",\"content\":\"%s\",\"importance\":80,\"confidence\":0.9}"}}%s]}}]}`, reqCount, patchEsc, reqCount, content, forgetCall)
			fmt.Fprintln(w, line)
			fmt.Fprintln(w)
			flusher.Flush()
			fmt.Fprintln(w, "data: [DONE]")
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}
		if mode == "fail" {
			http.Error(w, "upstream failed after staging", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"本回合已经提交。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "data: [DONE]")
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer upstream.Close()
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	eng := newLoopbackTestEngine(st)
	newSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "正式局", "你好", `{"credits":100}`)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "测试失败注入", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		return s
	}

	// 1) Success path commits variables, memory and assistant turn atomically.
	mode = "success"
	reqCount = 0
	okSess := newSession("s_formal_ok")
	if err := eng.RunTurn(ctx, okSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("success RunTurn: %v", err)
	}
	got, _ := st.GetSession(ctx, okSess.ID)
	mems, _ := st.SearchMemories(ctx, summaries[0].ID, "", 20)
	turns, _ := st.ListTurns(ctx, okSess.ID)
	if !strings.Contains(got.VarsJSON, "880") || len(mems) != 2 || len(turns) != 3 {
		t.Fatalf("success path mismatch: vars=%s mems=%+v turns=%d", got.VarsJSON, mems, len(turns))
	}
	sawTarget, sawSuccess := false, false
	for _, m := range mems {
		if m.ID == targetMem.ID {
			sawTarget = true
		}
		if strings.Contains(m.Content, "remembered truth") {
			sawSuccess = true
		}
	}
	if !sawTarget || !sawSuccess {
		t.Fatalf("success path memory contents mismatch: %+v", mems)
	}

	// 2) Upstream fails after tool staging: nothing new persists, transaction revoked.
	mode = "fail"
	reqCount = 0
	failSess := newSession("s_formal_fail")
	var sawStagedTrace bool
	err = eng.RunTurn(ctx, failSess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "update_vars" {
			sawStagedTrace = true
		}
	})
	if err == nil {
		t.Fatalf("expected failure when upstream fails after staging")
	}
	if !sawStagedTrace {
		t.Fatalf("expected staged tool trace before upstream failure")
	}
	got, _ = st.GetSession(ctx, failSess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 20)
	turns, _ = st.ListTurns(ctx, failSess.ID)
	txs, _ := st.ListTurnTransactions(ctx, failSess.ID, 10)
	if got.VarsJSON != `{"credits":100}` || len(mems) != 2 || !hasMemoryContent(mems, "existing forget target") || hasMemoryContent(mems, "must not leak") || len(turns) != 2 {
		t.Fatalf("upstream failure leaked facts: vars=%s mems=%d turns=%d", got.VarsJSON, len(mems), len(turns))
	}
	if len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("expected revoked tx after upstream failure: %+v", txs)
	}

	// 3) Cancellation during tool trace: late next request cannot commit.
	mode = "cancel"
	reqCount = 0
	cancelSess := newSession("s_formal_cancel")
	cctx, cancel := context.WithCancel(ctx)
	err = eng.RunTurn(cctx, cancelSess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "update_vars" {
			cancel()
		}
	})
	if err == nil {
		t.Fatalf("expected cancellation error")
	}
	got, _ = st.GetSession(ctx, cancelSess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 20)
	turns, _ = st.ListTurns(ctx, cancelSess.ID)
	if got.VarsJSON != `{"credits":100}` || len(mems) != 2 || !hasMemoryContent(mems, "existing forget target") || hasMemoryContent(mems, "must not leak") || len(turns) != 2 {
		t.Fatalf("cancel leaked facts: vars=%s mems=%d turns=%d", got.VarsJSON, len(mems), len(turns))
	}

	// 4) Concurrent external vars change before commit -> conflict, old/new external fact preserved, staged discarded.
	mode = "conflict"
	reqCount = 0
	conflictSess := newSession("s_formal_conflict")
	var conflictTriggered bool
	err = eng.RunTurn(ctx, conflictSess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "update_vars" && !conflictTriggered {
			conflictTriggered = true
			_ = st.UpdateSessionVars(ctx, conflictSess.ID, `{"credits":777}`)
		}
	})
	if err == nil || !strings.Contains(err.Error(), "版本") && !errors.Is(err, store.ErrTurnConflict) {
		if err == nil {
			t.Fatalf("expected version conflict error")
		}
	}
	got, _ = st.GetSession(ctx, conflictSess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 20)
	turns, _ = st.ListTurns(ctx, conflictSess.ID)
	if got.VarsJSON != `{"credits":777}` || len(mems) != 2 || !hasMemoryContent(mems, "existing forget target") || hasMemoryContent(mems, "must not leak") || len(turns) != 2 {
		t.Fatalf("conflict handling mismatch: vars=%s mems=%d turns=%d", got.VarsJSON, len(mems), len(turns))
	}
}

func TestAgentMemoryForgetStagesAndRollsBackOrCommits(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "agent_forget_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "s_forget_tx", "card_forget_tx", "遗忘事务", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	m, err := st.AddMemoryWithMeta(ctx, "card_forget_tx", "fact", "forget target alpha", sess.ID, 0, 60, 0.8)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta: %v", err)
	}
	e := newLoopbackTestEngine(st)
	call := func(txCtx context.Context, id, args string) (string, TraceRecord, string) {
		return e.executeTool(txCtx, sess.ID, "card_forget_tx", &card.ParsedCard{}, nil, 0, `{}`, "hello", "Player", toolCall{
			ID: id, Type: "function", Function: toolFunction{Name: "memory_store", Arguments: args},
		})
	}

	// Staged forget hides the memory in-turn but does not delete it before commit; revoke restores visibility.
	tx, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"memory_store"})
	txCtx := store.WithTurnTransaction(ctx, tx)
	out, _, _ := call(txCtx, "f1", fmt.Sprintf(`{"action":"forget","id":%d}`, m.ID))
	if !strings.Contains(out, "暂存遗忘") {
		t.Fatalf("expected staged forget: %q", out)
	}
	out, _, _ = call(txCtx, "f_search", `{"action":"search","query":"alpha"}`)
	if strings.Contains(out, "forget target alpha") {
		t.Fatalf("staged forget memory still searchable in-turn: %q", out)
	}
	all, _ := st.SearchMemories(ctx, "card_forget_tx", "", 10)
	if len(all) != 1 || all[0].ID != m.ID {
		t.Fatalf("staged forget deleted memory before commit: %+v", all)
	}
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "cancel forget"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	all, _ = st.SearchMemories(ctx, "card_forget_tx", "", 10)
	if len(all) != 1 || all[0].ID != m.ID {
		t.Fatalf("revoked forget deleted memory: %+v", all)
	}

	// Fresh transaction commits forget together with the turn.
	tx2, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"memory_store"})
	txCtx2 := store.WithTurnTransaction(ctx, tx2)
	out, _, _ = call(txCtx2, "f2", fmt.Sprintf(`{"action":"forget","id":%d}`, m.ID))
	if !strings.Contains(out, "暂存遗忘") {
		t.Fatalf("expected staged forget in tx2: %q", out)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx2, store.TurnCommitPayload{Content: "forgot", StateJSON: `{}`, VarsJSON: `{}`}); err != nil {
		t.Fatalf("Commit forget: %v", err)
	}
	all, _ = st.SearchMemories(ctx, "card_forget_tx", "", 10)
	if len(all) != 0 {
		t.Fatalf("committed forget left memory: %+v", all)
	}
}

func hasMemoryContent(items []store.MemoryItem, needle string) bool {
	for _, item := range items {
		if strings.Contains(item.Content, needle) {
			return true
		}
	}
	return false
}
