package store

import (
	"context"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func newStoryActivityStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.db.Exec(activitySchema); err != nil {
		t.Fatalf("install activitySchema: %v", err)
	}
	if _, err := st.CreateSession(ctx, "s_story", "card_story", "合成故事", "", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return st, ctx
}

func storyEvents(t *testing.T, st *Store, ctx context.Context, sid, runID string) []activity.Event {
	t.Helper()
	evs, err := st.ListActivity(ctx, sid, runID, 0, 20)
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	return evs
}

func selectedCandidate(t *testing.T, st *Store, ctx context.Context, sid string, turnID int64, slot int) string {
	t.Helper()
	var candidate string
	if err := st.db.QueryRowContext(ctx, `SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?`, sid, turnID, slot).Scan(&candidate); err != nil {
		t.Fatalf("selected candidate: %v", err)
	}
	return candidate
}

func TestStoryActivityStageCommitBindsRealTurnAndSelectedCandidate(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	tx, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	events := storyEvents(t, st, ctx, "s_story", tx.RunID)
	if len(events) != 1 || events[0].Action != activity.ActionStage || events[0].ResultClass != activity.ResultStaging || events[0].TurnID != 0 || events[0].CandidateID != "" {
		t.Fatalf("begin must stage without target: %+v", events)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "合成回复", StateJSON: "{}", VarsJSON: "{}"})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	events = storyEvents(t, st, ctx, "s_story", tx.RunID)
	if len(events) != 2 || events[1].Action != activity.ActionCommit || events[1].ResultClass != activity.ResultCommitted {
		t.Fatalf("commit event missing: %+v", events)
	}
	wantCandidate := selectedCandidate(t, st, ctx, "s_story", saved.ID, 0)
	commit := events[1]
	if commit.TurnID != saved.ID || commit.CandidateID != wantCandidate {
		t.Fatalf("commit identity = %d/%q, want %d/%q", commit.TurnID, commit.CandidateID, saved.ID, wantCandidate)
	}
	reducer := activity.NewReducer()
	for _, ev := range events {
		if _, err := reducer.Apply(ev); err != nil {
			t.Fatalf("replay event %s: %v", ev.Action, err)
		}
	}

	// Regenerate appends a swipe candidate; commit must bind slot 1's candidate.
	tx2, err := st.BeginTurnTransaction(ctx, "s_story", "regenerate", nil)
	if err != nil {
		t.Fatalf("Begin regenerate: %v", err)
	}
	saved2, err := st.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "重生成回复", StateJSON: "{}", Regenerate: true, VarsJSON: "{}"})
	if err != nil {
		t.Fatalf("Commit regenerate: %v", err)
	}
	events2 := storyEvents(t, st, ctx, "s_story", tx2.RunID)
	if len(events2) != 2 || events2[1].Action != activity.ActionCommit || saved2.ID != saved.ID {
		t.Fatalf("regenerate commit event mismatch: %+v saved=%+v", events2, saved2)
	}
	if want := selectedCandidate(t, st, ctx, "s_story", saved.ID, 1); events2[1].TurnID != saved.ID || events2[1].CandidateID != want {
		t.Fatalf("regenerate commit identity = %d/%q, want %d/%q", events2[1].TurnID, events2[1].CandidateID, saved.ID, want)
	}
}

func TestStoryActivityRollbackInjectionOnBeginAndCommit(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	if _, err := st.db.Exec(`CREATE TRIGGER inject_fail_stage BEFORE INSERT ON activity WHEN NEW.action='story.stage' BEGIN SELECT RAISE(ABORT,'injected stage'); END`); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if _, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil); err == nil {
		t.Fatal("Begin must fail when story.stage insert fails")
	}
	var rows int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM turn_transactions WHERE session_id='s_story'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("failed Begin leaked transaction rows: %d err=%v", rows, err)
	}
	if _, err := st.db.Exec(`DROP TRIGGER inject_fail_stage`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	tx, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER inject_fail_commit BEFORE INSERT ON activity WHEN NEW.action='story.commit' BEGIN SELECT RAISE(ABORT,'injected commit'); END`); err != nil {
		t.Fatalf("commit trigger: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "合成回复", StateJSON: "{}", VarsJSON: "{}"}); err == nil {
		t.Fatal("Commit must fail when story.commit insert fails")
	}
	turns, err := st.ListTurns(ctx, "s_story")
	if err != nil || len(turns) != 0 {
		t.Fatalf("failed commit leaked turns: %+v err=%v", turns, err)
	}
	if events := storyEvents(t, st, ctx, "s_story", tx.RunID); len(events) != 1 || events[0].Action != activity.ActionStage {
		t.Fatalf("failed commit must leave only stage: %+v", events)
	}
	var status string
	if err := st.db.QueryRow(`SELECT status FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&status); err != nil || status != "staging" {
		t.Fatalf("failed commit changed status: %q err=%v", status, err)
	}
	if _, err := st.db.Exec(`DROP TRIGGER inject_fail_commit`); err != nil {
		t.Fatalf("drop commit trigger: %v", err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "合成回复", StateJSON: "{}", VarsJSON: "{}"})
	if err != nil {
		t.Fatalf("retry Commit: %v", err)
	}
	if events := storyEvents(t, st, ctx, "s_story", tx.RunID); len(events) != 2 || events[1].TurnID != saved.ID {
		t.Fatalf("retry commit events mismatch: %+v", events)
	}
}

