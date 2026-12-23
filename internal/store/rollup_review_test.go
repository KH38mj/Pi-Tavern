package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestRollupRejectsLateChanges(t *testing.T) {
	ctx := context.Background()
	for _, temporary := range []bool{false, true} {
		name := "formal"
		if temporary {
			name = "temporary"
		}
		t.Run(name, func(t *testing.T) {
			st := openRollupTestStore(t)
			var s *Session
			var err error
			if temporary {
				s, err = st.CreateEphemeralSession(ctx, "tmp_review", "c", "test", "", "", `{}`, "")
			} else {
				s, err = st.CreateSession(ctx, "review", "c", "test", "", `{}`)
			}
			if err != nil {
				t.Fatal(err)
			}
			turns := appendRollupTurns(t, st, s.ID, 5)
			req := ChapterRollupCommit{SessionID: s.ID, Snapshot: CaptureChapterRollupSnapshot(turns[:4], 1, nil), Chapter: SessionChapter{Summary: "first", Pinned: true}}
			first, err := st.CommitChapterRollup(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			req.Snapshot = CaptureChapterRollupSnapshot(turns[4:8], 5, []SessionChapter{*first})
			req.Chapter.Summary = "stale"
			if _, err = st.UpdateSessionChapter(ctx, s.ID, first.ID, "", "corrected", "", "", true); err != nil {
				t.Fatal(err)
			}
			if _, err = st.CommitChapterRollup(ctx, req); !errors.Is(err, ErrChapterRollupConflict) {
				t.Errorf("accepted stale chapter text: %v", err)
			}
			prior, err := st.ListSessionChapters(ctx, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			req.Snapshot = CaptureChapterRollupSnapshot(turns[8:], 9, prior)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err = st.CommitChapterRollup(cancelled, req); !errors.Is(err, context.Canceled) {
				t.Errorf("accepted cancelled rollup: %v", err)
			}
			after, err := st.ListSessionChapters(ctx, s.ID)
			if err != nil || len(after) != 1 || after[0].Summary != "corrected" {
				t.Fatalf("unexpected chapters: %v %v", after, err)
			}
		})
	}
}

// Separate DB handles exercise SQLite's transaction boundary, not one Store's pool.
func TestRollupTwoWriters(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dual.db")
	open := func() *Store {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	a, b := open(), open()
	s, err := a.CreateSession(ctx, "one", "card", "one", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turns := appendRollupTurns(t, a, s.ID, 3)
	for _, sid := range []string{"", "other"} {
		if _, err := a.AddMemoryWithSource(ctx, s.CardID, "fact", "same", sid, 0); err != nil {
			t.Fatal(err)
		}
	}
	race := func(fn func(*Store) error) int {
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, db := range []*Store{a, b} {
			go func(st *Store) { <-start; results <- fn(st) }(db)
		}
		close(start)
		n := 0
		for range 2 {
			err := <-results
			switch {
			case err == nil:
				n++
			case errors.Is(err, ErrChapterRollupConflict):
			default:
				t.Fatal(err)
			}
		}
		return n
	}
	replay := func(db *Store) error {
		_, e := db.AddMemoryWithSource(ctx, s.CardID, "fact", "repeat", s.ID, turns[0].ID)
		return e
	}
	if race(replay) != 2 {
		t.Fatal("both replays must succeed")
	}
	if err := replay(b); err != nil {
		t.Fatal(err)
	}
	req := ChapterRollupCommit{SessionID: s.ID, Snapshot: CaptureChapterRollupSnapshot(turns[:4], 1, nil), Chapter: SessionChapter{Summary: "summary", Pinned: true}, Memories: []ChapterRollupMemory{{Category: "promise", Content: "same"}}}
	if race(func(db *Store) error { _, e := db.CommitChapterRollup(ctx, req); return e }) != 1 {
		t.Fatal("expected one winning archive")
	}
	var count int
	if err := b.db.QueryRow(`SELECT count(*) FROM memories`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
	for _, sid := range []string{"", "other", s.ID} {
		if err := b.db.QueryRow(`SELECT count(*) FROM memories WHERE source_session_id=? AND content='same'`, sid).Scan(&count); err != nil || count != 1 {
			t.Fatalf("lost source %q: rows=%d err=%v", sid, count, err)
		}
	}
	chapters, err := a.ListSessionChapters(ctx, s.ID)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("unexpected chapters: %v %v", chapters, err)
	}
}
