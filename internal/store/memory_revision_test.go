package store

import (
	"context"
	"errors"
	"testing"
)

func TestMemoryRevisionIsolation(t *testing.T) {
	s := openRollupTestStore(t)
	ctx := context.Background()
	for _, sid := range []string{"a", "b"} {
		if _, e := s.CreateSession(ctx, sid, "card", "story", "", "{}"); e != nil {
			t.Fatal(e)
		}
	}
	turns := appendRollupTurns(t, s, "a", 4)
	m, e := s.AddMemory(ctx, "card", "fact", "dislikes coffee")
	if e != nil {
		t.Fatal(e)
	}
	change := func(rev int, action, value string, want error) {
		t.Helper()
		err := s.ReviseMemory(ctx, MemoryChange{SessionID: "a", ID: m.ID, Revision: rev, Action: action, Content: value, Reason: "new evidence"})
		if !errors.Is(err, want) {
			t.Fatalf("%s: %v", action, err)
		}
	}
	check := func(sid, q, want string) {
		t.Helper()
		ms, err := s.SearchMemoriesVisible(ctx, "card", sid, q, 10)
		if err != nil || (want == "" && len(ms) != 0) || (want != "" && (len(ms) != 1 || ms[0].Content != want)) {
			t.Fatalf("%s: %v %v", sid, ms, err)
		}
	}
	change(0, "replace", "likes coffee", nil)
	change(0, "hide", "", ErrTurnConflict)
	check("a", "dislikes", "")
	check("b", "dislikes", "dislikes coffee")
	check("a", "likes", "likes coffee")
	change(1, "lock", "", nil)
	change(2, "replace", "decaf", ErrTurnConflict)
	change(2, "hide", "", ErrTurnConflict)
	if ok, _ := s.DeleteMemoryForSession(ctx, "card", "b", m.ID); ok {
		t.Fatal("shared locked memory deleted")
	}
	if _, e = s.ForkSession(ctx, "fork", "a", turns[len(turns)-1].ID); e != nil {
		t.Fatal(e)
	}
	check("fork", "likes", "likes coffee")
	if _, e = s.ForkSession(ctx, "early", "a", turns[1].ID); e != nil {
		t.Fatal(e)
	}
	check("early", "dislikes", "dislikes coffee")
	change(2, "unlock", "", nil)
	change(3, "replace", "daily coffee", nil)
	check("a", "daily", "daily coffee")
	change(4, "hide", "", nil)
	if items, e := s.ManagedMemories(ctx, "card", "a", "daily", 10, true); e != nil || len(items) != 1 || !items[0].Hidden {
		t.Fatal("hidden item inaccessible to manager", items, e)
	}
	check("a", "coffee", "")
	check("fork", "likes", "likes coffee")
	change(5, "undo", "", nil)
	check("a", "daily", "daily coffee")
	change(6, "undo", "", nil)
	check("a", "likes", "likes coffee")
	change(7, "undo", "", nil)
	check("a", "dislikes", "dislikes coffee")
	change(8, "undo", "", ErrTurnConflict)
}

func TestMemoryRevisionOldForgetAcrossSwipe(t *testing.T) {
	s := openRollupTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if _, e := s.CreateSession(ctx, id, "card", "s", "", "{}"); e != nil {
			t.Fatal(e)
		}
	}
	turns := appendRollupTurns(t, s, "a", 4)
	target, e := s.AddMemoryWithSource(ctx, "card", "fact", "original", "a", turns[0].ID)
	if e != nil {
		t.Fatal(e)
	}
	act := func(sid string, id int64, rev int, action string) error {
		return s.ReviseMemory(ctx, MemoryChange{SessionID: sid, ID: id, Revision: rev, Action: action, Content: "revised", Reason: "story"})
	}
	if !errors.Is(act("b", target.ID, 0, "lock"), ErrTurnConflict) {
		t.Fatal("wrong owner")
	}
	if err := act("a", target.ID, 0, "replace"); err != nil {
		t.Fatal(err)
	}
	if _, e = s.ForkSession(ctx, "fork", "a", turns[len(turns)-1].ID); e != nil {
		t.Fatal(e)
	}
	branch, e := s.ManagedMemories(ctx, "card", "fork", "revised", 10, false)
	if e != nil || len(branch) != 1 || branch[0].ID == target.ID || branch[0].History[0].Content != "original" {
		t.Fatal(e, branch)
	}
	if e = act("fork", branch[0].ID, 1, "undo"); e != nil {
		t.Fatal(e)
	}
	tx, e := s.BeginTurnTransaction(ctx, "a", "normal", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.StageTurnOperation(ctx, tx, "forget", "memory_forget", StagedMemoryPayload{MemoryID: target.ID}); e != nil {
		t.Fatal(e)
	}
	if e = act("a", target.ID, 1, "lock"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "stale"}); !errors.Is(e, ErrTurnConflict) {
		t.Fatalf("stale: %v", e)
	}
	if _, e = s.db.Exec(`INSERT INTO memory_forgets(card_id,memory_id,source_session_id,source_turn_id,source_swipe_index,active,created_at) VALUES('card',?,'a',?,1,0,1)`, target.ID, turns[len(turns)-1].ID); e == nil {
		t.Fatal("new forget accepted")
	}
	if e = act("a", target.ID, 2, "unlock"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.db.Exec(`INSERT INTO memory_forgets(card_id,memory_id,source_session_id,source_turn_id,source_swipe_index,active,created_at) VALUES('card',?,'a',?,1,0,1)`, target.ID, turns[len(turns)-1].ID); e != nil {
		t.Fatal(e)
	}
	if e = act("a", target.ID, 3, "lock"); e != nil {
		t.Fatal(e)
	}
	st, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer st.Rollback()
	if e = syncMemoryForgetsActiveForTurnTx(ctx, st, "a", turns[len(turns)-1].ID, 1); e != nil {
		t.Fatal(e)
	}
	if e = st.Commit(); e != nil {
		t.Fatal(e)
	}
	current, e := s.SearchMemoriesVisible(ctx, "card", "a", "revised", 5)
	if e != nil || len(current) != 1 {
		t.Fatalf("locked fact lost after swipe: %v %v", current, e)
	}
	if e = act("a", target.ID, 4, "unlock"); e != nil {
		t.Fatal(e)
	}
	current, e = s.SearchMemoriesVisible(ctx, "card", "a", "revised", 5)
	if e != nil || len(current) != 0 {
		t.Fatalf("unlock must restore original candidate semantics: %v %v", current, e)
	}
}
