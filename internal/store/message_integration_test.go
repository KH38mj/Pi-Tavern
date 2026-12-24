package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func msgBindingFor(sid string) MessageBinding {
	return MessageBinding{
		SessionID:  sid,
		ActorID:    "player",
		GrantID:    "grant1",
		FrameEpoch: 3,
		GrantEpoch: 4,
		ExpiresAt:  time.Now().Add(time.Hour).UnixMilli(),
	}
}

func msgRequest(t *testing.T, sid, cid string, tid, epoch, base int64, op, action, value string) MessageWrite {
	t.Helper()
	raw := fmt.Sprintf(
		`{"version":1,"sessionId":%q,"turnId":%d,"candidateId":%q,"selectionEpoch":%d,"operationId":%q,"baseRevision":%d,"action":%q,"value":%s}`,
		sid, tid, cid, epoch, op, base, action, value,
	)
	m, err := DecodeMessageWrite([]byte(raw))
	if err != nil {
		t.Fatalf("decode synthesized write %s: %v", raw, err)
	}
	return m
}

func msgPages(t *testing.T, s *Store, sid string, tid int64) []MessagePage {
	t.Helper()
	pages, err := s.MessagePages(context.Background(), sid, tid)
	if err != nil {
		t.Fatalf("MessagePages(%q,%d): %v", sid, tid, err)
	}
	return pages
}

func msgSelected(t *testing.T, pages []MessagePage) MessagePage {
	t.Helper()
	var selected []MessagePage
	for _, p := range pages {
		if p.Selected {
			selected = append(selected, p)
		}
	}
	if len(selected) != 1 {
		t.Fatalf("selected pages = %d, want 1: %+v", len(selected), pages)
	}
	return selected[0]
}

func msgByID(t *testing.T, pages []MessagePage, id string) MessagePage {
	t.Helper()
	for _, p := range pages {
		if p.CandidateID == id {
			return p
		}
	}
	t.Fatalf("candidate %q not found in %+v", id, pages)
	return MessagePage{}
}

func msgJSONEqual(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("value is empty, want %s", want)
	}
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("decode got value %q: %v", string(got), err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatalf("decode want value %q: %v", want, err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("value = %s, want %s", string(got), want)
	}
}

func msgReplace(t *testing.T, s *Store, sid string, p MessagePage, op, value string) MessageReceipt {
	t.Helper()
	m := msgRequest(t, sid, p.CandidateID, p.TurnID, p.SelectionEpoch, p.Revision, op, "message.replace", value)
	b := msgBindingFor(sid)
	r, err := s.WriteMessage(context.Background(), m, b, b)
	if err != nil {
		t.Fatalf("replace %s/%s op=%s: %v", sid, p.CandidateID, op, err)
	}
	return r
}

func msgInitialize(t *testing.T, s *Store, sid string, p MessagePage, op, value string) MessageReceipt {
	t.Helper()
	m := msgRequest(t, sid, p.CandidateID, p.TurnID, p.SelectionEpoch, 0, op, "message.initialize", value)
	b := msgBindingFor(sid)
	r, err := s.WriteMessage(context.Background(), m, b, b)
	if err != nil {
		t.Fatalf("initialize %s/%s op=%s: %v", sid, p.CandidateID, op, err)
	}
	return r
}

func msgRawCount(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("raw count %q: %v", query, err)
	}
	return n
}

func TestMessageLegacyPagesRead(t *testing.T) {
	path := legacyMessageDB(t)
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer st.Close()
	turn20 := msgPages(t, st, "legacy", legacyTurn20ID)
	if len(turn20) != 2 {
		t.Fatalf("legacy turn20 pages = %d, want 2", len(turn20))
	}
	for i, p := range turn20 {
		if p.SessionID != "legacy" || p.TurnID != legacyTurn20ID || p.Revision != 0 || p.Origin != "snapshot" {
			t.Fatalf("legacy turn20 page[%d] = %+v", i, p)
		}
		if p.CandidateID == "" || p.CandidateID == turn20[1-i].CandidateID {
			t.Fatalf("same-text candidates alias: %q vs %q", p.CandidateID, turn20[1-i].CandidateID)
		}
		if p.Selected != (i == 0) {
			t.Fatalf("legacy selected page[%d] = %v", i, p.Selected)
		}
	}
	msgJSONEqual(t, turn20[0].Value, legacyCoins118)
	msgJSONEqual(t, turn20[1].Value, legacyCoins125)
	turn18 := msgPages(t, st, "legacy", 18)
	if len(turn18) != 1 || turn18[0].Origin != "snapshot" || turn18[0].Revision != 0 || !turn18[0].Selected {
		t.Fatalf("legacy turn18 pages = %+v", turn18)
	}
	msgJSONEqual(t, turn18[0].Value, legacyCoins100)
	for _, tc := range []struct {
		sid string
		tid int64
	}{
		{"other", 21},
		{"other", 22},
	} {
		pages := msgPages(t, st, tc.sid, tc.tid)
		if len(pages) != 1 || pages[0].Origin != "missing" || pages[0].Revision != 0 {
			t.Fatalf("legacy missing page %s/%d = %+v", tc.sid, tc.tid, pages)
		}
		msgJSONEqual(t, pages[0].Value, `{}`)
	}
	turns, err := st.ListTurns(context.Background(), "legacy")
	if err != nil || len(turns) != 20 {
		t.Fatalf("legacy turns changed after read: len=%d err=%v", len(turns), err)
	}
	assertLegacyLastTurn(t, turns[19], 0, legacyCoins118)
}

