package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func TestWorldEphemeralForkRetainsHiddenCandidates(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "fork.db"))
	sid := "tmp_world_fork"
	v := worldFixture(t, db, sid)
	first := worldInput(v, world.AdvanceClock, "", 10)
	if _, err := db.ApplyWorld(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
		t.Fatal(err)
	}
	v = worldApply(t, db, worldRead(t, db, sid), world.ChangeItem, "coin", 2)
	branch, err := db.ForkSession(ctx, "tmp_world_fork_child", sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if branch.ID != "tmp_world_fork_child" {
		t.Fatalf("branch id=%q", branch.ID)
	}
	forked := worldRead(t, db, branch.ID)
	if forked.Items["coin"] != 2 || forked.Minute != 0 || forked.Version != 2 || forked.Head == v.Head || forked.CandidateID == v.CandidateID {
		t.Fatalf("fork selected view=%+v source=%+v", forked, v)
	}
	srcLedger, _ := db.ephSessions[sid].worldLedger(0)
	dstLedger, _ := db.ephSessions[branch.ID].worldLedger(0)
	if len(srcLedger.events) != 2 || len(dstLedger.events) != 2 {
		t.Fatalf("events src=%d dst=%d", len(srcLedger.events), len(dstLedger.events))
	}
	for i := range srcLedger.events {
		s, d := srcLedger.events[i], dstLedger.events[i]
		if s.ID == d.ID || s.Command.OperationID == d.Command.OperationID || s.Command.TurnID == d.Command.TurnID {
			t.Fatalf("fork reused identity: %+v %+v", s, d)
		}
	}
	// The hidden first candidate (and its event) survives in the fork.
	if _, err := db.SwitchTurnSwipe(ctx, forked.TurnID, 0); err != nil {
		t.Fatal(err)
	}
	hidden := worldRead(t, db, branch.ID)
	if hidden.Minute != 10 || hidden.Version != 2 || len(hidden.Items) != 0 {
		t.Fatalf("hidden branch candidate=%+v", hidden)
	}
	if replay, err := db.ApplyWorld(ctx, first); err == nil || replay.EventID != "" {
		t.Fatalf("fork reused source operation: %+v %v", replay, err)
	}
	// Source keeps its own head and events.
	if srcNow := worldRead(t, db, sid); srcNow.Head != v.Head || srcNow.Items["coin"] != 2 {
		t.Fatalf("fork mutated source: %+v", srcNow)
	}
	if len(loadWorld(t, ctx, db, sid, 0)) != 0 || len(loadWorld(t, ctx, db, branch.ID, 0)) != 0 {
		t.Fatal("RAM world events persisted")
	}
}

