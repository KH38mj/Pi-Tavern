package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPiEntryToolStagingFailureAndConflict(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "pi_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "Pi事务验收卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "picard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1",
		APIKey: "fixture-only", DefaultModel: "mock-pi", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	newSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "Pi入口", "你好", `{"credits":100}`)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "Pi 事务测试", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		return s
	}

	var notifications []string
	observe := func(ev StreamEvent) {
		if ev.Type == "vars_updated" {
			notifications = append(notifications, ev.VarsJSON)
		}
	}
	mode := "fail"
	var currentSessionID string
	fake := pirpc.NewFakeRuntime()
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		if req.Handlers.OnUpdateVars == nil || req.Handlers.OnMemoryStore == nil {
			t.Fatalf("Pi turn missing tavern tool handlers")
		}
		patch := map[string]any{"credits": 50}
		content := "pi must not leak"
		if mode == "success" {
			patch["credits"] = 880
			content = "pi remembered truth"
		}
		if _, err := req.Handlers.OnUpdateVars(patch); err != nil {
			t.Fatalf("OnUpdateVars: %v", err)
		}
		if _, err := req.Handlers.OnMemoryStore("save", "", "fact", content, 0); err != nil {
			t.Fatalf("OnMemoryStore: %v", err)
		}
		if mode == "conflict" {
			if err := st.UpdateSessionVars(ctx, currentSessionID, `{"credits":777}`); err != nil {
				t.Fatalf("external UpdateSessionVars: %v", err)
			}
			return pirpc.TurnResult{FinalText: "冲突回合不应提交。", ActiveModel: "mock-pi"}, nil
		}
		if mode == "fail" {
			return pirpc.TurnResult{FinalText: "不应泄漏的半截回复"}, errors.New("pi failed after staging")
		}
		return pirpc.TurnResult{FinalText: "Pi 正式提交。", ActiveModel: "mock-pi"}, nil
	}
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)

	// 1) Pi runtime fails after tools staged: transaction revoked, no leaked facts.
	mode = "fail"
	failSess := newSession("s_pi_fail")
	currentSessionID = failSess.ID
	if err := eng.RunTurn(ctx, failSess.ID, "", false, observe); err == nil {
		t.Fatalf("expected Pi failure")
	}
	got, _ := st.GetSession(ctx, failSess.ID)
	mems, _ := st.SearchMemories(ctx, summaries[0].ID, "", 10)
	turns, _ := st.ListTurns(ctx, failSess.ID)
	txs, _ := st.ListTurnTransactions(ctx, failSess.ID, 10)
	if got.VarsJSON != `{"credits":100}` || len(mems) != 0 || len(turns) != 2 || len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("Pi failure leaked: vars=%s mems=%d turns=%d txs=%+v", got.VarsJSON, len(mems), len(turns), txs)
	}

	// 2) External vars update after Pi tool staging -> commit conflict, external fact wins.
	mode = "conflict"
	conflictSess := newSession("s_pi_conflict")
	currentSessionID = conflictSess.ID
	err = eng.RunTurn(ctx, conflictSess.ID, "", false, observe)
	if !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("expected ErrTurnConflict, got %v", err)
	}
	got, _ = st.GetSession(ctx, conflictSess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 10)
	turns, _ = st.ListTurns(ctx, conflictSess.ID)
	txs, _ = st.ListTurnTransactions(ctx, conflictSess.ID, 10)
	if got.VarsJSON != `{"credits":777}` || len(mems) != 0 || len(turns) != 2 || len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("Pi conflict mismatch: vars=%s mems=%d turns=%d txs=%+v", got.VarsJSON, len(mems), len(turns), txs)
	}

	// 3) Success commits vars, memory and assistant turn together.
	mode = "success"
	okSess := newSession("s_pi_ok")
	currentSessionID = okSess.ID
	var text strings.Builder
	if err := eng.RunTurn(ctx, okSess.ID, "", false, func(ev StreamEvent) {
		observe(ev)
		if ev.Type == "delta" {
			text.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("Pi success RunTurn: %v", err)
	}
	if !strings.Contains(text.String(), "Pi 正式提交") {
		t.Fatalf("unexpected Pi final text: %q", text.String())
	}
	if len(notifications) != 1 || notifications[0] != `{"credits":880}` {
		t.Fatalf("expected one committed panel update; got %v", notifications)
	}
	got, _ = st.GetSession(ctx, okSess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 10)
	turns, _ = st.ListTurns(ctx, okSess.ID)
	txs, _ = st.ListTurnTransactions(ctx, okSess.ID, 10)
	if !strings.Contains(got.VarsJSON, "880") || len(mems) != 1 || !strings.Contains(mems[0].Content, "pi remembered truth") || len(turns) != 3 || len(txs) != 1 || txs[0].Status != "committed" {
		t.Fatalf("Pi success mismatch: vars=%s mems=%+v turns=%d txs=%+v", got.VarsJSON, mems, len(turns), txs)
	}
}

func TestCancelledTurnStaleHandlerCannotWriteIntoNextTurn(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "pi_cancel_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "取消隔离卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "cancelcard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1",
		APIKey: "fixture-only", DefaultModel: "mock-pi", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, _ := st.CreateSession(ctx, "s_cancel_tx", summaries[0].ID, "取消隔离", "", `{"credits":100}`)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "A 回合", "")

	mode := "A"
	staged := make(chan struct{})
	var staleHandler func(map[string]any) (string, error)
	fake := pirpc.NewFakeRuntime()
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		if mode == "A" {
			staleHandler = req.Handlers.OnUpdateVars
			if _, err := req.Handlers.OnUpdateVars(map[string]any{"credits": 1}); err != nil {
				t.Fatalf("A OnUpdateVars: %v", err)
			}
			close(staged)
			<-turnCtx.Done()
			return pirpc.TurnResult{FinalText: "A 不应提交"}, turnCtx.Err()
		}
		// B starts after A was revoked. Invoke A's captured handler while B is staging.
		if _, err := req.Handlers.OnUpdateVars(map[string]any{"credits": 42}); err != nil {
			t.Fatalf("B OnUpdateVars: %v", err)
		}
		if staleHandler != nil {
			if out, err := staleHandler(map[string]any{"credits": 999}); err == nil && !strings.Contains(out, "被拒绝") && !strings.Contains(out, "取消") {
				t.Fatalf("stale A handler unexpectedly accepted during B: %q", out)
			}
		}
		return pirpc.TurnResult{FinalText: "B 正常提交", ActiveModel: "mock-pi"}, nil
	}
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)

	actx, cancelA := context.WithCancel(ctx)
	doneA := make(chan error, 1)
	go func() {
		doneA <- eng.RunTurn(actx, sess.ID, "", false, func(StreamEvent) {})
	}()
	<-staged
	if txs, _ := st.ListTurnTransactions(ctx, sess.ID, 10); len(txs) != 1 || txs[0].Status != "staging" {
		t.Fatalf("expected A staging tx before cancel: %+v", txs)
	}
	cancelA()
	if err := <-doneA; err == nil {
		t.Fatalf("expected A cancellation error")
	}
	mode = "B"
	var gotText string
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			gotText += ev.Delta
		}
	}); err != nil {
		t.Fatalf("B RunTurn: %v", err)
	}
	if !strings.Contains(gotText, "B 正常提交") {
		t.Fatalf("B text mismatch: %q", gotText)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	if !strings.Contains(got.VarsJSON, "42") || strings.Contains(got.VarsJSON, "999") || strings.Contains(got.VarsJSON, `"credits":1`) {
		t.Fatalf("cancel/late A polluted B vars: %s", got.VarsJSON)
	}
	txs, _ := st.ListTurnTransactions(ctx, sess.ID, 10)
	statuses := map[string]int{}
	for _, tx := range txs {
		statuses[tx.Status]++
	}
	if statuses["revoked"] != 1 || statuses["committed"] != 1 {
		t.Fatalf("expected one revoked A and one committed B tx: %+v", txs)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) != 2 || turns[len(turns)-1].Role != "assistant" || turns[len(turns)-1].Content != "B 正常提交" {
		t.Fatalf("unexpected turns after cancel then B: %+v", turns)
	}
}