func TestMessageLegacyWriteReplayConflict(t *testing.T) {
	ctx := context.Background()
	path := legacyMessageDB(t)
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer st.Close()
	b := msgBindingFor("legacy")
	pages := msgPages(t, st, "legacy", legacyTurn20ID)
	p0, p1 := pages[0], pages[1]
	noInit := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 0, "leg-replace-no-init", "message.replace", `{"x":1}`)
	if _, err := st.WriteMessage(ctx, noInit, b, b); !errors.Is(err, ErrMessageInit) {
		t.Fatalf("replace before initialize = %v, want %v", err, ErrMessageInit)
	}
	mInit := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 0, "leg-init", "message.initialize", `{}`)
	r1, err := st.WriteMessage(ctx, mInit, b, b)
	if err != nil || r1.OperationID != "leg-init" || r1.Revision != 1 || r1.Origin != "stored" {
		t.Fatalf("initialize receipt = %+v err=%v", r1, err)
	}
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	p0 = msgByID(t, pages, p0.CandidateID)
	if p0.Origin != "stored" || p0.Revision != 1 {
		t.Fatalf("stored empty page = %+v", p0)
	}
	msgJSONEqual(t, p0.Value, `{}`)
	p1Now := msgByID(t, pages, p1.CandidateID)
	if p1Now.Origin != "snapshot" || p1Now.Revision != 0 {
		t.Fatalf("untouched same-text candidate = %+v", p1Now)
	}
	msgJSONEqual(t, p1Now.Value, legacyCoins125)
	replay, err := st.WriteMessage(ctx, mInit, b, b)
	if err != nil || replay != r1 {
		t.Fatalf("authorized replay = %+v err=%v, want %+v", replay, err, r1)
	}
	changed := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 0, "leg-init", "message.initialize", `{"changed":1}`)
	if _, err := st.WriteMessage(ctx, changed, b, b); !errors.Is(err, ErrMessageOperation) {
		t.Fatalf("reused op with new digest = %v, want %v", err, ErrMessageOperation)
	}
	intruder := b
	intruder.ActorID = "intruder"
	if _, err := st.WriteMessage(ctx, mInit, b, intruder); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("changed presented actor = %v, want %v", err, ErrMessageDenied)
	}
	mRep := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 1, "leg-rep", "message.replace", `{"v":2}`)
	r2, err := st.WriteMessage(ctx, mRep, b, b)
	if err != nil || r2.OperationID != "leg-rep" || r2.Revision != 2 {
		t.Fatalf("replace receipt = %+v err=%v", r2, err)
	}
	replay, err = st.WriteMessage(ctx, mInit, b, b)
	if err != nil || replay != r1 {
		t.Fatalf("replay after later write = %+v err=%v", replay, err)
	}
	conflict := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 1, "leg-conflict", "message.replace", `{"v":9}`)
	if _, err := st.WriteMessage(ctx, conflict, b, b); !errors.Is(err, ErrMessageConflict) {
		t.Fatalf("stale base revision = %v, want %v", err, ErrMessageConflict)
	}
	expired := b
	expired.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
	expReq := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, p0.SelectionEpoch, 2, "leg-expired", "message.replace", `{"v":3}`)
	if _, err := st.WriteMessage(ctx, expReq, expired, expired); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("expired binding = %v, want %v", err, ErrMessageDenied)
	}
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	msgJSONEqual(t, msgByID(t, pages, p0.CandidateID).Value, `{"v":2}`)
	turns, _ := st.ListTurns(ctx, "legacy")
	assertLegacyLastTurn(t, turns[19], 0, legacyCoins118)
	sess, _ := st.GetSession(ctx, "legacy")
	if sess == nil || sess.VarsJSON != legacyCoins118 {
		t.Fatalf("session vars changed by page write: %+v", sess)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, "legacy", legacyLastText, nil, "", "", "", ""); err != nil {
		t.Fatalf("append swipe on legacy last turn: %v", err)
	}
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	if len(pages) != 3 {
		t.Fatalf("legacy pages after append swipe = %+v", pages)
	}
	newSel := msgSelected(t, pages)
	if newSel.CandidateID == p0.CandidateID || newSel.CandidateID == p1.CandidateID {
		t.Fatalf("new candidate id %q collides with legacy snapshots %q/%q", newSel.CandidateID, p0.CandidateID, p1.CandidateID)
	}
	if newSel.Origin != "stored" || newSel.Revision != 1 || newSel.SelectionEpoch != p0.SelectionEpoch+1 || pages[0].SelectionEpoch != newSel.SelectionEpoch {
		t.Fatalf("new legacy swipe page = %+v", newSel)
	}
	msgJSONEqual(t, newSel.Value, `{}`)
	oldB := msgByID(t, pages, p1.CandidateID)
	if oldB.Origin != "snapshot" || oldB.Revision != 0 || oldB.Selected {
		t.Fatalf("legacy snapshot changed after new candidate: %+v", oldB)
	}
	msgJSONEqual(t, oldB.Value, legacyCoins125)
}

