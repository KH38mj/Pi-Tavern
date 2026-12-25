package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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

func TestManagedMemoriesBatchParity(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)

	if _, err := st.CreateSession(ctx, "sess_p", "card_p", "parity", "", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// 1. Zero items returns empty slice without error.
	empty, err := st.ManagedMemories(ctx, "card_p", "sess_p", "", 100, true)
	if err != nil {
		t.Fatalf("ManagedMemories empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}

	t1, err := st.AppendTurn(ctx, "sess_p", "assistant", "turn 1", "")
	if err != nil {
		t.Fatalf("AppendTurn t1: %v", err)
	}
	// mUnedited: never revised.
	mUnedited, err := st.AddMemoryWithSource(ctx, "card_p", "fact", "unedited base", "sess_p", t1.ID)
	if err != nil {
		t.Fatalf("AddMemoryWithSource unedited: %v", err)
	}

	// mChain: lock -> unlock -> replace (at t2) -> replace (at t3) -> hide -> undo(unhide) -> undo(revert).
	mChain, err := st.AddMemoryWithSource(ctx, "card_p", "fact", "chain base", "sess_p", t1.ID)
	if err != nil {
		t.Fatalf("AddMemoryWithSource chain: %v", err)
	}
	t2, err := st.AppendTurn(ctx, "sess_p", "assistant", "turn 2", "")
	if err != nil {
		t.Fatalf("AppendTurn t2: %v", err)
	}
	revise := func(id int64, rev int, action, content, reason string) {
		t.Helper()
		if err := st.ReviseMemory(ctx, MemoryChange{
			SessionID: "sess_p",
			ID:        id,
			Revision:  rev,
			Action:    action,
			Content:   content,
			Reason:    reason,
		}); err != nil {
			t.Fatalf("ReviseMemory(id=%d rev=%d action=%s): %v", id, rev, action, err)
		}
	}
	revise(mChain.ID, 0, "lock", "", "")
	revise(mChain.ID, 1, "unlock", "", "")
	revise(mChain.ID, 2, "replace", "chain v1", "r1")

	t3, err := st.AppendTurn(ctx, "sess_p", "assistant", "turn 3", "")
	if err != nil {
		t.Fatalf("AppendTurn t3: %v", err)
	}
	revise(mChain.ID, 3, "replace", "chain v2", "r2")
	revise(mChain.ID, 4, "hide", "", "")
	revise(mChain.ID, 5, "undo", "", "") // unhide (reason == "", not added to History)

	t4, err := st.AppendTurn(ctx, "sess_p", "assistant", "turn 4", "")
	if err != nil {
		t.Fatalf("AppendTurn t4: %v", err)
	}
	revise(mChain.ID, 6, "undo", "", "") // revert v2 -> v1 (reason == "撤销更正", added to History)

	// mLockedHidden: locked only (no history, CanUndo == false).
	mLocked, err := st.AddMemoryWithSource(ctx, "card_p", "fact", "locked base", "sess_p", t1.ID)
	if err != nil {
		t.Fatalf("AddMemoryWithSource locked: %v", err)
	}
	revise(mLocked.ID, 0, "lock", "", "")

	// mHidden: hidden only (no history, CanUndo == true because Hidden).
	mHidden, err := st.AddMemoryWithSource(ctx, "card_p", "fact", "hidden base", "sess_p", t1.ID)
	if err != nil {
		t.Fatalf("AddMemoryWithSource hidden: %v", err)
	}
	revise(mHidden.ID, 0, "hide", "", "")

	got, err := st.ManagedMemories(ctx, "card_p", "sess_p", "", 100, true)
	if err != nil {
		t.Fatalf("ManagedMemories: %v", err)
	}
	byID := make(map[int64]ManagedMemory, len(got))
	for _, item := range got {
		byID[item.ID] = item
	}

	// Verify unedited item.
	u := byID[mUnedited.ID]
	if u.Revision != 0 || u.Locked || u.Hidden || u.CanUndo || u.History != nil || u.Content != "unedited base" {
		t.Fatalf("unedited mismatch: %+v", u)
	}

	// Verify locked-only item.
	l := byID[mLocked.ID]
	if l.Revision != 1 || !l.Locked || l.Hidden || l.CanUndo || l.History != nil || l.Content != "locked base" {
		t.Fatalf("locked mismatch: %+v", l)
	}

	// Verify hidden-only item.
	h := byID[mHidden.ID]
	if h.Revision != 1 || h.Locked || !h.Hidden || !h.CanUndo || h.History != nil || h.Content != "hidden base" {
		t.Fatalf("hidden mismatch: %+v", h)
	}

	// Verify multi-revision chain with non-replace prefix and undo.
	c := byID[mChain.ID]
	if c.Revision != 7 || c.Locked || c.Hidden || !c.CanUndo || c.Content != "chain v1" {
		t.Fatalf("chain header mismatch: %+v", c)
	}
	if len(c.History) != 3 {
		t.Fatalf("expected 3 history entries, got %d: %+v", len(c.History), c.History)
	}
	wantHistory := []struct {
		rev     int
		content string
		reason  string
		fromID  int64
		toID    int64
	}{
		{rev: 3, content: "chain base", reason: "r1", fromID: t1.ID, toID: t2.ID},
		{rev: 4, content: "chain v1", reason: "r2", fromID: t2.ID, toID: t3.ID},
		{rev: 7, content: "chain v2", reason: "撤销更正", fromID: t3.ID, toID: t4.ID},
	}
	for i, w := range wantHistory {
		gotH := c.History[i]
		if gotH.Revision != w.rev || gotH.Content != w.content || gotH.Reason != w.reason || gotH.FromTurnID != w.fromID || gotH.ToTurnID != w.toID || gotH.CreatedAt <= 0 {
			t.Fatalf("history[%d] mismatch:\n got=%+v\nwant=%+v", i, gotH, w)
		}
	}

	// 2. Exercise batch chunking (> managedMemoryRevisionBatchSize = 500).
	if _, err := st.CreateSession(ctx, "sess_chunk", "card_chunk", "chunk", "", "{}"); err != nil {
		t.Fatalf("CreateSession chunk: %v", err)
	}
	tc, err := st.AppendTurn(ctx, "sess_chunk", "assistant", "chunk turn", "")
	if err != nil {
		t.Fatalf("AppendTurn chunk: %v", err)
	}
	const totalChunkItems = managedMemoryRevisionBatchSize + 5
	for i := 0; i < totalChunkItems; i++ {
		m, err := st.AddMemoryWithSource(ctx, "card_chunk", "fact", fmt.Sprintf("chunk base %d", i), "sess_chunk", tc.ID)
		if err != nil {
			t.Fatalf("AddMemoryWithSource chunk %d: %v", i, err)
		}
		if i%2 == 0 {
			if err := st.ReviseMemory(ctx, MemoryChange{
				SessionID: "sess_chunk",
				ID:        m.ID,
				Revision:  0,
				Action:    "replace",
				Content:   fmt.Sprintf("chunk revised %d", i),
				Reason:    "chunk reason",
			}); err != nil {
				t.Fatalf("ReviseMemory chunk %d: %v", i, err)
			}
		}
	}
	chunkGot, err := st.ManagedMemories(ctx, "card_chunk", "sess_chunk", "", totalChunkItems, true)
	if err != nil {
		t.Fatalf("ManagedMemories chunk: %v", err)
	}
	if len(chunkGot) != totalChunkItems {
		t.Fatalf("expected %d chunk items, got %d", totalChunkItems, len(chunkGot))
	}
	revisedCount := 0
	for _, item := range chunkGot {
		if item.Revision == 1 {
			revisedCount++
			if len(item.History) != 1 || item.History[0].Reason != "chunk reason" || !item.CanUndo {
				t.Fatalf("chunk item history wrong: %+v", item)
			}
		} else if item.Revision != 0 || item.History != nil {
			t.Fatalf("chunk unedited item wrong: %+v", item)
		}
	}
	if revisedCount != (totalChunkItems+1)/2 {
		t.Fatalf("expected %d revised chunk items, got %d", (totalChunkItems+1)/2, revisedCount)
	}
}

func BenchmarkManagedMemories100Items(b *testing.B) {
	ctx := context.Background()
	st, err := Open(filepath.Join(b.TempDir(), "managed_memories_bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if _, err := st.CreateSession(ctx, "sess_bench", "card_bench", "bench", "", "{}"); err != nil {
		b.Fatalf("CreateSession: %v", err)
	}
	turn, err := st.AppendTurn(ctx, "sess_bench", "assistant", "bench turn", "")
	if err != nil {
		b.Fatalf("AppendTurn: %v", err)
	}

	for i := 0; i < 100; i++ {
		m, err := st.AddMemoryWithSource(ctx, "card_bench", "fact", fmt.Sprintf("original memory content %d", i), "sess_bench", turn.ID)
		if err != nil {
			b.Fatalf("AddMemoryWithSource %d: %v", i, err)
		}
		if err := st.ReviseMemory(ctx, MemoryChange{
			SessionID: "sess_bench",
			ID:        m.ID,
			Revision:  0,
			Action:    "replace",
			Content:   fmt.Sprintf("revised memory content %d v1", i),
			Reason:    "first correction",
		}); err != nil {
			b.Fatalf("ReviseMemory v1 %d: %v", i, err)
		}
		if err := st.ReviseMemory(ctx, MemoryChange{
			SessionID: "sess_bench",
			ID:        m.ID,
			Revision:  1,
			Action:    "replace",
			Content:   fmt.Sprintf("revised memory content %d v2", i),
			Reason:    "second correction",
		}); err != nil {
			b.Fatalf("ReviseMemory v2 %d: %v", i, err)
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		items, err := st.ManagedMemories(ctx, "card_bench", "sess_bench", "", 100, true)
		if err != nil {
			b.Fatalf("ManagedMemories: %v", err)
		}
		if len(items) != 100 {
			b.Fatalf("expected 100 items, got %d", len(items))
		}
	}
}

