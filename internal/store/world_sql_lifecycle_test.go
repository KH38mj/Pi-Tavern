package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func worldEventRows(t *testing.T, st *Store, sid string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM world_event WHERE session_id=?`, sid).Scan(&n); err != nil {
		t.Fatalf("count world_event %s: %v", sid, err)
	}
	return n
}

func TestForkSessionCopiesWorldLedgerAcrossCandidatesAndTurns(t *testing.T) {
	ctx := context.Background()
	st := openWorldJournalStore(t, filepath.Join(t.TempDir(), "fork.db"))
	v := worldFixture(t, st, "src")
	v = worldApply(t, st, v, world.ChangeItem, "coin", 2)
	if _, err := st.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
		t.Fatalf("switch to hidden candidate: %v", err)
	}
	v = worldApply(t, st, worldRead(t, st, "src"), world.ChangeItem, "coin", 3)
	if v.Items["coin"] != 3 {
		t.Fatalf("selected candidate projection=%+v", v)
	}
	beforeLater := worldRead(t, st, "src")
	if _, err := st.AppendTurn(ctx, "src", "user", "next", ""); err != nil {
		t.Fatalf("append later turn: %v", err)
	}
	_ = worldApply(t, st, worldRead(t, st, "src"), world.AdvanceClock, "", 10)
	if n := worldEventRows(t, st, "src"); n != 3 {
		t.Fatalf("source world_event rows=%d", n)
	}

	fork, err := st.ForkSession(ctx, "fork", "src", v.TurnID)
	if err != nil || fork == nil || fork.ID != "fork" {
		t.Fatalf("ForkSession: fork=%+v err=%v", fork, err)
	}
	ft, err := st.ListTurns(ctx, "fork")
	if err != nil || len(ft) != 1 {
		t.Fatalf("fork turns=%+v err=%v", ft, err)
	}
	if n := worldEventRows(t, st, "fork"); n != 2 {
		t.Fatalf("fork world_event rows=%d", n)
	}
	if n := worldEventRows(t, st, "src"); n != 3 {
		t.Fatalf("source mutated rows=%d", n)
	}
	var mapped int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM world_event WHERE session_id='fork' AND turn_id=?`, ft[0].ID).Scan(&mapped); err != nil || mapped != 2 {
		t.Fatalf("mapped rows=%d err=%v", mapped, err)
	}
	pages, err := st.MessagePages(ctx, "fork", ft[0].ID)
	if err != nil || len(pages) != 2 {
		t.Fatalf("fork pages=%+v err=%v", pages, err)
	}
	events := loadWorld(t, ctx, st, "fork", 0)
	srcEvents := loadWorld(t, ctx, st, "src", 0)
	if len(events) != 2 || len(srcEvents) != 3 {
		t.Fatalf("events=%d srcEvents=%d", len(events), len(srcEvents))
	}
	byCandidate := map[string]bool{}
	for i, e := range events {
		if e.SessionID != "fork" || e.Command.TurnID != ft[0].ID {
			t.Fatalf("remapped event=%+v", e)
		}
		if e.ID == srcEvents[i].ID || e.Command.OperationID == srcEvents[i].Command.OperationID {
			t.Fatalf("borrowed identity: %+v", e)
		}
		byCandidate[e.Command.CandidateID] = true
	}
	if !byCandidate[pages[0].CandidateID] || !byCandidate[pages[1].CandidateID] {
		t.Fatalf("candidate coverage=%v pages=%+v", byCandidate, pages)
	}
	got := worldRead(t, st, "fork")
	if got.Items["coin"] != beforeLater.Items["coin"] || got.Minute != beforeLater.Minute || got.Version != 2 {
		t.Fatalf("fork projection=%+v before=%+v", got, beforeLater)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, ft[0].ID, 0); err != nil {
		t.Fatalf("switch fork hidden candidate: %v", err)
	}
	if alt := worldRead(t, st, "fork"); alt.Items["coin"] != 2 {
		t.Fatalf("hidden candidate projection=%+v", alt)
	}
}

