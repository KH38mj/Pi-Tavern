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