func TestStoryActivityRevokeIdempotentReplayAndEphemeral(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	uncommitted, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil)
	if err != nil {
		t.Fatalf("Begin uncommitted: %v", err)
	}
	if err := st.RevokeTurnTransaction(ctx, uncommitted.RunID, "合成取消"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if err := st.RevokeTurnTransaction(ctx, uncommitted.RunID, "合成取消"); err != nil {
		t.Fatalf("repeat Revoke: %v", err)
	}
	events := storyEvents(t, st, ctx, "s_story", uncommitted.RunID)
	if len(events) != 2 || events[1].Action != activity.ActionRevoke || events[1].ResultClass != activity.ResultRevoked || events[1].TurnID != 0 || events[1].CandidateID != "" {
		t.Fatalf("revoke events mismatch: %+v", events)
	}
	reducer := activity.NewReducer()
	for _, ev := range events {
		if _, err := reducer.Apply(ev); err != nil {
			t.Fatalf("replay %s: %v", ev.Action, err)
		}
	}
	if _, err := st.CommitTurnTransaction(ctx, uncommitted, TurnCommitPayload{Content: "x", StateJSON: "{}", VarsJSON: "{}"}); err != ErrTurnRevoked {
		t.Fatalf("commit after revoke: want ErrTurnRevoked, got %v", err)
	}

	// Startup recovery helper appends revoke once and skips legacy runs without stage.
	staged, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil)
	if err != nil {
		t.Fatalf("Begin recovery: %v", err)
	}
	for i := 0; i < 2; i++ {
		dbtx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		if err := appendStoryRevoke(ctx, dbtx, "s_story", staged.RunID); err != nil {
			_ = dbtx.Rollback()
			t.Fatalf("appendStoryRevoke: %v", err)
		}
		if err := dbtx.Commit(); err != nil {
			t.Fatalf("commit recovery: %v", err)
		}
	}
	if events := storyEvents(t, st, ctx, "s_story", staged.RunID); len(events) != 2 || events[1].Action != activity.ActionRevoke {
		t.Fatalf("recovery revoke must be appended once: %+v", events)
	}
	dbtx, _ := st.db.BeginTx(ctx, nil)
	if err := appendStoryRevoke(ctx, dbtx, "s_story", "run_legacy_no_stage"); err != nil {
		_ = dbtx.Rollback()
		t.Fatalf("legacy appendStoryRevoke: %v", err)
	}
	_ = dbtx.Commit()
	if legacy := storyEvents(t, st, ctx, "s_story", "run_legacy_no_stage"); len(legacy) != 0 {
		t.Fatalf("legacy run without stage must stay untouched: %+v", legacy)
	}

	// Ephemeral sessions never persist activity rows.
	if _, err := st.CreateEphemeralSession(ctx, "tmp_story", "card_story", "合成卡", "无痕", "", "{}", ""); err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	ephTx, err := st.BeginTurnTransaction(ctx, "tmp_story", "send", nil)
	if err != nil {
		t.Fatalf("ephemeral Begin: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, ephTx, TurnCommitPayload{Content: "无痕回复", StateJSON: "{}", VarsJSON: "{}"}); err != nil {
		t.Fatalf("ephemeral Commit: %v", err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity WHERE session_id IN ('s_story') AND run_id=?`, ephTx.RunID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ephemeral activity persisted: %d err=%v", count, err)
	}
}