func TestForkSessionWorldCopyFailureRollsBackWholeFork(t *testing.T) {
	ctx := context.Background()
	st := openWorldJournalStore(t, filepath.Join(t.TempDir(), "rollback.db"))
	v := worldFixture(t, st, "src")
	v = worldApply(t, st, v, world.ChangeItem, "coin", 2)
	if _, err := st.db.Exec(`CREATE TRIGGER fail_fork_world BEFORE INSERT ON world_event WHEN NEW.session_id='fork' BEGIN SELECT RAISE(ABORT,'fail'); END;`); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if _, err := st.ForkSession(ctx, "fork", "src", v.TurnID); err == nil {
		t.Fatal("expected fork world copy failure")
	}
	for _, table := range []string{"sessions", "turns", "message_candidates", "message_state", "world_event", "session_var_events"} {
		var n int
		col := "session_id"
		if table == "sessions" {
			col = "id"
		}
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE ` + col + `='fork'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s fork rows=%d err=%v", table, n, err)
		}
	}
	if now := worldRead(t, st, "src"); now.Items["coin"] != 2 || now.Version != 1 || worldEventRows(t, st, "src") != 1 {
		t.Fatalf("source changed: %+v", now)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_fork_world`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := st.ForkSession(ctx, "fork", "src", v.TurnID); err != nil {
		t.Fatalf("retry ForkSession: %v", err)
	}
	if n := worldEventRows(t, st, "fork"); n != 1 {
		t.Fatalf("retry fork rows=%d", n)
	}
}

func TestCopyWorldTxMissingMappingLeavesNoPartialEvents(t *testing.T) {
	ctx := context.Background()
	st := openWorldJournalStore(t, filepath.Join(t.TempDir(), "mapping.db"))
	v := worldFixture(t, st, "src")
	_ = worldApply(t, st, v, world.ChangeItem, "coin", 2)
	if _, err := st.AppendTurn(ctx, "src", "user", "next", ""); err != nil {
		t.Fatal(err)
	}
	_ = worldApply(t, st, worldRead(t, st, "src"), world.AdvanceClock, "", 10)
	worldFixture(t, st, "dst")
	if _, err := st.AppendTurn(ctx, "dst", "user", "next", ""); err != nil {
		t.Fatal(err)
	}
	srcTurns, err := st.ListTurns(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	dstTurns, err := st.ListTurns(ctx, "dst")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	srcLedger, err := readWorldLedger(ctx, tx, "src", 0)
	if err != nil {
		t.Fatal(err)
	}
	partial := map[int64]int64{srcTurns[0].ID: dstTurns[0].ID}
	if err := copyWorldTx(ctx, tx, srcLedger, "dst", partial); !errors.Is(err, world.ErrMissingMapping) {
		t.Fatalf("expected ErrMissingMapping, got %v", err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM world_event WHERE session_id='dst'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial events=%d err=%v", n, err)
	}
	_ = tx.Rollback()
	if worldEventRows(t, st, "dst") != 0 || worldRead(t, st, "dst").Version != 0 {
		t.Fatal("missing mapping changed destination")
	}
}

func TestFormalWorldEventArchiveGuards(t *testing.T) {
	ctx := context.Background()
	st := openWorldJournalStore(t, filepath.Join(t.TempDir(), "guard.db"))
	v := worldFixture(t, st, "guard")
	v = worldApply(t, st, v, world.ChangeItem, "coin", 2)
	if _, err := st.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
		t.Fatalf("last-floor switch: %v", err)
	}
	if _, err := st.SwitchTurnSwipe(ctx, v.TurnID, 0); err != nil {
		t.Fatalf("last-floor switch back: %v", err)
	}
	pages, err := st.MessagePages(ctx, "guard", v.TurnID)
	if err != nil || len(pages) != 2 {
		t.Fatalf("pages=%+v err=%v", pages, err)
	}
	if err := st.ReorderMessagePages(ctx, "guard", v.TurnID, pages[0].SelectionEpoch, []string{pages[1].CandidateID, pages[0].CandidateID}); err != nil {
		t.Fatalf("last-floor reorder: %v", err)
	}
	if _, err := st.AppendTurnSwipe(ctx, "guard", "重生候选", nil); err != nil {
		t.Fatalf("last-floor regenerate: %v", err)
	}
	if _, err := st.UpdateTurnContent(ctx, v.TurnID, "改写"); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("edit guard: %v", err)
	}
	if _, _, err := st.ReplaceTurnSwipes(ctx, v.TurnID, []string{"X", "Y"}, 0); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("replace guard: %v", err)
	}
	if err := st.DeleteTurn(ctx, v.TurnID, false); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("delete guard: %v", err)
	}
	if err := st.DeleteTurn(ctx, v.TurnID, true); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("truncate guard: %v", err)
	}
	if err := st.DeleteLastAssistantTurn(ctx, "guard"); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("delete last assistant guard: %v", err)
	}
	if n := worldEventRows(t, st, "guard"); n != 1 {
		t.Fatalf("rejected edits changed events=%d", n)
	}
	if turns, err := st.ListTurns(ctx, "guard"); err != nil || len(turns) != 1 || turns[0].Content == "改写" {
		t.Fatalf("rejected edits changed turns=%+v err=%v", turns, err)
	}
	later, err := st.AppendTurn(ctx, "guard", "user", "later", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTurnContent(ctx, later.ID, "later edited"); err != nil {
		t.Fatalf("edit floor without events at/after target: %v", err)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, v.TurnID, 1); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("historical switch guard: %v", err)
	}
	if err := st.DeleteSession(ctx, "guard"); err != nil {
		t.Fatalf("whole session delete: %v", err)
	}
	if n := worldEventRows(t, st, "guard"); n != 0 {
		t.Fatalf("session delete left world rows=%d", n)
	}
}

func TestFormalArchiveWithoutWorldEventsUnchanged(t *testing.T) {
	ctx := context.Background()
	st := openWorldJournalStore(t, filepath.Join(t.TempDir(), "plain.db"))
	v := worldFixture(t, st, "plain")
	if _, err := st.UpdateTurnContent(ctx, v.TurnID, "改写"); err != nil {
		t.Fatalf("edit without events: %v", err)
	}
	if err := st.DeleteLastAssistantTurn(ctx, "plain"); err != nil {
		t.Fatalf("delete last assistant without events: %v", err)
	}
	second := worldFixture(t, st, "plain2")
	if err := st.DeleteTurn(ctx, second.TurnID, true); err != nil {
		t.Fatalf("truncate without events: %v", err)
	}
}
