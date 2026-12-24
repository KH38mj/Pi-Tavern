package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// Host-staged world commands never carry TurnID/CandidateID; the turn commit
// binds them to the new assistant floor and its fresh candidate.
func worldTurnCommand(sid, trigger, rule, subject string, amount int64) world.Command {
	return world.Command{
		OperationID: NewWorldOperation(sid),
		TriggerID:   trigger,
		Rule:        rule,
		Subject:     subject,
		Amount:      amount,
	}
}

func worldTurnEvents(t *testing.T, db *Store, sid string) []world.Event {
	t.Helper()
	if IsEphemeralSession(sid) {
		db.ephMu.RLock()
		defer db.ephMu.RUnlock()
		entry := db.ephSessions[sid]
		if entry == nil {
			return nil
		}
		return append([]world.Event(nil), entry.world.events...)
	}
	return loadWorld(t, context.Background(), db, sid, 0)
}

func assertWorldTurnUnwritten(t *testing.T, db *Store, sid string, wantTurns int, wantVars string, want WorldView) {
	t.Helper()
	ctx := context.Background()
	turns, err := db.ListTurns(ctx, sid)
	if err != nil || len(turns) != wantTurns {
		t.Fatalf("turns changed after rejected commit: len=%d want=%d err=%v", len(turns), wantTurns, err)
	}
	sess, err := db.GetSession(ctx, sid)
	if err != nil || sess.VarsJSON != wantVars {
		t.Fatalf("vars changed after rejected commit: %+v want=%s err=%v", sess, wantVars, err)
	}
	varEvents, err := db.ListVariableEvents(ctx, sid, 20)
	if err != nil || len(varEvents) != 0 {
		t.Fatalf("variable events written by rejected commit: %+v err=%v", varEvents, err)
	}
	now := worldRead(t, db, sid)
	if now.WorldAnchor != want.WorldAnchor || now.Minute != want.Minute || len(now.Jobs) != len(want.Jobs) || len(now.Items) != len(want.Items) {
		t.Fatalf("world changed after rejected commit: got %+v want %+v", now, want)
	}
	journal := worldTurnEvents(t, db, sid)
	if int64(len(journal)) != want.Version {
		t.Fatalf("event count %d after rejected commit, want %d", len(journal), want.Version)
	}
	if IsEphemeralSession(sid) {
		var disk int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM turns WHERE session_id=?`, sid).Scan(&disk); err != nil || disk != 0 {
			t.Fatalf("ephemeral turn persisted: %d err=%v", disk, err)
		}
		if disk := len(loadWorld(t, ctx, db, sid, 0)); disk != 0 {
			t.Fatalf("ephemeral world events persisted: %d", disk)
		}
	}
}

func TestWorldTurnCommitStagesTwoCommandsFormalAndEphemeral(t *testing.T) {
	for _, sid := range []string{"world_turn_formal", "tmp_world_turn"} {
		t.Run(sid, func(t *testing.T) {
			ctx := context.Background()
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			base := worldFixture(t, db, sid)
			if base.TurnID == 0 || base.CandidateID == "" || base.Head != "" || base.Version != 0 {
				t.Fatalf("unexpected fixture view: %+v", base)
			}
			tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
			if err != nil {
				t.Fatal(err)
			}
			leave := worldTurnCommand(sid, "leave", world.LeaveLetter, "mail", 0)
			advance := worldTurnCommand(sid, "advance", world.AdvanceClock, "", 1440)
			saved, err := db.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
				Content: "我把信留在店里，过了一夜。", StateJSON: "{}", VarsJSON: `{"coins":7}`,
				WorldCommands: []world.Command{leave, advance},
			})
			if err != nil {
				t.Fatalf("commit staged world commands: %v", err)
			}
			if saved.ID <= base.TurnID {
				t.Fatalf("expected new assistant floor after %d, got %d", base.TurnID, saved.ID)
			}
			view := worldRead(t, db, sid)
			if view.TurnID != saved.ID || view.CandidateID == base.CandidateID || view.Version != 2 || view.Minute != 1440 || view.Head == "" {
				t.Fatalf("unexpected world after commit: %+v", view)
			}
			job, ok := view.Jobs["mail"]
			if !ok || job.Status != "pending" || job.DueAt != 2880 {
				t.Fatalf("letter must stay pending until 2880: %+v", view.Jobs)
			}
			events := worldTurnEvents(t, db, sid)
			if len(events) != 2 || events[0].Parent != base.Head || events[1].Parent != events[0].ID {
				t.Fatalf("unexpected event chain: %+v", events)
			}
			for i, want := range []world.Command{leave, advance} {
				if got := events[i].Command; got.OperationID != want.OperationID || got.TurnID != saved.ID || got.CandidateID != view.CandidateID {
					t.Fatalf("event %d not bound to new floor/candidate: %+v", i, events[i])
				}
			}
			sess, err := db.GetSession(ctx, sid)
			if err != nil || sess.VarsJSON != `{"coins":7}` {
				t.Fatalf("vars not committed with turn: %+v err=%v", sess, err)
			}
			// The independent player command entry must continue from the committed head.
			view = worldApply(t, db, view, world.AdvanceClock, "", 1440)
			if view.Minute != 2880 || view.Version != 3 || view.Jobs["mail"].Status != "settled" {
				t.Fatalf("continuation after commit wrong: %+v", view)
			}
			if IsEphemeralSession(sid) {
				var disk int
				if err := db.db.QueryRow(`SELECT COUNT(*) FROM turns WHERE session_id=?`, sid).Scan(&disk); err != nil || disk != 0 {
					t.Fatalf("ephemeral turn persisted: %d err=%v", disk, err)
				}
				if disk := len(loadWorld(t, ctx, db, sid, 0)); disk != 0 {
					t.Fatalf("ephemeral world events persisted: %d", disk)
				}
			}
		})
	}
}

func TestWorldTurnRegenerateInheritsParentHeadAndSwipesIsolate(t *testing.T) {
	for _, sid := range []string{"world_regen_formal", "tmp_world_regen"} {
		t.Run(sid, func(t *testing.T) {
			ctx := context.Background()
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			fixture := worldFixture(t, db, sid)
			parent := worldApply(t, db, fixture, world.ChangeItem, "coin", 5)
			if parent.Items["coin"] != 5 || parent.Version != 1 || parent.Minute != 0 {
				t.Fatalf("parent floor not ready: %+v", parent)
			}
			tx1, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
			if err != nil {
				t.Fatal(err)
			}
			leave := worldTurnCommand(sid, "leave", world.LeaveLetter, "mail", 0)
			first, err := db.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "first", StateJSON: "{}", WorldCommands: []world.Command{leave}})
			if err != nil {
				t.Fatalf("commit first candidate: %v", err)
			}
			viewA := worldRead(t, db, sid)
			if viewA.TurnID != first.ID || viewA.Minute != 0 || viewA.Items["coin"] != 5 || viewA.Jobs["mail"].Status != "pending" || viewA.Version != 2 {
				t.Fatalf("unexpected branch A view: %+v", viewA)
			}
			eventsA := worldTurnEvents(t, db, sid)
			if len(eventsA) != 2 || eventsA[1].Parent != parent.Head || eventsA[1].Command.TurnID != first.ID || eventsA[1].Command.CandidateID != viewA.CandidateID {
				t.Fatalf("branch A event chain wrong: %+v", eventsA)
			}
			tx2, err := db.BeginTurnTransaction(ctx, sid, "regenerate", nil)
			if err != nil {
				t.Fatal(err)
			}
			add := worldTurnCommand(sid, "coin", world.ChangeItem, "coin", 2)
			second, err := db.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "second", StateJSON: "{}", Regenerate: true, WorldCommands: []world.Command{add}})
			if err != nil {
				t.Fatalf("commit regenerate with world commands: %v", err)
			}
			if second.ID != first.ID {
				t.Fatalf("regenerate must reuse floor %d, got %d", first.ID, second.ID)
			}
			viewB := worldRead(t, db, sid)
			if viewB.TurnID != first.ID || viewB.CandidateID == viewA.CandidateID || viewB.Version != 3 || viewB.Minute != 0 || viewB.Items["coin"] != 7 || len(viewB.Jobs) != 0 {
				t.Fatalf("regenerated candidate did not inherit parent floor head: %+v", viewB)
			}
			eventsB := worldTurnEvents(t, db, sid)
			if len(eventsB) != 3 {
				t.Fatalf("expected three events, got %+v", eventsB)
			}
			born := eventsB[2]
			if born.Parent != parent.Head || born.Parent == viewA.Head || born.Command.TurnID != first.ID || born.Command.CandidateID != viewB.CandidateID {
				t.Fatalf("new candidate branched from wrong head: %+v parent=%q branchA=%q", born, parent.Head, viewA.Head)
			}
			if _, err := db.SwitchTurnSwipe(ctx, first.ID, 0); err != nil {
				t.Fatalf("switch to A: %v", err)
			}
			backA := worldRead(t, db, sid)
			if backA.Head != viewA.Head || backA.CandidateID != viewA.CandidateID || backA.Items["coin"] != 5 || backA.Jobs["mail"].Status != "pending" || backA.SelectionEpoch <= viewB.SelectionEpoch {
				t.Fatalf("A after B wrong: %+v", backA)
			}
			if _, err := db.SwitchTurnSwipe(ctx, first.ID, 1); err != nil {
				t.Fatalf("switch to B: %v", err)
			}
			backB := worldRead(t, db, sid)
			if backB.Head != viewB.Head || backB.CandidateID != viewB.CandidateID || backB.Items["coin"] != 7 || len(backB.Jobs) != 0 {
				t.Fatalf("B after A wrong: %+v", backB)
			}
			if _, err := db.SwitchTurnSwipe(ctx, first.ID, 0); err != nil {
				t.Fatalf("switch A->B->A: %v", err)
			}
			finalA := worldRead(t, db, sid)
			if finalA.Head != viewA.Head || finalA.CandidateID != viewA.CandidateID || finalA.Items["coin"] != 5 || finalA.Jobs["mail"].Status != "pending" {
				t.Fatalf("final A after A->B->A wrong: %+v", finalA)
			}
		})
	}
}

func TestWorldTurnCommitLateConflictWritesNothing(t *testing.T) {
	for _, sid := range []string{"world_conflict_formal", "tmp_world_conflict"} {
		t.Run(sid, func(t *testing.T) {
			ctx := context.Background()
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			base := worldFixture(t, db, sid)
			tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
			if err != nil {
				t.Fatal(err)
			}
			// Another path advances the world and the session revision while the turn is in flight.
			moved := worldApply(t, db, base, world.AdvanceClock, "", 10)
			late := worldTurnCommand(sid, "late", world.LeaveLetter, "mail", 0)
			_, err = db.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
				Content: "late reply", StateJSON: "{}", VarsJSON: `{"hp":99}`,
				WorldCommands: []world.Command{late},
			})
			if !errors.Is(err, ErrTurnConflict) {
				t.Fatalf("expected ErrTurnConflict, got %v", err)
			}
			assertWorldTurnUnwritten(t, db, sid, 1, "{}", moved)
		})
	}
}

func TestWorldTurnCommitRejectsIllegalCommandWithoutPartialWrites(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		build func(sid string) world.Command
	}{
		{"negative-advance", func(sid string) world.Command {
			return worldTurnCommand(sid, "bad", world.AdvanceClock, "", -5)
		}},
		{"duplicate-letter", func(sid string) world.Command {
			return worldTurnCommand(sid, "dup", world.LeaveLetter, "mail", 0)
		}},
		{"foreign-operation", func(sid string) world.Command {
			c := worldTurnCommand(sid, "foreign", world.AdvanceClock, "", 5)
			c.OperationID = NewWorldOperation("elsewhere")
			return c
		}},
	}
	for _, tc := range cases {
		for _, sid := range []string{"world_bad_formal", "tmp_world_bad"} {
			t.Run(tc.name+"/"+sid, func(t *testing.T) {
				db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
				base := worldFixture(t, db, sid)
				tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
				if err != nil {
					t.Fatal(err)
				}
				leave := worldTurnCommand(sid, "leave", world.LeaveLetter, "mail", 0)
				_, err = db.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
					Content: "must not commit", StateJSON: "{}", VarsJSON: `{"hp":99}`,
					WorldCommands: []world.Command{leave, tc.build(sid)},
				})
				if err == nil {
					t.Fatal("expected illegal second world command to reject commit")
				}
				assertWorldTurnUnwritten(t, db, sid, 1, "{}", base)
			})
		}
	}
}

func TestWorldTurnCommitSQLFailureRollsBackEverything(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "world_fault.db"))
	sid := "world_fault"
	base := worldFixture(t, db, sid)
	tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	leave := worldTurnCommand(sid, "leave", world.LeaveLetter, "mail", 0)
	advance := worldTurnCommand(sid, "advance", world.AdvanceClock, "", 60)
	trigger := fmt.Sprintf(`CREATE TRIGGER fail_world_turn BEFORE INSERT ON world_event WHEN NEW.operation_id='%s' BEGIN SELECT RAISE(ABORT,'injected world failure'); END;`, advance.OperationID)
	if _, err := db.db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	_, err = db.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "must rollback", StateJSON: "{}", VarsJSON: `{"hp":5}`,
		WorldCommands: []world.Command{leave, advance},
	})
	if err == nil {
		t.Fatal("expected injected world event failure")
	}
	assertWorldTurnUnwritten(t, db, sid, 1, "{}", base)
	var receipts int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM world_receipt WHERE session_id=?`, sid).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("world receipts survived rollback: %d err=%v", receipts, err)
	}
	if err := db.RevokeTurnTransaction(ctx, tx.RunID, "commit failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`DROP TRIGGER fail_world_turn`); err != nil {
		t.Fatal(err)
	}
	tx2, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	recovered := worldTurnCommand(sid, "recovered", world.LeaveLetter, "mail", 0)
	if _, err := db.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "recovered", StateJSON: "{}", WorldCommands: []world.Command{recovered}}); err != nil {
		t.Fatalf("commit after rollback: %v", err)
	}
	if view := worldRead(t, db, sid); view.Version != 1 || view.Minute != 0 || view.Jobs["mail"].Status != "pending" {
		t.Fatalf("recovered view wrong: %+v", view)
	}
}