func TestMessageLegacySwipeSelectionEpochAndReopen(t *testing.T) {
	ctx := context.Background()
	path := legacyMessageDB(t)
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	pages := msgPages(t, st, "legacy", legacyTurn20ID)
	p0, p1 := pages[0], pages[1]
	oldEpochA, oldEpochB := p0.SelectionEpoch, p1.SelectionEpoch
	msgInitialize(t, st, "legacy", p0, "leg-a-init", `{"a":1}`)
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, legacyTurn20ID, 1); err != nil {
		t.Fatalf("switch legacy to B: %v", err)
	}
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	selB := msgSelected(t, pages)
	if selB.CandidateID != p1.CandidateID || selB.Origin != "snapshot" || selB.Revision != 0 {
		t.Fatalf("selected B = %+v", selB)
	}
	if selB.SelectionEpoch <= oldEpochB {
		t.Fatalf("B epoch = %d, want > %d", selB.SelectionEpoch, oldEpochB)
	}
	msgJSONEqual(t, selB.Value, legacyCoins125)
	b := msgBindingFor("legacy")
	staleA := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, oldEpochA, 1, "leg-a-while-b", "message.replace", `{"a":2}`)
	if _, err := st.WriteMessage(ctx, staleA, b, b); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("non-selected candidate write = %v, want %v", err, ErrMessageStale)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, legacyTurn20ID, 0); err != nil {
		t.Fatalf("switch legacy back to A: %v", err)
	}
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	selA := msgSelected(t, pages)
	if selA.CandidateID != p0.CandidateID || selA.Revision != 1 {
		t.Fatalf("reselected A = %+v", selA)
	}
	if selA.SelectionEpoch <= oldEpochA {
		t.Fatalf("A epoch after A-B-A = %d, want > %d", selA.SelectionEpoch, oldEpochA)
	}
	msgJSONEqual(t, selA.Value, `{"a":1}`)
	backOld := msgRequest(t, "legacy", p0.CandidateID, legacyTurn20ID, oldEpochA, 1, "leg-a-old-epoch", "message.replace", `{"a":3}`)
	if _, err := st.WriteMessage(ctx, backOld, b, b); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("old epoch after reselect = %v, want %v", err, ErrMessageStale)
	}
	msgReplace(t, st, "legacy", selA, "leg-a-new-epoch", `{"a":4}`)
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	if got := msgByID(t, pages, p1.CandidateID); got.Revision != 0 {
		t.Fatalf("candidate B revision changed: %+v", got)
	}
	msgJSONEqual(t, msgByID(t, pages, p1.CandidateID).Value, legacyCoins125)
	if err := st.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen legacy db: %v", err)
	}
	defer st.Close()
	pages = msgPages(t, st, "legacy", legacyTurn20ID)
	if len(pages) != 2 || pages[0].CandidateID != p0.CandidateID || pages[1].CandidateID != p1.CandidateID {
		t.Fatalf("candidate ids not stable across reopen: %+v", pages)
	}
	reopenedA := msgByID(t, pages, p0.CandidateID)
	if reopenedA.Origin != "stored" || reopenedA.Revision != 2 {
		t.Fatalf("reopened A = %+v", reopenedA)
	}
	msgJSONEqual(t, reopenedA.Value, `{"a":4}`)
	msgJSONEqual(t, msgByID(t, pages, p1.CandidateID).Value, legacyCoins125)
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_candidates WHERE session_id=? AND turn_id=?`, "legacy", legacyTurn20ID); got != 2 {
		t.Fatalf("legacy candidate rows = %d, want 2", got)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "legacy", legacyTurn20ID); got != 1 {
		t.Fatalf("legacy state rows = %d, want 1 stored row", got)
	}
	turns, _ := st.ListTurns(ctx, "legacy")
	assertLegacyLastTurn(t, turns[19], 0, legacyCoins118)
}

func msgAssertTableColumns(t *testing.T, s *Store, table string, want []string) {
	t.Helper()
	if got := msgRawCount(t, s, `SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name=?`, table); got != 1 {
		t.Fatalf("table %s missing", table)
	}
	rows, err := s.db.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info %s: %v", table, err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info rows %s: %v", table, err)
	}
	for _, col := range want {
		if !have[col] {
			t.Fatalf("table %s missing column %s (have %v)", table, col, have)
		}
	}
}

func TestMessageMigrationTablesIdempotent(t *testing.T) {
	path := legacyMessageDB(t)
	var firstIDs []string
	for round := 0; round < 2; round++ {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open legacy round %d: %v", round, err)
		}
		msgAssertTableColumns(t, st, "message_candidates", []string{"session_id", "turn_id", "slot", "candidate_id", "selection_epoch"})
		msgAssertTableColumns(t, st, "message_state", []string{"session_id", "turn_id", "candidate_id", "revision", "vars_json", "schema_version", "init_from"})
		msgAssertTableColumns(t, st, "message_receipts", []string{"session_id", "operation_id", "actor", "digest", "revision"})
		pages := msgPages(t, st, "legacy", legacyTurn20ID)
		if len(pages) != 2 {
			t.Fatalf("round %d legacy pages = %d, want 2", round, len(pages))
		}
		if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "legacy", legacyTurn20ID); got != 0 {
			t.Fatalf("round %d legacy turn20 pre-seeded state rows = %d, want 0", round, got)
		}
		if firstIDs == nil {
			firstIDs = []string{pages[0].CandidateID, pages[1].CandidateID}
		} else if pages[0].CandidateID != firstIDs[0] || pages[1].CandidateID != firstIDs[1] {
			t.Fatalf("round %d candidate ids drifted: %v vs %v", round, []string{pages[0].CandidateID, pages[1].CandidateID}, firstIDs)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close round %d: %v", round, err)
		}
	}
	fresh := filepath.Join(t.TempDir(), "fresh_messages.db")
	for round := 0; round < 2; round++ {
		st, err := Open(fresh)
		if err != nil {
			t.Fatalf("open fresh round %d: %v", round, err)
		}
		msgAssertTableColumns(t, st, "message_candidates", []string{"session_id", "turn_id", "slot", "candidate_id", "selection_epoch"})
		msgAssertTableColumns(t, st, "message_state", []string{"session_id", "turn_id", "candidate_id", "revision", "vars_json", "schema_version", "init_from"})
		msgAssertTableColumns(t, st, "message_receipts", []string{"session_id", "operation_id", "actor", "digest", "revision"})
		if err := st.Close(); err != nil {
			t.Fatalf("close fresh round %d: %v", round, err)
		}
	}
}

func TestMessageNewPagesIndependentState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "new_messages.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSessionWithSwipes(ctx, "s1", "card-a", "新页会话", []string{"开场甲", "开场乙"}, 0, legacyCoins7); err != nil {
		t.Fatalf("CreateSessionWithSwipes: %v", err)
	}
	turns, err := st.ListTurns(ctx, "s1")
	if err != nil || len(turns) != 1 {
		t.Fatalf("opening turns = %d err=%v", len(turns), err)
	}
	tid := turns[0].ID
	pages := msgPages(t, st, "s1", tid)
	if len(pages) != 2 || pages[0].CandidateID == pages[1].CandidateID {
		t.Fatalf("opening pages = %+v", pages)
	}
	for i, p := range pages {
		if p.SessionID != "s1" || p.TurnID != tid || p.Revision != 1 || p.SelectionEpoch != 1 || p.Origin != "stored" {
			t.Fatalf("opening page[%d] = %+v", i, p)
		}
		if p.Selected != (i == 0) {
			t.Fatalf("opening selected page[%d] = %v", i, p.Selected)
		}
		msgJSONEqual(t, p.Value, `{}`)
	}
	msgReplace(t, st, "s1", pages[0], "open-a", `{"page":1}`)
	pages = msgPages(t, st, "s1", tid)
	if pages[0].Revision != 2 {
		t.Fatalf("opening A revision = %d", pages[0].Revision)
	}
	msgJSONEqual(t, pages[0].Value, `{"page":1}`)
	if pages[1].Revision != 1 || pages[1].Origin != "stored" {
		t.Fatalf("opening B mutated: %+v", pages[1])
	}
	msgJSONEqual(t, pages[1].Value, `{}`)
	sess, err := st.GetSession(ctx, "s1")
	if err != nil || sess.VarsJSON != legacyCoins7 {
		t.Fatalf("session vars changed by page write: %+v err=%v", sess, err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "回答一", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	pages = msgPages(t, st, "s1", t1.ID)
	if len(pages) != 1 {
		t.Fatalf("appended page count = %d", len(pages))
	}
	p := pages[0]
	if p.Revision != 1 || p.SelectionEpoch != 1 || p.Origin != "stored" || !p.Selected {
		t.Fatalf("appended page = %+v", p)
	}
	msgJSONEqual(t, p.Value, `{}`)
	b := msgBindingFor("s1")
	initNew := msgRequest(t, "s1", p.CandidateID, t1.ID, p.SelectionEpoch, 0, "bad-init", "message.initialize", `{"x":1}`)
	if _, err := st.WriteMessage(ctx, initNew, b, b); !errors.Is(err, ErrMessageConflict) {
		t.Fatalf("initialize on revision-1 page = %v, want %v", err, ErrMessageConflict)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, "s1", "回答一", nil, "", "", legacyCoins125, ""); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	pages = msgPages(t, st, "s1", t1.ID)
	if len(pages) != 2 {
		t.Fatalf("same-text pages = %d, want 2", len(pages))
	}
	old := msgByID(t, pages, p.CandidateID)
	if old.Revision != 1 || old.Origin != "stored" || old.Selected {
		t.Fatalf("old same-text page = %+v", old)
	}
	msgJSONEqual(t, old.Value, `{}`)
	sel := msgSelected(t, pages)
	if sel.CandidateID == p.CandidateID || sel.Revision != 1 || sel.SelectionEpoch != p.SelectionEpoch+1 || old.SelectionEpoch != sel.SelectionEpoch || sel.Origin != "stored" {
		t.Fatalf("new same-text page = %+v", sel)
	}
	msgJSONEqual(t, sel.Value, `{}`)
}

func TestMessageSelectionEpochAndForkGuard(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "epoch_messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSession(ctx, "s1", "card-a", "代次", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "答A", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	pA := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	epochA1 := pA.SelectionEpoch
	msgReplace(t, st, "s1", pA, "set-a", `{"c":118}`)
	if _, err := st.AppendTurnSwipeWithState(ctx, "s1", "答B", nil, "", "", "", ""); err != nil {
		t.Fatalf("append swipe: %v", err)
	}
	pages := msgPages(t, st, "s1", t1.ID)
	if len(pages) != 2 {
		t.Fatalf("pages after swipe = %d", len(pages))
	}
	pAnow := msgByID(t, pages, pA.CandidateID)
	if pAnow.Selected || pAnow.Revision != 2 {
		t.Fatalf("A after append swipe = %+v", pAnow)
	}
	msgJSONEqual(t, pAnow.Value, `{"c":118}`)
	pB := msgSelected(t, pages)
	if pB.CandidateID == pA.CandidateID || pB.Revision != 1 {
		t.Fatalf("B page = %+v", pB)
	}
	b := msgBindingFor("s1")
	oldA := msgRequest(t, "s1", pA.CandidateID, t1.ID, epochA1, 2, "a-old-epoch", "message.replace", `{"c":1}`)
	if _, err := st.WriteMessage(ctx, oldA, b, b); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("old A while B selected = %v, want %v", err, ErrMessageStale)
	}
	msgReplace(t, st, "s1", pB, "set-b", `{"c":125}`)
	turns, err := st.ListTurns(ctx, "s1")
	if err != nil || len(turns) < 1 {
		t.Fatalf("ListTurns: %v", err)
	}
	pOpen := msgSelected(t, msgPages(t, st, "s1", turns[0].ID))
	forkReq := msgRequest(t, "s1", pOpen.CandidateID, turns[0].ID, pOpen.SelectionEpoch, pOpen.Revision, "old-floor", "message.replace", `{"x":1}`)
	if _, err := st.WriteMessage(ctx, forkReq, b, b); !errors.Is(err, ErrMessageFork) {
		t.Fatalf("non-tail write = %v, want %v", err, ErrMessageFork)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, 0); err != nil {
		t.Fatalf("switch to A: %v", err)
	}
	selA := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	if selA.CandidateID != pA.CandidateID || selA.Revision != 2 || selA.SelectionEpoch <= epochA1 {
		t.Fatalf("reselected A = %+v (old epoch %d)", selA, epochA1)
	}
	msgJSONEqual(t, selA.Value, `{"c":118}`)
	backOld := msgRequest(t, "s1", pA.CandidateID, t1.ID, epochA1, 2, "a-old-epoch-2", "message.replace", `{"c":9}`)
	if _, err := st.WriteMessage(ctx, backOld, b, b); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("old epoch after A-B-A = %v, want %v", err, ErrMessageStale)
	}
	msgReplace(t, st, "s1", selA, "set-a2", `{"c":119}`)
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, 1); err != nil {
		t.Fatalf("switch to B: %v", err)
	}
	selB := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	if selB.CandidateID != pB.CandidateID || selB.Revision != 2 {
		t.Fatalf("B after cycle = %+v", selB)
	}
	msgJSONEqual(t, selB.Value, `{"c":125}`)
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, 0); err != nil {
		t.Fatalf("second switch to A: %v", err)
	}
	selA2 := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	if selA2.SelectionEpoch <= selA.SelectionEpoch || selA2.Revision != 3 {
		t.Fatalf("second reselected A = %+v (prev epoch %d)", selA2, selA.SelectionEpoch)
	}
}

func TestMessageCrossSessionIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "cross_messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	for _, sid := range []string{"sessA", "sessB"} {
		if _, err := st.CreateSession(ctx, sid, "card-a", "跨局", "开场", legacyCoins7); err != nil {
			t.Fatalf("CreateSession %s: %v", sid, err)
		}
		if _, err := st.AppendTurn(ctx, sid, "assistant", "楼 "+sid, ""); err != nil {
			t.Fatalf("AppendTurn %s: %v", sid, err)
		}
	}
	pA := msgSelected(t, msgPages(t, st, "sessA", msgLastTurnID(t, st, "sessA")))
	pB := msgSelected(t, msgPages(t, st, "sessB", msgLastTurnID(t, st, "sessB")))
	// A used host operation id cannot be rebound to a different session.
	msgReplace(t, st, "sessA", pA, "shared-op", `{"who":"A"}`)
	rebound := msgRequest(t, "sessB", pB.CandidateID, pB.TurnID, pB.SelectionEpoch, pB.Revision, "shared-op", "message.replace", `{"who":"B"}`)
	bb := msgBindingFor("sessB")
	if _, err := st.WriteMessage(ctx, rebound, bb, bb); !errors.Is(err, ErrMessageOperation) {
		t.Fatalf("rebound operation id: %v", err)
	}
	msgReplace(t, st, "sessB", pB, "fresh-op", `{"who":"B"}`)
	bA := msgBindingFor("sessA")
	bB := msgBindingFor("sessB")
	pagesB := msgPages(t, st, "sessB", pB.TurnID)
	pB = msgSelected(t, pagesB)
	cross := msgRequest(t, "sessB", pB.CandidateID, pB.TurnID, pB.SelectionEpoch, pB.Revision, "cross-op", "message.replace", `{"who":"hack"}`)
	if _, err := st.WriteMessage(ctx, cross, bA, bA); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("session A binding writing session B = %v, want %v", err, ErrMessageDenied)
	}
	if _, err := st.WriteMessage(ctx, cross, bB, bA); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("mismatched presented binding = %v, want %v", err, ErrMessageDenied)
	}
	pagesB = msgPages(t, st, "sessB", pB.TurnID)
	if len(pagesB) != 1 || pagesB[0].Revision != 2 {
		t.Fatalf("session B mutated by cross-session attempt: %+v", pagesB)
	}
	msgJSONEqual(t, pagesB[0].Value, `{"who":"B"}`)
	pagesA := msgPages(t, st, "sessA", pA.TurnID)
	msgJSONEqual(t, pagesA[0].Value, `{"who":"A"}`)
}

func msgLastTurnID(t *testing.T, s *Store, sid string) int64 {
	t.Helper()
	turns, err := s.ListTurns(context.Background(), sid)
	if err != nil || len(turns) == 0 {
		t.Fatalf("ListTurns %s: len=%d err=%v", sid, len(turns), err)
	}
	return turns[len(turns)-1].ID
}

func TestMessageConcurrentWriteOnlyOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent_messages.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer s1.Close()
	if _, err := s1.CreateSession(ctx, "s1", "card-a", "竞写", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := s1.AppendTurn(ctx, "s1", "assistant", "终楼", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	p := msgSelected(t, msgPages(t, s1, "s1", t1.ID))
	cid := p.CandidateID
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer s2.Close()
	b1, b2 := msgBindingFor("s1"), msgBindingFor("s1")
	for round := 0; round < 4; round++ {
		base := p.Revision
		m1 := msgRequest(t, "s1", cid, t1.ID, p.SelectionEpoch, base, fmt.Sprintf("race-%d-1", round), "message.replace", fmt.Sprintf(`{"round":%d,"winner":1}`, round))
		m2 := msgRequest(t, "s1", cid, t1.ID, p.SelectionEpoch, base, fmt.Sprintf("race-%d-2", round), "message.replace", fmt.Sprintf(`{"round":%d,"winner":2}`, round))
		start := make(chan struct{})
		var wg sync.WaitGroup
		var r1, r2 MessageReceipt
		var e1, e2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			r1, e1 = s1.WriteMessage(ctx, m1, b1, b1)
		}()
		go func() {
			defer wg.Done()
			<-start
			r2, e2 = s2.WriteMessage(ctx, m2, b2, b2)
		}()
		close(start)
		wg.Wait()
		wins := 0
		winnerValue := ""
		if e1 == nil {
			wins++
			if r1.Revision != base+1 {
				t.Fatalf("round %d writer1 revision = %d, want %d", round, r1.Revision, base+1)
			}
			winnerValue = fmt.Sprintf(`{"round":%d,"winner":1}`, round)
		} else if !errors.Is(e1, ErrMessageConflict) {
			t.Fatalf("round %d writer1 error = %v, want conflict", round, e1)
		}
		if e2 == nil {
			wins++
			if r2.Revision != base+1 {
				t.Fatalf("round %d writer2 revision = %d, want %d", round, r2.Revision, base+1)
			}
			winnerValue = fmt.Sprintf(`{"round":%d,"winner":2}`, round)
		} else if !errors.Is(e2, ErrMessageConflict) {
			t.Fatalf("round %d writer2 error = %v, want conflict", round, e2)
		}
		if wins != 1 {
			t.Fatalf("round %d concurrent successes = %d (e1=%v e2=%v), want exactly 1", round, wins, e1, e2)
		}
		pages := msgPages(t, s1, "s1", t1.ID)
		if len(pages) != 1 || pages[0].Revision != base+1 || pages[0].CandidateID != cid {
			t.Fatalf("round %d final page = %+v", round, pages)
		}
		msgJSONEqual(t, pages[0].Value, winnerValue)
		if got := msgRawCount(t, s1, `SELECT COUNT(1) FROM message_receipts WHERE session_id=?`, "s1"); got != round+1 {
			t.Fatalf("round %d receipts = %d, want %d", round, got, round+1)
		}
		p = pages[0]
	}
	if got := msgRawCount(t, s1, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "s1", t1.ID); got != 1 {
		t.Fatalf("state rows after races = %d, want 1", got)
	}
}

func TestMessageReorderLastFloor(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "reorder_messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSession(ctx, "s1", "card-a", "换序", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "同文", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.AppendTurnSwipeWithState(ctx, "s1", "同文", nil, "", "", "", ""); err != nil {
			t.Fatalf("append same-text swipe %d: %v", i, err)
		}
	}
	pages := msgPages(t, st, "s1", t1.ID)
	if len(pages) != 3 || len(msgDistinctIDs(pages)) != 3 {
		t.Fatalf("same-text pages = %+v", pages)
	}
	id0, id1, id2 := pages[0].CandidateID, pages[1].CandidateID, pages[2].CandidateID
	for slot, want := range []struct{ id, val string }{{"set-a", `{"id":"A"}`}, {"set-b", `{"id":"B"}`}, {"set-c", `{"id":"C"}`}} {
		if _, _, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, slot); err != nil {
			t.Fatalf("switch slot %d: %v", slot, err)
		}
		msgReplace(t, st, "s1", msgSelected(t, msgPages(t, st, "s1", t1.ID)), want.id, want.val)
	}
	pages = msgPages(t, st, "s1", t1.ID)
	selected := msgSelected(t, pages)
	if selected.CandidateID != id2 || selected.SelectionEpoch <= 1 {
		t.Fatalf("selected after switches = %+v", selected)
	}
	order := []string{id2, id0, id1}
	if err := st.ReorderMessagePages(ctx, "s1", t1.ID, selected.SelectionEpoch-1, order); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("stale-epoch reorder = %v, want %v", err, ErrMessageStale)
	}
	badOrders := map[string][]string{
		"duplicate": {id2, id2, id0},
		"missing":   {id2, id0},
		"extra":     {id2, id0, id1, "ghost"},
	}
	for name, bad := range badOrders {
		if err := st.ReorderMessagePages(ctx, "s1", t1.ID, selected.SelectionEpoch, bad); err == nil {
			t.Fatalf("invalid reorder %s accepted", name)
		}
	}
	pages = msgPages(t, st, "s1", t1.ID)
	if pages[0].CandidateID != id0 || pages[1].CandidateID != id1 || pages[2].CandidateID != id2 {
		t.Fatalf("order changed by rejected reorder: %+v", pages)
	}
	turns, err := st.ListTurns(ctx, "s1")
	if err != nil || len(turns) < 2 {
		t.Fatalf("ListTurns: len=%d err=%v", len(turns), err)
	}
	pOpen := msgSelected(t, msgPages(t, st, "s1", turns[0].ID))
	if err := st.ReorderMessagePages(ctx, "s1", turns[0].ID, pOpen.SelectionEpoch, []string{pOpen.CandidateID}); !errors.Is(err, ErrMessageFork) {
		t.Fatalf("non-tail reorder = %v, want %v", err, ErrMessageFork)
	}
	if err := st.ReorderMessagePages(ctx, "s1", t1.ID, selected.SelectionEpoch, order); err != nil {
		t.Fatalf("valid reorder: %v", err)
	}
	pages = msgPages(t, st, "s1", t1.ID)
	if pages[0].CandidateID != id2 || pages[1].CandidateID != id0 || pages[2].CandidateID != id1 {
		t.Fatalf("reordered slots = %+v", pages)
	}
	if sel := msgSelected(t, pages); sel.CandidateID != id2 || sel.Revision != 2 {
		t.Fatalf("selected identity after reorder = %+v", sel)
	}
	for id, val := range map[string]string{id0: `{"id":"A"}`, id1: `{"id":"B"}`, id2: `{"id":"C"}`} {
		p := msgByID(t, pages, id)
		if p.Revision != 2 {
			t.Fatalf("page %s revision after reorder = %d", id, p.Revision)
		}
		msgJSONEqual(t, p.Value, val)
	}
}

func msgDistinctIDs(pages []MessagePage) map[string]bool {
	out := map[string]bool{}
	for _, p := range pages {
		out[p.CandidateID] = true
	}
	return out
}

func TestMessageEditAndReplaceInvalidateIdentity(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "edit_messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSession(ctx, "s1", "card-a", "编辑", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "原始正文", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	p := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	msgReplace(t, st, "s1", p, "op-old", `{"old":1}`)
	if _, err := st.UpdateTurnContent(ctx, t1.ID, "改写后的正文"); err != nil {
		t.Fatalf("UpdateTurnContent: %v", err)
	}
	pages := msgPages(t, st, "s1", t1.ID)
	if len(pages) != 1 || pages[0].CandidateID == p.CandidateID {
		t.Fatalf("edited page identity = %+v (old %+v)", pages, p)
	}
	newP := pages[0]
	if newP.Revision != 1 || newP.Origin != "stored" || !newP.Selected {
		t.Fatalf("edited page = %+v", newP)
	}
	msgJSONEqual(t, newP.Value, `{}`)
	b := msgBindingFor("s1")
	oldReq := msgRequest(t, "s1", p.CandidateID, t1.ID, p.SelectionEpoch, p.Revision, "late-old", "message.replace", `{"late":1}`)
	if _, err := st.WriteMessage(ctx, oldReq, b, b); !errors.Is(err, ErrMessageStale) && !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("old identity write after edit = %v", err)
	}
	oldReplay := msgRequest(t, "s1", p.CandidateID, t1.ID, p.SelectionEpoch, p.Revision, "op-old", "message.replace", `{"old":1}`)
	if _, err := st.WriteMessage(ctx, oldReplay, b, b); err == nil {
		t.Fatalf("old operation replayed after edit")
	}
	msgReplace(t, st, "s1", newP, "new-after-edit", `{"new":1}`)
	t2, err := st.AppendTurn(ctx, "s1", "assistant", "候选甲", "")
	if err != nil {
		t.Fatalf("AppendTurn t2: %v", err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, "s1", "候选乙", nil, "", "", "", ""); err != nil {
		t.Fatalf("append swipe t2: %v", err)
	}
	pages = msgPages(t, st, "s1", t2.ID)
	if len(pages) != 2 {
		t.Fatalf("t2 pages = %d", len(pages))
	}
	oldIDs := map[string]bool{pages[0].CandidateID: true, pages[1].CandidateID: true}
	oldSel := msgSelected(t, pages)
	msgReplace(t, st, "s1", oldSel, "swipe-state", `{"swipe":"keep"}`)
	if _, _, err := st.ReplaceTurnSwipes(ctx, t2.ID, []string{"全新甲", "全新乙"}, 0); err != nil {
		t.Fatalf("ReplaceTurnSwipes: %v", err)
	}
	pages = msgPages(t, st, "s1", t2.ID)
	if len(pages) != 2 {
		t.Fatalf("replaced t2 pages = %d", len(pages))
	}
	for i, p := range pages {
		if oldIDs[p.CandidateID] {
			t.Fatalf("replace reused old candidate id %q", p.CandidateID)
		}
		if p.Revision != 1 || p.Origin != "stored" || p.Selected != (i == 0) {
			t.Fatalf("replaced page[%d] = %+v", i, p)
		}
		msgJSONEqual(t, p.Value, `{}`)
	}
	replacedOld := msgRequest(t, "s1", oldSel.CandidateID, t2.ID, oldSel.SelectionEpoch, 2, "late-swipe", "message.replace", `{"late":2}`)
	if _, err := st.WriteMessage(ctx, replacedOld, b, b); !errors.Is(err, ErrMessageStale) && !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("old swipe identity write after replace = %v", err)
	}
}

func TestMessageForkReopenIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fork_messages.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.CreateSession(ctx, "src", "card-a", "分支", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "src", "assistant", "分支末楼", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	p := msgSelected(t, msgPages(t, st, "src", t1.ID))
	msgReplace(t, st, "src", p, "src-set", `{"coins":77}`)
	if _, err := st.ForkSession(ctx, "fork", "src", t1.ID); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	forkTid := msgLastTurnID(t, st, "fork")
	if forkTid == t1.ID {
		t.Fatalf("fork reused source turn id %d", forkTid)
	}
	fPages := msgPages(t, st, "fork", forkTid)
	if len(fPages) != 1 {
		t.Fatalf("fork pages = %+v", fPages)
	}
	fp := fPages[0]
	if fp.CandidateID == p.CandidateID || fp.Origin != "stored" || !fp.Selected || fp.Revision < 1 {
		t.Fatalf("fork page identity/state = %+v (source %+v)", fp, p)
	}
	msgJSONEqual(t, fp.Value, `{"coins":77}`)
	bSrc := msgBindingFor("src")
	cross := msgRequest(t, "fork", fp.CandidateID, forkTid, fp.SelectionEpoch, fp.Revision, "fork-cross", "message.replace", `{"coins":1}`)
	if _, err := st.WriteMessage(ctx, cross, bSrc, bSrc); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("source binding writing fork = %v, want %v", err, ErrMessageDenied)
	}
	msgReplace(t, st, "fork", fp, "fork-set", `{"coins":88}`)
	srcPages := msgPages(t, st, "src", t1.ID)
	if srcPages[0].CandidateID != p.CandidateID || srcPages[0].Revision != 2 {
		t.Fatalf("source page mutated through fork: %+v", srcPages)
	}
	msgJSONEqual(t, srcPages[0].Value, `{"coins":77}`)
	fp = msgSelected(t, msgPages(t, st, "fork", forkTid))
	forkOp := msgRequest(t, "fork", fp.CandidateID, forkTid, fp.SelectionEpoch, fp.Revision, "src-set", "message.replace", `{"coins":89}`)
	bFork := msgBindingFor("fork")
	if _, err := st.WriteMessage(ctx, forkOp, bFork, bFork); !errors.Is(err, ErrMessageOperation) {
		t.Fatalf("rebound source op: %v", err)
	}
	forkOp.OperationID = "fork-fresh"
	rFork, err := st.WriteMessage(ctx, forkOp, bFork, bFork)
	if err != nil || rFork.Revision != fp.Revision+1 || rFork.Origin != "stored" {
		t.Fatalf("fork fresh operation = %+v err=%v", rFork, err)
	}
	srcPages = msgPages(t, st, "src", t1.ID)
	msgJSONEqual(t, srcPages[0].Value, `{"coins":77}`)
	if err := st.Close(); err != nil {
		t.Fatalf("close before reopen: %v", err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	fPages = msgPages(t, st, "fork", forkTid)
	if len(fPages) != 1 || fPages[0].Revision != rFork.Revision || fPages[0].CandidateID != fp.CandidateID {
		t.Fatalf("fork after reopen = %+v", fPages)
	}
	msgJSONEqual(t, fPages[0].Value, `{"coins":89}`)
	srcPages = msgPages(t, st, "src", t1.ID)
	if len(srcPages) != 1 || srcPages[0].CandidateID != p.CandidateID || srcPages[0].Revision != 2 {
		t.Fatalf("source after reopen = %+v", srcPages)
	}
	msgJSONEqual(t, srcPages[0].Value, `{"coins":77}`)
}

func TestMessageDeleteAndTruncateNegative(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "delete_messages.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.CreateSession(ctx, "s1", "card-a", "删除", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "一楼", "")
	if err != nil {
		t.Fatalf("AppendTurn t1: %v", err)
	}
	t2, err := st.AppendTurn(ctx, "s1", "assistant", "二楼", "")
	if err != nil {
		t.Fatalf("AppendTurn t2: %v", err)
	}
	p2 := msgSelected(t, msgPages(t, st, "s1", t2.ID))
	r2 := msgReplace(t, st, "s1", p2, "del-op", `{"keep":1}`)
	if err := st.DeleteTurn(ctx, t2.ID, false); err != nil {
		t.Fatalf("DeleteTurn t2: %v", err)
	}
	pages, err := st.MessagePages(ctx, "s1", t2.ID)
	if err == nil && len(pages) != 0 {
		t.Fatalf("deleted turn pages remain: %+v", pages)
	}
	b := msgBindingFor("s1")
	late := msgRequest(t, "s1", p2.CandidateID, t2.ID, p2.SelectionEpoch, r2.Revision, "late-del", "message.replace", `{"late":1}`)
	if _, err := st.WriteMessage(ctx, late, b, b); !errors.Is(err, ErrMessageStale) && !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("late write to deleted turn = %v", err)
	}
	replayOld := msgRequest(t, "s1", p2.CandidateID, t2.ID, p2.SelectionEpoch, 1, "del-op", "message.replace", `{"keep":1}`)
	if _, err := st.WriteMessage(ctx, replayOld, b, b); err == nil {
		t.Fatalf("deleted page operation replayed")
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "s1", t2.ID); got != 0 {
		t.Fatalf("deleted turn state rows = %d, want 0", got)
	}
	if pages := msgPages(t, st, "s1", t1.ID); len(pages) != 1 || pages[0].Origin != "stored" || pages[0].Revision != 1 {
		t.Fatalf("sibling turn pages damaged: %+v", pages)
	}
	if _, err := st.CreateSession(ctx, "s2", "card-a", "截断", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	tr1, err := st.AppendTurn(ctx, "s2", "assistant", "甲", "")
	if err != nil {
		t.Fatalf("AppendTurn tr1: %v", err)
	}
	tr2, err := st.AppendTurn(ctx, "s2", "assistant", "乙", "")
	if err != nil {
		t.Fatalf("AppendTurn tr2: %v", err)
	}
	q2 := msgSelected(t, msgPages(t, st, "s2", tr2.ID))
	msgReplace(t, st, "s2", q2, "tr-set", `{"tr":2}`)
	if err := st.DeleteTurn(ctx, tr1.ID, true); err != nil {
		t.Fatalf("truncate from tr1: %v", err)
	}
	pages, err = st.MessagePages(ctx, "s2", tr2.ID)
	if err == nil && len(pages) != 0 {
		t.Fatalf("truncated turn pages remain: %+v", pages)
	}
	b2 := msgBindingFor("s2")
	lateTr := msgRequest(t, "s2", q2.CandidateID, tr2.ID, q2.SelectionEpoch, 2, "late-tr", "message.replace", `{"tr":3}`)
	if _, err := st.WriteMessage(ctx, lateTr, b2, b2); !errors.Is(err, ErrMessageStale) && !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("late write to truncated turn = %v", err)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "s2", tr2.ID); got != 0 {
		t.Fatalf("truncated turn state rows = %d, want 0", got)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	if pages, err := st.MessagePages(ctx, "s1", t2.ID); err == nil && len(pages) != 0 {
		t.Fatalf("deleted pages resurrected after reopen: %+v", pages)
	}
	bAfter := msgBindingFor("s1")
	lateAfter := msgRequest(t, "s1", p2.CandidateID, t2.ID, p2.SelectionEpoch, r2.Revision, "late-after-reopen", "message.replace", `{"late":9}`)
	if _, err := st.WriteMessage(ctx, lateAfter, bAfter, bAfter); !errors.Is(err, ErrMessageStale) && !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("late write after reopen = %v", err)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=?`, "s1", t2.ID); got != 0 {
		t.Fatalf("deleted turn state resurrected: %d", got)
	}
}

