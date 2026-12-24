package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestTurnTransactionStagesInvisiblyCommitsAtomicallyAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "tx_commit.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "s_tx1", "card_tx1", "事务测试", "", `{"affinity":1}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars", "memory_store"})
	if err != nil {
		t.Fatalf("BeginTurnTransaction: %v", err)
	}
	args := `{"patch":{"affinity":2}}`
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "call_vars", "update_vars", args); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "call_lore", "card_lore", `{"query":"x"}`); !errors.Is(err, ErrToolNotAllowed) {
		t.Fatalf("expected ErrToolNotAllowed, got %v", err)
	}
	if err := st.StageTurnOperation(ctx, tx, "call_vars", "vars_patch", map[string]any{"patch": map[string]any{"affinity": 2}}); err != nil {
		t.Fatalf("Stage vars: %v", err)
	}
	memPayload := StagedMemoryPayload{Category: "fact", Content: "staged fact", SourceSessionID: sess.ID, SourceTurnID: 1}
	if err := st.StageTurnOperation(ctx, tx, "call_mem", "memory_save", memPayload); err != nil {
		t.Fatalf("Stage memory: %v", err)
	}
	// Same runId+callId+args replays; different args conflict.
	rep, err := st.AuthorizeTurnToolCall(ctx, tx, "call_vars", "update_vars", args)
	if err != nil || !rep.Replayed {
		t.Fatalf("expected replay, got %+v %v", rep, err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "call_vars", "update_vars", `{"patch":{"affinity":99}}`); !errors.Is(err, ErrCallIDConflict) {
		t.Fatalf("expected ErrCallIDConflict, got %v", err)
	}
	// Nothing staged is visible before commit.
	gotSess, _ := st.GetSession(ctx, sess.ID)
	if gotSess.VarsJSON != `{"affinity":1}` {
		t.Fatalf("vars leaked before commit: %s", gotSess.VarsJSON)
	}
	mems, _ := st.SearchMemories(ctx, "card_tx1", "", 10)
	if len(mems) != 0 {
		t.Fatalf("memory leaked before commit: %+v", mems)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) != 0 {
		t.Fatalf("turn leaked before commit: %+v", turns)
	}

	if _, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "must not commit"}); !errors.Is(err, ErrTurnTransaction) {
		t.Fatalf("commit with outstanding tool: %v", err)
	}
	if err = st.CompleteTurnToolCall(ctx, tx, "call_vars", "ok", "completed"); err != nil {
		t.Fatal(err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content:      "committed reply",
		StateJSON:    `{"traces":[]}`,
		PostVarsJSON: `{"affinity":2}`,
		VarsJSON:     `{"affinity":2}`,
		VarsSource:   "agent_tool",
		VarsReason:   "turn commit",
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if saved.ID == 0 || saved.Content != "committed reply" || tx.Status != "committed" {
		t.Fatalf("unexpected commit result: %+v tx=%+v", saved, tx)
	}
	gotSess, _ = st.GetSession(ctx, sess.ID)
	if gotSess.VarsJSON != `{"affinity":2}` {
		t.Fatalf("vars not committed: %s", gotSess.VarsJSON)
	}
	mems, _ = st.SearchMemories(ctx, "card_tx1", "", 10)
	if len(mems) != 1 || mems[0].Content != "staged fact" {
		t.Fatalf("memory not committed: %+v", mems)
	}
	events, _ := st.ListVariableEvents(ctx, sess.ID, 20)
	if len(events) != 1 || events[0].Source != "agent_tool" || events[0].TurnID != saved.ID {
		t.Fatalf("unexpected var events: %+v", events)
	}
	audits, _ := st.ListTurnAudit(ctx, sess.ID, 50)
	hasDenied, hasCommit := false, false
	for _, a := range audits {
		if a.Action == "tool_denied" {
			hasDenied = true
		}
		if a.Action == "commit" {
			hasCommit = true
		}
	}
	if !hasDenied || !hasCommit {
		t.Fatalf("audit missing denied/commit: %+v", audits)
	}
}

type failingStage struct{}

func TestTurnTransactionFailureInjectionRollsBackEverything(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "tx_fail.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, _ := st.CreateSession(ctx, "s_tx2", "card_tx2", "失败注入", "", `{"hp":10}`)
	tx, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars", "memory_store"})
	_ = st.StageTurnOperation(ctx, tx, "c1", "vars_patch", map[string]any{"patch": map[string]any{"hp": 5}})
	_ = st.StageTurnOperation(ctx, tx, "c2", "memory_save", StagedMemoryPayload{
		Category: "fact", Content: "should rollback", SourceSessionID: sess.ID, Importance: 70, Confidence: 0.4,
	})
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fail_mem_insert BEFORE INSERT ON memories BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	_, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "must not persist", StateJSON: `{}`, PostVarsJSON: `{"hp":5}`, VarsJSON: `{"hp":5}`,
	})
	if err == nil {
		t.Fatalf("expected injected commit failure")
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	mems, _ := st.SearchMemories(ctx, "card_tx2", "", 10)
	events, _ := st.ListVariableEvents(ctx, sess.ID, 20)
	got, _ := st.GetSession(ctx, sess.ID)
	if len(turns) != 0 || len(mems) != 0 || len(events) != 0 || got.VarsJSON != `{"hp":10}` {
		t.Fatalf("partial commit leaked: turns=%d mems=%d events=%d vars=%s", len(turns), len(mems), len(events), got.VarsJSON)
	}
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "commit failed"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	txs, _ := st.ListTurnTransactions(ctx, sess.ID, 10)
	if len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("expected revoked transaction: %+v", txs)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "late", "update_vars", `{}`); !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("expected ErrTurnRevoked after revoke, got %v", err)
	}
}

