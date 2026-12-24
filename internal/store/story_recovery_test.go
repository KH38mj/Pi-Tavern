package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func TestStoryActivityRecoveryAtomic(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "story.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const sid = "s_recovery"
	if _, err = st.CreateSession(ctx, sid, "c_test", "fixture", "", "{}"); err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", []string{"card_lore"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.AuthorizeTurnToolCall(ctx, tx, "tool1", "card_lore", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec(`CREATE TRIGGER fail_recovery BEFORE INSERT ON activity WHEN NEW.action='story.revoke' BEGIN SELECT RAISE(ABORT,'injected');END;`); err != nil {
		t.Fatal(err)
	}
	if again, e := Open(path); e == nil {
		again.Close()
		t.Fatal("partial recovery accepted")
	}
	assert := func(wantTx, wantTool string, wantAudit int) {
		t.Helper()
		var status, tool string
		var n int
		if err := st.db.QueryRow(`SELECT t.status,c.status,(SELECT count(*) FROM turn_audit WHERE run_id=t.run_id AND action='recover_revoke') FROM turn_transactions t JOIN turn_tool_calls c USING(run_id) WHERE run_id=?`, tx.RunID).Scan(&status, &tool, &n); err != nil {
			t.Fatal(err)
		}
		if status != wantTx || tool != wantTool || n != wantAudit {
			t.Fatalf("recovery: %s %s %d", status, tool, n)
		}
	}
	assert("staging", "running", 0)
	if _, err = st.db.Exec(`DROP TRIGGER fail_recovery`); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		assert("revoked", "interrupted", 1)
		events := storyEvents(t, st, ctx, sid, tx.RunID)
		mustReplay(t, events)
		if len(events) != 5 || events[0].Action != activity.ActionStage || events[1].Action != activity.ActionAuthorize || events[2].Action != activity.ActionStart || events[3].Action != activity.ActionCancel || events[3].ResultClass != activity.ResultAborted || events[3].CallID != events[1].CallID || events[4].Action != activity.ActionRevoke || events[1].CallID == "" || events[1].CallID != events[2].CallID {
			t.Fatalf("recovery events: %+v", events)
		}
		if err = st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoryActivityMissingLogRejectsBegin(t *testing.T) {
	st, ctx := newStoryActivityStore(t)
	if _, err := st.db.Exec(`DROP TABLE activity`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurnTransaction(ctx, "s_story", "send", nil); err == nil {
		t.Fatal("staged without activity log")
	}
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM turn_transactions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("staged rows %d: %v", n, err)
	}
}
