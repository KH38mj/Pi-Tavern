package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func storyAuditCount(t *testing.T, st *Store, runID, action string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM turn_audit WHERE run_id=? AND action=?`, runID, action).Scan(&n); err != nil {
		t.Fatalf("audit count %s: %v", action, err)
	}
	return n
}

func assertStoryRejectedActivity(t *testing.T, st *Store, ctx context.Context, sid, runID string) {
	t.Helper()
	events := storyEvents(t, st, ctx, sid, runID)
	if len(events) != 2 || events[0].Action != activity.ActionStage || events[1].Action != activity.ActionReject || events[1].ResultClass != activity.ResultRevisionConflict {
		t.Fatalf("story events = %+v, want stage + revision-conflict reject", events)
	}
	reducer := activity.NewReducer()
	for _, ev := range events {
		if _, err := reducer.Apply(ev); err != nil {
			t.Fatalf("replay %s: %v", ev.Action, err)
		}
	}
	for _, run := range reducer.Snapshot().Runs {
		if run.RunID != runID {
			continue
		}
		if run.Committed || len(run.Stories) != 1 || run.Stories[0].State != activity.StoryRejected {
			t.Fatalf("rejected run projection = %+v", run)
		}
		return
	}
	t.Fatalf("run %s missing from projection", runID)
}

func TestStoryRejectOnRevisionConflictAtomic(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	const sid = "s_story"
	u, err := st.AppendTurn(ctx, sid, "user", "合成玩家楼", "{}")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := st.RecordUsage(ctx, sid, UsageAttempt{RunID: tx.RunID, Attempt: 1, Purpose: "main", Protocol: "chat", Status: "success"}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	_ = st.StageTurnOperation(ctx, tx, "c1", "vars_patch", map[string]any{"patch": map[string]any{"gold": 99}})
	if err := st.UpdateSessionVars(ctx, sid, `{"gold":20}`); err != nil {
		t.Fatalf("UpdateSessionVars: %v", err)
	}
	if _, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "迟到回复", StateJSON: `{}`, VarsJSON: `{"gold":99}`}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("commit err = %v, want ErrTurnConflict", err)
	}
	turns, _ := st.ListTurns(ctx, sid)
	if len(turns) != 1 || turns[0].ID != u.ID || turns[0].Content != "合成玩家楼" {
		t.Fatalf("reject altered user floor: %+v", turns)
	}
	got, _ := st.GetSession(ctx, sid)
	if got.VarsJSON != `{"gold":20}` {
		t.Fatalf("reject overwrote vars: %s", got.VarsJSON)
	}
	usage, _ := st.ListUsage(ctx, sid, 10)
	if len(usage) != 1 || usage[0].Status != "success" {
		t.Fatalf("reject changed usage ledger: %+v", usage)
	}
	txs, _ := st.ListTurnTransactions(ctx, sid, 10)
	if len(txs) != 1 || txs[0].Status != "revoked" || txs[0].RevokedAt == 0 {
		t.Fatalf("rejected tx must be revoked: %+v", txs)
	}
	if n := storyAuditCount(t, st, tx.RunID, "commit_rejected"); n != 1 {
		t.Fatalf("commit_rejected audits = %d, want 1", n)
	}
	if n := storyAuditCount(t, st, tx.RunID, "commit"); n != 0 {
		t.Fatalf("commit audits = %d, want 0", n)
	}
	assertStoryRejectedActivity(t, st, ctx, sid, tx.RunID)
}

func TestStoryRejectOnMessageReadConflictAndNoDuplicateAfterRevokeRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "reject.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	first := st
	t.Cleanup(func() { _ = first.Close() })
	const sid = "s_msg_reject"
	if _, err := st.CreateSession(ctx, sid, "card_reject", "合成", "", `{}`); err != nil {
		t.Fatal(err)
	}
	u, err := st.AppendTurn(ctx, sid, "user", "玩家楼", "{}")
	if err != nil {
		t.Fatal(err)
	}
	page := msgSelected(t, msgPages(t, st, sid, u.ID))
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Advance the page revision so the pinned read set is stale.
	msgReplace(t, st, sid, page, "op_stale", `{"x":1}`)
	stale := MessageRead{TurnID: u.ID, CandidateID: page.CandidateID, SelectionEpoch: page.SelectionEpoch, Revision: page.Revision}
	_, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "迟到回复", StateJSON: `{}`, Message: MessageCommit{Reads: []MessageRead{stale}, Initial: json.RawMessage(`{"coins":1}`)}, VarsJSON: `{}`})
	if !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("commit err = %v, want ErrTurnConflict", err)
	}
	turns, _ := st.ListTurns(ctx, sid)
	if len(turns) != 1 || turns[0].ID != u.ID {
		t.Fatalf("stale read reject altered turns: %+v", turns)
	}
	if n := storyAuditCount(t, st, tx.RunID, "commit_rejected"); n != 1 {
		t.Fatalf("commit_rejected audits = %d, want 1", n)
	}
	txs, _ := st.ListTurnTransactions(ctx, sid, 10)
	if len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("rejected tx must be revoked: %+v", txs)
	}
	assertStoryRejectedActivity(t, st, ctx, sid, tx.RunID)
	// Follow-up revocation and restart must not append another terminal event.
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "after reject"); err != nil {
		t.Fatalf("Revoke after reject: %v", err)
	}
	assertStoryRejectedActivity(t, st, ctx, sid, tx.RunID)
	if n := storyAuditCount(t, st, tx.RunID, "revoke"); n != 0 {
		t.Fatalf("revoke audits after reject = %d, want 0", n)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	assertStoryRejectedActivity(t, reopened, ctx, sid, tx.RunID)
	if n := storyAuditCount(t, reopened, tx.RunID, "recover_revoke"); n != 0 {
		t.Fatalf("restart appended recover_revoke: %d", n)
	}
	if n := storyAuditCount(t, reopened, tx.RunID, "commit_rejected"); n != 1 {
		t.Fatalf("reopen commit_rejected audits = %d, want 1", n)
	}
}

func TestStoryRejectWriteFailureRollsBackAndRetries(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	const sid = "s_story"
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateSessionVars(ctx, sid, `{"gold":20}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_reject BEFORE INSERT ON activity WHEN NEW.action='story.reject' BEGIN SELECT RAISE(ABORT,'injected reject'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "迟到回复", StateJSON: `{}`, VarsJSON: `{}`}); err == nil || errors.Is(err, ErrTurnConflict) {
		t.Fatalf("injected failure must surface as write error, got %v", err)
	}
	var status string
	if err := st.db.QueryRow(`SELECT status FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&status); err != nil || status != "staging" {
		t.Fatalf("failed reject write must roll back to staging: %q err=%v", status, err)
	}
	if n := storyAuditCount(t, st, tx.RunID, "commit_rejected"); n != 0 {
		t.Fatalf("failed reject write leaked audit: %d", n)
	}
	if events := storyEvents(t, st, ctx, sid, tx.RunID); len(events) != 1 || events[0].Action != activity.ActionStage {
		t.Fatalf("failed reject write leaked events: %+v", events)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_reject`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "迟到回复", StateJSON: `{}`, VarsJSON: `{}`}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("retry commit err = %v, want ErrTurnConflict", err)
	}
	assertStoryRejectedActivity(t, st, ctx, sid, tx.RunID)
	if n := storyAuditCount(t, st, tx.RunID, "commit_rejected"); n != 1 {
		t.Fatalf("retry commit_rejected audits = %d, want 1", n)
	}
}

func TestMessageShapeErrorKeepsStagingRetryable(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	const sid = "s_story"
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "坏初始化", StateJSON: `{}`, Message: MessageCommit{Initial: json.RawMessage(`{"a":1,"a":2}`)}, VarsJSON: `{}`}); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("shape err = %v, want ErrMessageShape", err)
	}
	var status string
	if err := st.db.QueryRow(`SELECT status FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&status); err != nil || status != "staging" {
		t.Fatalf("non-version error must keep staging: %q err=%v", status, err)
	}
	if n := storyAuditCount(t, st, tx.RunID, "commit_rejected"); n != 0 {
		t.Fatalf("shape error wrote commit_rejected: %d", n)
	}
	if events := storyEvents(t, st, ctx, sid, tx.RunID); len(events) != 1 || events[0].Action != activity.ActionStage {
		t.Fatalf("shape error changed story events: %+v", events)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "修正回复", StateJSON: `{}`, VarsJSON: `{}`}); err != nil {
		t.Fatalf("retry after shape error: %v", err)
	}
	if events := storyEvents(t, st, ctx, sid, tx.RunID); len(events) != 2 || events[1].Action != activity.ActionCommit {
		t.Fatalf("retry commit events: %+v", events)
	}
}