func TestMessageFaultAtStateWriteLeavesNoReceipt(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "fault_state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSession(ctx, "s1", "card-a", "故障写入", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "楼", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	p := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	for _, stmt := range []string{
		`CREATE TRIGGER fault_state_ins BEFORE INSERT ON message_state WHEN NEW.revision >= 2 BEGIN SELECT RAISE(ABORT, 'inject state failure'); END`,
		`CREATE TRIGGER fault_state_upd BEFORE UPDATE ON message_state WHEN NEW.revision >= 2 BEGIN SELECT RAISE(ABORT, 'inject state failure'); END`,
	} {
		if _, err := st.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install fault trigger: %v", err)
		}
	}
	b := msgBindingFor("s1")
	m := msgRequest(t, "s1", p.CandidateID, t1.ID, p.SelectionEpoch, p.Revision, "fault-state", "message.replace", `{"v":1}`)
	if _, err := st.WriteMessage(ctx, m, b, b); err == nil {
		t.Fatalf("write succeeded despite injected state failure")
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_receipts WHERE session_id=?`, "s1"); got != 0 {
		t.Fatalf("receipt rows after failed write = %d, want 0", got)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=? AND revision>=2`, "s1", t1.ID); got != 0 {
		t.Fatalf("partial state rows after failed write = %d", got)
	}
	pages := msgPages(t, st, "s1", t1.ID)
	if len(pages) != 1 || pages[0].Revision != p.Revision {
		t.Fatalf("page after failed state write = %+v", pages)
	}
	msgJSONEqual(t, pages[0].Value, `{}`)
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fault_state_ins`); err != nil {
		t.Fatalf("drop insert trigger: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fault_state_upd`); err != nil {
		t.Fatalf("drop update trigger: %v", err)
	}
	r, err := st.WriteMessage(ctx, m, b, b)
	if err != nil || r.Revision != p.Revision+1 {
		t.Fatalf("retry after trigger removal = %+v err=%v", r, err)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_receipts WHERE session_id=? AND operation_id='fault-state'`, "s1"); got != 1 {
		t.Fatalf("receipt rows after retry = %d, want 1", got)
	}
}

func TestMessageFaultAtReceiptInsertRollsBackState(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "fault_receipt.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.CreateSession(ctx, "s1", "card-a", "故障回执", "开场", legacyCoins7); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t1, err := st.AppendTurn(ctx, "s1", "assistant", "楼", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	p := msgSelected(t, msgPages(t, st, "s1", t1.ID))
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fault_receipt BEFORE INSERT ON message_receipts BEGIN SELECT RAISE(ABORT, 'inject receipt failure'); END`); err != nil {
		t.Fatalf("install receipt fault trigger: %v", err)
	}
	b := msgBindingFor("s1")
	m := msgRequest(t, "s1", p.CandidateID, t1.ID, p.SelectionEpoch, p.Revision, "fault-receipt", "message.replace", `{"v":1}`)
	if _, err := st.WriteMessage(ctx, m, b, b); err == nil {
		t.Fatalf("write succeeded despite injected receipt failure")
	}
	pages := msgPages(t, st, "s1", t1.ID)
	if len(pages) != 1 || pages[0].CandidateID != p.CandidateID || pages[0].Revision != p.Revision || pages[0].Origin != "stored" {
		t.Fatalf("page after failed receipt write = %+v", pages)
	}
	msgJSONEqual(t, pages[0].Value, `{}`)
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_state WHERE session_id=? AND turn_id=? AND revision>=2`, "s1", t1.ID); got != 0 {
		t.Fatalf("half-written state after failed receipt = %d rows", got)
	}
	if got := msgRawCount(t, st, `SELECT COUNT(1) FROM message_receipts WHERE session_id=?`, "s1"); got != 0 {
		t.Fatalf("receipt rows after failed insert = %d, want 0", got)
	}
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fault_receipt`); err != nil {
		t.Fatalf("drop receipt trigger: %v", err)
	}
	r, err := st.WriteMessage(ctx, m, b, b)
	if err != nil || r.Revision != p.Revision+1 {
		t.Fatalf("retry after trigger removal = %+v err=%v", r, err)
	}
	pages = msgPages(t, st, "s1", t1.ID)
	if pages[0].Revision != p.Revision+1 {
		t.Fatalf("retried page = %+v", pages)
	}
	msgJSONEqual(t, pages[0].Value, `{"v":1}`)
}