func TestWorldTurnRejectsReboundAndStaleCommands(t *testing.T) {
	for _, sid := range []string{"normal", "tmp_staged"} {
		t.Run(sid, func(t *testing.T) {
			ctx := context.Background()
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			base := worldFixture(t, db, sid)
			cmd := worldTurnCommand(sid, "clock", world.AdvanceClock, "", 1)
			for _, bad := range []string{"claimed target", "repeat operation", "cancelled", "stale revision"} {
				tx, err := db.BeginTurnTransaction(ctx, sid, "regenerate", nil)
				if err != nil {
					t.Fatal(err)
				}
				p := TurnCommitPayload{Regenerate: true, Content: "wrong", VarsJSON: `{"bad":1}`, WorldCommands: []world.Command{cmd}}
				use := ctx
				switch bad {
				case "claimed target":
					p.WorldCommands[0].CandidateID = base.CandidateID
				case "repeat operation":
					p.WorldCommands = append(p.WorldCommands, cmd)
				case "cancelled":
					var cancel context.CancelFunc
					use, cancel = context.WithCancel(ctx)
					cancel()
				case "stale revision":
					base = worldApply(t, db, base, world.AdvanceClock, "", 10)
					tx.BaseRevision = base.Revision
				}
				if _, err = db.CommitTurnTransaction(use, tx, p); err == nil {
					t.Fatalf("accepted %s", bad)
				}
				assertWorldTurnUnwritten(t, db, sid, 1, "{}", base)
				if err = db.RevokeTurnTransaction(ctx, tx.RunID, "test"); err != nil && !errors.Is(err, ErrTurnRevoked) {
					t.Fatal(err)
				}
			}
		})
	}
}

// An intervening floor must never become visible without invalidating the
// pending generation's parent revision, even if the revision update fails.
func TestWorldTurnAppendRevisionFailure(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
	base := worldFixture(t, db, "story")
	base = worldApply(t, db, base, world.AdvanceClock, "", 60)
	if _, err := db.db.Exec(`CREATE TRIGGER fail_revision BEFORE UPDATE OF state_revision ON sessions BEGIN SELECT RAISE(ABORT,'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendTurn(ctx, base.SessionID, "user", "rejected", "{}"); err == nil {
		t.Fatal("append ignored failed revision update")
	}
	assertWorldTurnUnwritten(t, db, base.SessionID, 1, "{}", base)
}
