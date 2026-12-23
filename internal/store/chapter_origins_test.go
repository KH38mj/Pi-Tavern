package store

import (
	"context"
	"testing"
)

func originChapter(t *testing.T, st *Store, turns []Turn, start, end int, fact string) *SessionChapter {
	t.Helper()
	ctx := context.Background()
	sid := turns[0].SessionID
	chs, err := st.ListSessionChapters(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{SessionID: sid, Snapshot: CaptureChapterRollupSnapshot(turns[start-1:end], start, chs), Chapter: SessionChapter{Summary: "sealed", Pinned: true}, Memories: []ChapterRollupMemory{{Content: fact}, {Content: fact}}})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}
func TestChapterOriginForkEditDelete(t *testing.T) {
	ctx := context.Background()
	s := openRollupTestStore(t)
	_, err := s.CreateSession(ctx, "a", "card", "story", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turns := appendRollupTurns(t, s, "a", 6)
	m, err := s.AddMemoryWithSource(ctx, "card", "fact", "same", "a", turns[3].ID)
	if err != nil {
		t.Fatal(err)
	}
	first := originChapter(t, s, turns, 1, 4, "same")
	second := originChapter(t, s, turns, 5, 8, "tail")
	check := func(sid string, n, k int) {
		t.Helper()
		chs, err := s.ListSessionChapters(ctx, sid)
		if err != nil || len(chs) != n {
			t.Fatalf("%s chapters=%+v err=%v", sid, chs, err)
		}
		ms, err := s.SearchMemoriesVisible(ctx, "card", sid, "", 10)
		if err != nil || len(ms) != k {
			t.Fatalf("%s expected %d facts got %+v err=%v", sid, k, ms, err)
		}
	}
	check("a", 2, 3)
	if _, err := s.ForkSession(ctx, "b", "a", turns[9].ID); err != nil {
		t.Fatal(err)
	}
	check("b", 2, 3)
	if _, err := s.ForkSession(ctx, "short", "a", turns[2].ID); err != nil {
		t.Fatal(err)
	}
	check("short", 0, 0)
	if _, err := s.UpdateTurnContent(ctx, turns[1].ID, turns[1].Content); err != nil {
		t.Fatal(err)
	}
	check("a", 2, 3)
	if _, err := s.UpdateTurnContent(ctx, turns[1].ID, "new"); err != nil {
		t.Fatal(err)
	}
	check("a", 1, 2)
	check("b", 2, 3)
	if replay, err := s.AddMemoryWithSource(ctx, "card", "fact", "same", "a", turns[3].ID); err != nil || replay.ID != m.ID {
		t.Fatalf("independent fact: %+v %v", replay, err)
	}
	updated, _ := s.ListTurns(ctx, "a")
	repaired := originChapter(t, s, updated, 1, 4, "same")
	chs, _ := s.ListSessionChapters(ctx, "a")
	if repaired.ID == first.ID || chs[0].ID != repaired.ID || chs[1].ID != second.ID || chs[1].ChapterIndex != 2 {
		t.Fatalf("refill: %+v", chs)
	}
	if err := s.DeleteTurn(ctx, turns[1].ID, false); err != nil {
		t.Fatal(err)
	}
	check("a", 1, 2)
	chs, _ = s.ListSessionChapters(ctx, "a")
	if chs[0].StartFloor != 4 || chs[0].EndFloor != 7 || chs[0].EndTurnID != turns[7].ID {
		t.Fatal(chs)
	}
	if err := s.DeleteTurn(ctx, turns[5].ID, true); err != nil {
		t.Fatal(err)
	}
	check("a", 0, 1)
	b, _ := s.ListTurns(ctx, "b")
	if _, err := s.UpdateTurnContent(ctx, b[4].ID, "other"); err != nil {
		t.Fatal(err)
	}
	check("b", 1, 2)
	check("a", 0, 1)
	chs, _ = s.ListSessionChapters(ctx, "b")
	if err := s.DeleteSessionChapter(ctx, "b", chs[0].ID); err != nil {
		t.Fatal(err)
	}
	check("b", 0, 1)
}

func TestOriginMigrationAndEditFailureAreAtomic(t *testing.T) {
	ctx := context.Background()
	s := openRollupTestStore(t)
	_, err := s.CreateSession(ctx, "a", "card", "story", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turns := appendRollupTurns(t, s, "a", 2)
	// The same tail, text and candidate are not sufficient to infer an old row's origin.
	if _, err = s.db.Exec(`INSERT INTO memories(card_id,category,content,source_session_id,source_turn_id,created_at) VALUES('card','fact','same','a',?,1)`, turns[3].ID); err != nil {
		t.Fatal(err)
	}
	ch := originChapter(t, s, turns, 1, 4, "same")
	ms, err := s.SearchMemoriesVisible(ctx, "card", "a", "same", 8)
	if err != nil || len(ms) != 2 || ms[0].SourceChapterID != ch.ID || ms[0].NeedsReview || !ms[1].NeedsReview {
		t.Fatalf("unexpected provenance %+v %v", ms, err)
	}
	for _, m := range ms {
		if m.MatchReason != MemoryMatchTerm {
			t.Fatalf("expected term match reason for query same, got %+v", ms)
		}
	}
	// Management list (empty query) carries no matchReason, so clear the query
	// reason before comparing whole MemoryItem values against it.
	ms[0].MatchReason = ""
	ms[1].MatchReason = ""
	if _, err = s.db.Exec(`CREATE TRIGGER stop_edit BEFORE UPDATE OF state_revision ON sessions BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateTurnContent(ctx, turns[1].ID, "edit"); err == nil {
		t.Fatal("expected failure")
	}
	after, _ := s.GetTurn(ctx, turns[1].ID)
	chs, _ := s.ListSessionChapters(ctx, "a")
	old, _ := s.SearchMemoriesVisible(ctx, "card", "a", "", 9)
	if *after != turns[1] || len(chs) != 1 || len(old) != 2 || old[0] != ms[0] {
		t.Fatal("partial edit")
	}
	if _, err = s.db.Exec(`DROP TRIGGER stop_edit`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateTurnContent(ctx, turns[1].ID, "edit"); err != nil {
		t.Fatal(err)
	}
	left, err := s.SearchMemoriesVisible(ctx, "card", "a", "", 9)
	if err != nil || len(left) != 1 || left[0] != ms[1] {
		t.Fatalf("legacy drift: %+v %v", left, err)
	}
	if _, err = s.db.Exec(`DROP TABLE memory_origins; CREATE TABLE idx_origin_chapter(x)`); err != nil {
		t.Fatal(err)
	}
	if err = s.installChapterOrigins(); err == nil {
		t.Fatal("migration fault was swallowed")
	}
	var n int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='memory_origins'`).Scan(&n); err != nil || n != 0 {
		t.Fatal("partial migration", err)
	}
	if _, err = s.db.Exec(`DROP TABLE idx_origin_chapter`); err != nil {
		t.Fatal(err)
	}
	if err = s.installChapterOrigins(); err != nil {
		t.Fatal(err)
	}
	left, err = s.SearchMemoriesVisible(ctx, "card", "a", "", 9)
	if err != nil || len(left) != 1 || left[0] != ms[1] {
		t.Fatalf("reopen drift: %+v %v", left, err)
	}
}

func TestOriginsSwipeChangeEvenWithSameText(t *testing.T) {
	ctx := context.Background()
	s := openRollupTestStore(t)
	_, err := s.CreateSession(ctx, "a", "card", "story", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turns := appendRollupTurns(t, s, "a", 1)
	id := turns[1].ID
	if _, err = s.AppendTurnSwipeWithState(ctx, "a", turns[1].Content, nil, "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	turns, _ = s.ListTurns(ctx, "a")
	originChapter(t, s, turns, 1, 2, "same")
	if _, _, err = s.SwitchTurnSwipeWithSession(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	chs, _ := s.ListSessionChapters(ctx, "a")
	if len(chs) != 1 {
		t.Fatal("no-op invalidated")
	}
	for _, idx := range []int{0, 1} {
		if _, _, err = s.SwitchTurnSwipeWithSession(ctx, id, idx); err != nil {
			t.Fatal(err)
		}
		chs, _ = s.ListSessionChapters(ctx, "a")
		ms, err := s.SearchMemoriesVisible(ctx, "card", "a", "", 9)
		if err != nil || len(chs) != 0 || len(ms) != 0 {
			t.Fatalf("stale chapter or memories: %+v %+v %v", chs, ms, err)
		}
	}
}

func TestOriginLegacyReplayKeepsForgetAndReview(t *testing.T) {
	ctx := context.Background()
	s := openRollupTestStore(t)
	_, err := s.CreateSession(ctx, "a", "card", "story", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turns := appendRollupTurns(t, s, "a", 2)
	tail := turns[1].ID
	res, err := s.db.Exec(`INSERT INTO memories(card_id,category,content,source_session_id,source_turn_id,created_at) VALUES('card','fact','same','a',?,1)`, tail)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO memory_forgets(card_id,memory_id,source_session_id,source_turn_id,created_at) VALUES('card',?,'a',?,2)`, id, turns[3].ID); err != nil {
		t.Fatal(err)
	}
	replay, err := s.AddMemoryWithMeta(ctx, "card", "fact", "same", "a", tail, 71, 0.72)
	if err != nil || replay.ID != id || !replay.NeedsReview {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	visible, err := s.SearchMemoriesVisible(ctx, "card", "a", "same", 10)
	if err != nil || len(visible) != 0 {
		t.Fatal("forgotten memory reappeared", visible, err)
	}
	if _, err = s.db.Exec(`UPDATE memory_forgets SET active=0 WHERE memory_id=?`, id); err != nil {
		t.Fatal(err)
	}
	ch := originChapter(t, s, turns, 1, 2, "same")
	if err = s.DeleteSessionChapter(ctx, "a", ch.ID); err != nil {
		t.Fatal(err)
	}
	visible, err = s.SearchMemoriesVisible(ctx, "card", "a", "same", 10)
	if err != nil || len(visible) != 1 || visible[0].ID != id || visible[0].Importance != 71 || !visible[0].NeedsReview {
		t.Fatalf("legacy row was reclassified: %+v err=%v", visible, err)
	}
}
