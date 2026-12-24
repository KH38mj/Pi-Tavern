package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func projectionViews(t *testing.T, s *Store, sid string) []MessageView {
	t.Helper()
	turns, err := s.ListTurns(context.Background(), sid)
	if err != nil {
		t.Fatalf("ListTurns(%q): %v", sid, err)
	}
	views := []MessageView{}
	for _, tr := range turns {
		if tr.Role == "system" {
			continue
		}
		pages := msgPages(t, s, sid, tr.ID)
		for i, p := range pages {
			if p.Origin != "stored" || p.Revision <= 0 {
				continue
			}
			views = append(views, MessageView{TurnID: tr.ID, Slot: i, Revision: p.Revision, Value: append(json.RawMessage(nil), p.Value...)})
		}
	}
	return views
}

func assertProjectionViews(t *testing.T, got, want []MessageView) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("views len = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].TurnID != want[i].TurnID || got[i].Slot != want[i].Slot ||
			got[i].Revision != want[i].Revision || string(got[i].Value) != string(want[i].Value) {
			t.Fatalf("view[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func assertBoundMatchesSelected(t *testing.T, s *Store, sid string, tid int64) (MessagePage, int, []MessageView) {
	t.Helper()
	ctx := context.Background()
	page, slot, views, err := s.BoundMessageView(ctx, sid, tid)
	if err != nil {
		t.Fatalf("BoundMessageView(%q,%d): %v", sid, tid, err)
	}
	sel, wantSlot, err := s.SelectedMessageTail(ctx, sid, tid)
	if err != nil {
		t.Fatalf("SelectedMessageTail(%q,%d): %v", sid, tid, err)
	}
	if slot != wantSlot || page.SessionID != sel.SessionID || page.TurnID != sel.TurnID ||
		page.CandidateID != sel.CandidateID || page.SelectionEpoch != sel.SelectionEpoch ||
		page.Selected != sel.Selected || page.Revision != sel.Revision ||
		page.Origin != sel.Origin || string(page.Value) != string(sel.Value) {
		t.Fatalf("bound page %+v slot=%d, want %+v slot=%d", page, slot, sel, wantSlot)
	}
	return page, slot, views
}

func TestBoundMessageViewPersistedCandidatesSwitchAndStale(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "projection.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	histID, _, sid := setupHistoricalSwipeSession(t, st, "proj_p", false)
	tail, err := st.AppendTurnSwipeWithState(ctx, sid, "C二版", nil, `{"score":0}`, `{}`, `{"score":4}`, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	tailID := tail.ID
	first, _, views := assertBoundMatchesSelected(t, st, sid, tailID)
	want := projectionViews(t, st, sid)
	assertProjectionViews(t, views, want)
	if len(views) != 8 {
		t.Fatalf("views len = %d, want 8", len(views))
	}
	sawEmpty, greetingPages := false, 0
	for _, v := range views {
		if string(v.Value) == "{}" {
			sawEmpty = true
		}
		if v.TurnID == want[0].TurnID {
			greetingPages++
		}
	}
	if !sawEmpty || greetingPages != 2 {
		t.Fatalf("stored views missing empty or unselected pages: empty=%v greeting=%d", sawEmpty, greetingPages)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, tailID, 0); err != nil {
		t.Fatalf("switch swipe: %v", err)
	}
	switched, _, switchedViews := assertBoundMatchesSelected(t, st, sid, tailID)
	if switched.CandidateID == first.CandidateID {
		t.Fatalf("switch kept candidate %q", switched.CandidateID)
	}
	assertProjectionViews(t, switchedViews, want)

	if _, _, _, err := st.BoundMessageView(ctx, sid, histID); !errors.Is(err, ErrMessageFork) {
		t.Fatalf("stale historical target: got %v, want ErrMessageFork", err)
	}
	if _, _, _, err := st.BoundMessageView(ctx, sid, 424242); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("missing target: got %v, want ErrMessageDenied", err)
	}
	if _, err := st.AppendTurn(ctx, sid, "system", "系统规则", ""); err != nil {
		t.Fatalf("append system turn: %v", err)
	}
	_, _, sysViews := assertBoundMatchesSelected(t, st, sid, tailID)
	assertProjectionViews(t, sysViews, want)

	fork, err := st.ForkSession(ctx, "proj_branch", sid, tailID)
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	forkTurns, err := st.ListTurns(ctx, fork.ID)
	if err != nil || len(forkTurns) == 0 {
		t.Fatalf("fork turns: %v", err)
	}
	forkTail := forkTurns[len(forkTurns)-1]
	if forkTail.Role == "system" {
		t.Fatalf("unexpected system fork tail: %+v", forkTail)
	}
	parentIDs := map[int64]bool{}
	for _, tr := range mustProjectionTurns(t, st, sid) {
		parentIDs[tr.ID] = true
	}
	_, _, forkViews := assertBoundMatchesSelected(t, st, fork.ID, forkTail.ID)
	assertProjectionViews(t, forkViews, projectionViews(t, st, fork.ID))
	for _, v := range forkViews {
		if parentIDs[v.TurnID] {
			t.Fatalf("fork view leaked parent turn %d", v.TurnID)
		}
	}
	_, _, parentAgain := assertBoundMatchesSelected(t, st, sid, tailID)
	assertProjectionViews(t, parentAgain, want)

	other, err := st.CreateSessionWithSwipes(ctx, "proj_other", "card", "其他", []string{"甲"}, 0, "{}")
	if err != nil {
		t.Fatal(err)
	}
	otherTurn := mustProjectionTurns(t, st, other.ID)[0]
	_, _, otherViews := assertBoundMatchesSelected(t, st, other.ID, otherTurn.ID)
	if len(otherViews) != 1 || otherViews[0].TurnID != otherTurn.ID {
		t.Fatalf("other session views = %+v", otherViews)
	}
}

func mustProjectionTurns(t *testing.T, s *Store, sid string) []Turn {
	t.Helper()
	turns, err := s.ListTurns(context.Background(), sid)
	if err != nil {
		t.Fatalf("ListTurns(%q): %v", sid, err)
	}
	return turns
}

func TestBoundMessageViewExcludesLegacySnapshots(t *testing.T) {
	ctx := context.Background()
	st, err := Open(legacyMessageDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	page, slot, views, err := st.BoundMessageView(ctx, "legacy", legacyTurn20ID)
	if err != nil {
		t.Fatalf("legacy BoundMessageView: %v", err)
	}
	if slot != 0 || page.Origin != "snapshot" || page.Revision != 0 {
		t.Fatalf("legacy selected page = %+v slot=%d", page, slot)
	}
	if len(views) != 0 {
		t.Fatalf("legacy snapshot rows leaked into views: %+v", views)
	}
	p := msgSelected(t, msgPages(t, st, "legacy", legacyTurn20ID))
	msgInitialize(t, st, "legacy", p, "init_legacy", `{"coins":118}`)
	_, slot, views, err = st.BoundMessageView(ctx, "legacy", legacyTurn20ID)
	if err != nil || slot != 0 || len(views) != 1 {
		t.Fatalf("legacy after initialize: slot=%d views=%+v err=%v", slot, views, err)
	}
	if views[0].TurnID != legacyTurn20ID || views[0].Slot != 0 || views[0].Revision != 1 {
		t.Fatalf("legacy stored view = %+v", views[0])
	}
	msgJSONEqual(t, views[0].Value, `{"coins":118}`)
}

func TestBoundMessageViewEphemeralSemanticsAndDeepCopy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "projection_eph.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	histID, _, sid := setupHistoricalSwipeSession(t, st, "proj_e", true)
	tail, err := st.AppendTurnSwipeWithState(ctx, sid, "C二版", nil, `{"score":2}`, `{}`, `{"score":4}`, `{}`)
	if err != nil {
		t.Fatalf("ephemeral append swipe: %v", err)
	}
	page, _, views := assertBoundMatchesSelected(t, st, sid, tail.ID)
	want := projectionViews(t, st, sid)
	assertProjectionViews(t, views, want)
	if len(views) != 8 {
		t.Fatalf("ephemeral views len = %d, want 8", len(views))
	}
	origPage := string(page.Value)
	origFirst := string(views[0].Value)
	page.Value[0] = 'X'
	views[0].Value[0] = 'X'
	views[0].Revision = 99
	views[0].Slot = 99
	againPage, _, againViews := assertBoundMatchesSelected(t, st, sid, tail.ID)
	if string(againPage.Value) != origPage {
		t.Fatalf("selected page aliased: %q -> %q", origPage, string(againPage.Value))
	}
	if string(againViews[0].Value) != origFirst || againViews[0].Revision == 99 || againViews[0].Slot == 99 {
		t.Fatalf("views aliased: %+v want value %q", againViews[0], origFirst)
	}
	if _, _, _, err := st.BoundMessageView(ctx, sid, histID); !errors.Is(err, ErrMessageFork) {
		t.Fatalf("ephemeral stale target: got %v, want ErrMessageFork", err)
	}
	if _, _, _, err := st.BoundMessageView(ctx, sid, 424242); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("ephemeral missing target: got %v, want ErrMessageDenied", err)
	}
	st.ephMu.Lock()
	firstTurn := st.ephSessions[sid].messages.pages[histID]
	saved := firstTurn[0].Value
	firstTurn[0].Value = json.RawMessage(`[1]`)
	st.ephMu.Unlock()
	if _, _, _, err := st.BoundMessageView(ctx, sid, tail.ID); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("ephemeral bad shape: got %v, want ErrMessageShape", err)
	}
	st.ephMu.Lock()
	st.ephSessions[sid].messages.pages[histID][0].Value = saved
	st.ephMu.Unlock()
	assertBoundMatchesSelected(t, st, sid, tail.ID)
}

func newRawProjectionStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "raw_projection.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func insertRawProjectionSession(t *testing.T, st *Store, sid string) (targetID, otherID int64) {
	t.Helper()
	mustExec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := st.db.Exec(q, args...)
		if err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mustExec(`INSERT INTO sessions(id,card_id,title,vars_json,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
		sid, "card", "raw", "{}", 1, 1)
	otherID = mustExec(`INSERT INTO turns(session_id,role,content,state_json,created_at) VALUES(?,?,?,?,?)`,
		sid, "assistant", "old", "", 1)
	targetID = mustExec(`INSERT INTO turns(session_id,role,content,state_json,created_at) VALUES(?,?,?,?,?)`,
		sid, "user", "target", "", 2)
	return targetID, otherID
}

func addRawProjectionPages(t *testing.T, st *Store, sid string, tid int64, fromSlot, count int, value string) {
	t.Helper()
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for i := 0; i < count; i++ {
		slot := fromSlot + i
		if _, err := tx.Exec(`INSERT INTO message_candidates(session_id,turn_id,slot,selection_epoch) VALUES(?,?,?,1)`,
			sid, tid, slot); err != nil {
			t.Fatalf("insert candidate slot %d: %v", slot, err)
		}
		if _, err := tx.Exec(`
INSERT INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from)
SELECT session_id,turn_id,candidate_id,1,?,'new' FROM message_candidates
WHERE session_id=? AND turn_id=? AND slot=?`, value, sid, tid, slot); err != nil {
			t.Fatalf("insert state slot %d: %v", slot, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
func TestBoundMessageViewRowAndByteLimits(t *testing.T) {
	ctx := context.Background()
	st := newRawProjectionStore(t)
	rowTarget, rowOther := insertRawProjectionSession(t, st, "row_limit")
	addRawProjectionPages(t, st, "row_limit", rowOther, 1, 8190, "{}")
	_, _, views, err := st.BoundMessageView(ctx, "row_limit", rowTarget)
	if err != nil || len(views) != 8192 {
		t.Fatalf("8192 rows: len=%d err=%v", len(views), err)
	}
	addRawProjectionPages(t, st, "row_limit", rowOther, 8191, 1, "{}")
	if _, _, _, err := st.BoundMessageView(ctx, "row_limit", rowTarget); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("8193 rows: got %v, want ErrMessageShape", err)
	}

	big := `{"p":"` + strings.Repeat("a", 200*1024-8) + `"}`
	if len(big) != 200*1024 {
		t.Fatalf("big value len = %d", len(big))
	}
	setRawProjectionValue := func(sid string, tid int64, slot int, value string) {
		t.Helper()
		if _, err := st.db.Exec(`UPDATE message_state SET vars_json=? WHERE session_id=? AND turn_id=? AND candidate_id=
(SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?)`,
			value, sid, tid, sid, tid, slot); err != nil {
			t.Fatalf("set value %s slot %d: %v", sid, slot, err)
		}
	}
	overTarget, overOther := insertRawProjectionSession(t, st, "byte_over")
	setRawProjectionValue("byte_over", overOther, 0, big)
	addRawProjectionPages(t, st, "byte_over", overOther, 1, 20, big)
	if _, _, _, err := st.BoundMessageView(ctx, "byte_over", overTarget); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("over 4MiB: got %v, want ErrMessageShape", err)
	}
	okTarget, okOther := insertRawProjectionSession(t, st, "byte_ok")
	setRawProjectionValue("byte_ok", okOther, 0, big)
	addRawProjectionPages(t, st, "byte_ok", okOther, 1, 19, big)
	_, _, views, err = st.BoundMessageView(ctx, "byte_ok", okTarget)
	if err != nil || len(views) != 21 {
		t.Fatalf("under 4MiB: len=%d err=%v", len(views), err)
	}
}

func TestBoundMessageViewRejectsBadShapeVersionAndDroppedPage(t *testing.T) {
	ctx := context.Background()
	st := newRawProjectionStore(t)
	targetID, otherID := insertRawProjectionSession(t, st, "corrupt")
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := st.db.Exec(q, args...); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	var cid string
	if err := st.db.QueryRow(`SELECT candidate_id FROM message_candidates WHERE session_id='corrupt' AND turn_id=? AND slot=0`,
		otherID).Scan(&cid); err != nil {
		t.Fatal(err)
	}
	must(`UPDATE message_state SET vars_json=? WHERE session_id='corrupt' AND turn_id=? AND candidate_id=?`, `{"a":1,"a":2}`, otherID, cid)
	if _, _, _, err := st.BoundMessageView(ctx, "corrupt", targetID); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("bad shape: got %v, want ErrMessageShape", err)
	}
	must(`UPDATE message_state SET vars_json='{}' WHERE session_id='corrupt' AND turn_id=? AND candidate_id=?`, otherID, cid)
	conn, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE message_state SET schema_version=2 WHERE session_id='corrupt' AND turn_id=? AND candidate_id=?`, otherID, cid); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if _, _, _, err := st.BoundMessageView(ctx, "corrupt", targetID); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("bad version: got %v, want ErrMessageShape", err)
	}
	must(`UPDATE message_state SET schema_version=1 WHERE session_id='corrupt' AND turn_id=? AND candidate_id=?`, otherID, cid)
	must(`DELETE FROM message_candidates WHERE session_id='corrupt' AND turn_id=? AND slot=0`, otherID)
	if _, _, _, err := st.BoundMessageView(ctx, "corrupt", targetID); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("dropped page: got %v, want ErrMessageShape", err)
	}
}