func TestWorldEphemeralPromoteAtomicAndFailure(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "promote.db"))
	sid := "tmp_world_promote"
	v := worldFixture(t, db, sid)
	if _, err := db.ApplyWorld(ctx, worldInput(v, world.AdvanceClock, "", 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
		t.Fatal(err)
	}
	v = worldApply(t, db, worldRead(t, db, sid), world.ChangeItem, "coin", 2)
	if _, err := db.db.Exec(`CREATE TRIGGER fail_world_copy BEFORE INSERT ON world_event BEGIN SELECT RAISE(ABORT,'failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.PromoteSession(ctx, sid, "perm_world", ""); err == nil {
		t.Fatal("expected world copy failure")
	}
	still := worldRead(t, db, sid)
	if still.Head != v.Head || still.Items["coin"] != 2 || still.Version != 2 {
		t.Fatalf("failed promote damaged ephemeral: %+v", still)
	}
	for _, table := range []string{"sessions", "turns", "world_event"} {
		var n int
		col := "id"
		if table == "world_event" {
			col = "session_id"
		}
		if err := db.db.QueryRow(`SELECT count(*) FROM `+table+` WHERE `+col+`=?`, "perm_world").Scan(&n); err != nil || n != 0 {
			t.Fatalf("failed promote leaked %s rows=%d err=%v", table, n, err)
		}
	}
	if _, err := db.db.Exec(`DROP TRIGGER fail_world_copy`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.PromoteSession(ctx, sid, "perm_world", ""); err != nil {
		t.Fatal(err)
	}
	promoted := worldRead(t, db, "perm_world")
	if promoted.Items["coin"] != 2 || promoted.Minute != 0 || promoted.Version != 2 || promoted.Head == v.Head {
		t.Fatalf("promoted view=%+v source=%+v", promoted, v)
	}
	events := loadWorld(t, ctx, db, "perm_world", 0)
	if len(events) != 2 || IsEphemeralTurn(events[0].Command.TurnID) || IsEphemeralTurn(events[1].Command.TurnID) {
		t.Fatalf("promoted events=%+v", events)
	}
	if _, err := db.SwitchTurnSwipe(ctx, promoted.TurnID, 0); err != nil {
		t.Fatal(err)
	}
	if hidden := worldRead(t, db, "perm_world"); hidden.Minute != 10 || hidden.Version != 2 || len(hidden.Items) != 0 {
		t.Fatalf("promoted hidden candidate=%+v", hidden)
	}
	if _, err := db.GetSession(ctx, sid); err == nil {
		t.Fatal("promoted ephemeral handle survived")
	}
	for tid, owner := range db.ephTurnToSess {
		if owner == sid {
			t.Fatalf("promoted handle %d survived", tid)
		}
	}
}

func TestWorldEphemeralForkFailureCleansHandles(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "forkfail.db"))
	sid := "tmp_world_fork_fail"
	v := worldFixture(t, db, sid)
	if _, err := db.ApplyWorld(ctx, worldInput(v, world.AdvanceClock, "", 3)); err != nil {
		t.Fatal(err)
	}
	turns, _ := db.ListTurns(ctx, sid)
	if _, err := db.AppendSessionChapter(ctx, SessionChapter{SessionID: sid, StartTurnID: turns[0].ID, EndTurnID: turns[0].ID, StartFloor: 1, EndFloor: 1, Title: "c"}); err != nil {
		t.Fatal(err)
	}
	db.ephMu.Lock()
	bad := db.ephSessions[sid].world.events[0]
	bad.SessionID = "other"
	db.ephSessions[sid].world.events = append(db.ephSessions[sid].world.events, bad)
	beforeHandles := len(db.ephTurnToSess)
	db.ephMu.Unlock()
	if _, err := db.ForkSession(ctx, "tmp_world_fork_bad", sid, 0); err == nil {
		t.Fatal("expected fork failure")
	}
	db.ephMu.RLock()
	defer db.ephMu.RUnlock()
	if _, ok := db.ephSessions["tmp_world_fork_bad"]; ok {
		t.Fatal("failed fork registered session")
	}
	if len(db.ephTurnToSess) != beforeHandles {
		t.Fatalf("failed fork leaked handles: before=%d after=%d", beforeHandles, len(db.ephTurnToSess))
	}
	for tid, owner := range db.ephTurnToSess {
		if owner == "tmp_world_fork_bad" {
			t.Fatalf("failed fork handle %d survived", tid)
		}
	}
	if !IsEphemeralTurn(turns[0].ID) || turns[0].ID <= 0 {
		t.Fatal(turns[0].ID)
	}
}

func ephemeralTailWorld(t *testing.T, tag string) (*Store, context.Context, WorldView) {
	t.Helper()
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), tag+".db"))
	sid := "tmp_" + tag
	v := worldFixture(t, db, sid)
	if _, err := db.AppendTurn(ctx, sid, "user", "u1", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommitAssistantTurnState(ctx, sid, "a1", "{}", "", ""); err != nil {
		t.Fatal(err)
	}
	v = worldRead(t, db, sid)
	v = worldApply(t, db, v, world.AdvanceClock, "", 5)
	return db, ctx, v
}

func TestWorldEphemeralHistoryGuards(t *testing.T) {
	ctx := context.Background()
	t.Run("historical switch rejects with event", func(t *testing.T) {
		db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "h.db"))
		sid := "tmp_hist_switch"
		v := worldFixture(t, db, sid)
		v = worldApply(t, db, v, world.AdvanceClock, "", 5)
		if _, err := db.AppendTurn(ctx, sid, "user", "u", "{}"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CommitAssistantTurnState(ctx, sid, "a", "{}", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, _, err := db.SwitchTurnSwipeWithSession(ctx, v.TurnID, 1); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
			t.Fatalf("historical switch err=%v", err)
		}
		if now := worldRead(t, db, sid); now.Head != v.Head || now.Version != 1 {
			t.Fatalf("rejected switch mutated world: %+v", now)
		}
	})
	t.Run("tail switch reorder regenerate allowed", func(t *testing.T) {
		db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "t.db"))
		sid := "tmp_tail_ops"
		v := worldFixture(t, db, sid)
		v = worldApply(t, db, v, world.AdvanceClock, "", 5)
		if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
			t.Fatal(err)
		}
		other := worldRead(t, db, sid)
		pages, err := db.ephemeralMessagePages(sid, v.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.ReorderMessagePages(ctx, sid, v.TurnID, other.SelectionEpoch, []string{pages[1].CandidateID, pages[0].CandidateID}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
			t.Fatal(err)
		}
		if back := worldRead(t, db, sid); back.Minute != 5 || back.Head != v.Head {
			t.Fatalf("tail switch back=%+v", back)
		}
		if _, err := db.AppendTurnSwipeWithState(ctx, sid, "regen", nil, "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if fresh := worldRead(t, db, sid); fresh.Head != "" || fresh.Minute != 0 {
			t.Fatalf("regenerated tail inherited event: %+v", fresh)
		}
	})
	t.Run("delete truncate edit replace reset reject", func(t *testing.T) {
		db, ctx, v := ephemeralTailWorld(t, "neg")
		turns, _ := db.ListTurns(ctx, v.SessionID)
		if len(turns) != 3 {
			t.Fatalf("setup turns=%d", len(turns))
		}
		userID, assistantID := turns[1].ID, turns[2].ID
		check := func(name string, err error) {
			t.Helper()
			if !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
				t.Fatalf("%s: expected ErrHistoricalSwipeNeedsFork, got %v", name, err)
			}
		}
		_, err := db.UpdateTurnContent(ctx, userID, "edited")
		check("edit earlier", err)
		_, err = db.UpdateTurnContent(ctx, assistantID, "edited tail")
		check("edit target", err)
		check("delete floor", db.DeleteTurn(ctx, userID, false))
		check("truncate", db.DeleteTurn(ctx, userID, true))
		check("delete last assistant", db.DeleteLastAssistantTurn(ctx, v.SessionID))
		_, _, err = db.ReplaceTurnSwipes(ctx, assistantID, []string{"replaced"}, 0)
		check("replace swipes", err)
		_, _, err = db.ResetEphemeralSession(ctx, v.SessionID, "reset", "{}")
		check("reset", err)
		after, _ := db.ListTurns(ctx, v.SessionID)
		if len(after) != len(turns) || after[1].Content != "u1" || after[2].Content != "a1" {
			t.Fatalf("rejected ops mutated turns: %+v", after)
		}
		if now := worldRead(t, db, v.SessionID); now.Head != v.Head || now.Version != 1 {
			t.Fatalf("rejected ops mutated world: %+v", now)
		}
		// Turns after the event remain editable and deletable.
		u2, err := db.AppendTurn(ctx, v.SessionID, "user", "u2", "{}")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.UpdateTurnContent(ctx, u2.ID, "u2 edited"); err != nil {
			t.Fatal(err)
		}
		u3, err := db.AppendTurn(ctx, v.SessionID, "user", "u3", "{}")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.DeleteTurn(ctx, u3.ID, false); err != nil {
			t.Fatal(err)
		}
		if now := worldRead(t, db, v.SessionID); now.Head != v.Head || now.Version != 1 {
			t.Fatalf("later edits lost event: %+v", now)
		}
	})
	t.Run("reset without events unchanged", func(t *testing.T) {
		db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "clean.db"))
		sid := "tmp_clean_reset"
		worldFixture(t, db, sid)
		sess, turns, err := db.ResetEphemeralSession(ctx, sid, "fresh", "{}")
		if err != nil || sess == nil || len(turns) != 1 || turns[0].Content != "fresh" {
			t.Fatalf("clean reset sess=%+v turns=%+v err=%v", sess, turns, err)
		}
	})
	t.Run("whole session delete allowed with events", func(t *testing.T) {
		db, ctx, v := ephemeralTailWorld(t, "delete")
		if err := db.DeleteSession(ctx, v.SessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.WorldView(ctx, v.SessionID); err == nil {
			t.Fatal("deleted session still readable")
		}
	})
}