func TestTurnTransactionVersionConflictPreservesOldFacts(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "tx_conflict.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, _ := st.CreateSession(ctx, "s_tx3", "card_tx3", "冲突", "", `{"gold":10}`)
	tx, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars"})
	_ = st.StageTurnOperation(ctx, tx, "c1", "vars_patch", map[string]any{"patch": map[string]any{"gold": 99}})
	// Another path advances the session revision while the turn is in flight.
	if err := st.UpdateSessionVars(ctx, sess.ID, `{"gold":20}`); err != nil {
		t.Fatalf("UpdateSessionVars: %v", err)
	}
	_, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "stale", StateJSON: `{}`, VarsJSON: `{"gold":99}`})
	if !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("expected ErrTurnConflict, got %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	if got.VarsJSON != `{"gold":20}` {
		t.Fatalf("conflict commit overwrote newer vars: %s", got.VarsJSON)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) != 0 {
		t.Fatalf("conflict commit appended turn: %+v", turns)
	}
	audits, _ := st.ListTurnAudit(ctx, sess.ID, 50)
	found := false
	for _, a := range audits {
		if a.Action == "commit_rejected" && a.Detail == "version conflict" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing commit_rejected audit: %+v", audits)
	}
}

func TestTurnTransactionEphemeralNeverTouchesDisk(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "tx_eph.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateEphemeralSession(ctx, "tmp_tx", ScratchCardID, ScratchActiveName, "无痕事务", "", `{"mood":"calm"}`, ""); err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	tx, err := st.BeginTurnTransaction(ctx, "tmp_tx", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "e1", "update_vars", `{"patch":{"mood":"happy"}}`); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	_ = st.StageTurnOperation(ctx, tx, "e1", "vars_patch", map[string]any{"patch": map[string]any{"mood": "happy"}})
	got, _ := st.GetSession(ctx, "tmp_tx")
	if got.VarsJSON != `{"mood":"calm"}` {
		t.Fatalf("ephemeral vars leaked before commit: %s", got.VarsJSON)
	}
	if err = st.CompleteTurnToolCall(ctx, tx, "e1", "ok", "completed"); err != nil {
		t.Fatal(err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "temp reply", StateJSON: `{}`, VarsJSON: `{"mood":"happy"}`})
	if err != nil {
		t.Fatalf("ephemeral commit: %v", err)
	}
	got, _ = st.GetSession(ctx, "tmp_tx")
	if got.VarsJSON != `{"mood":"happy"}` || saved.ID == 0 {
		t.Fatalf("ephemeral commit failed: %+v %+v", got, saved)
	}
	var turns, events int
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE session_id='tmp_tx'`).Scan(&turns)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id='tmp_tx'`).Scan(&events)
	if turns != 0 || events != 0 {
		t.Fatalf("ephemeral wrote disk tables: turns=%d events=%d", turns, events)
	}
	audits, _ := st.ListTurnAudit(ctx, "tmp_tx", 50)
	raw, _ := json.Marshal(audits)
	if len(audits) == 0 || len(raw) == 0 {
		t.Fatalf("ephemeral audit missing")
	}
}
