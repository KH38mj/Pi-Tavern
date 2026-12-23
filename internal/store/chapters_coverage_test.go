package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func covTurns(n int) []Turn {
	out := make([]Turn, n)
	for i := range out {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out[i] = Turn{
			ID:        int64(100 + i),
			SessionID: "cov_sess",
			Role:      role,
			Content:   fmt.Sprintf("floor %d content", i+1),
		}
	}
	return out
}

func covChapter(id int64, idx, startFloor, endFloor int, turns []Turn, pinned bool, summary string) SessionChapter {
	ch := SessionChapter{
		ID:           id,
		SessionID:    "cov_sess",
		ChapterIndex: idx,
		StartFloor:   startFloor,
		EndFloor:     endFloor,
		Title:        fmt.Sprintf("chapter-%d", idx),
		Summary:      summary,
		Pinned:       pinned,
	}
	if startFloor >= 1 && startFloor <= len(turns) {
		ch.StartTurnID = turns[startFloor-1].ID
	}
	if endFloor >= 1 && endFloor <= len(turns) {
		ch.EndTurnID = turns[endFloor-1].ID
	}
	return ch
}

func TestComputeColdCutIndexRejectsGapsOutOfRangeAndOverlap(t *testing.T) {
	turns12 := covTurns(12)
	turns10 := covTurns(10)
	turns8 := covTurns(8)
	turns6 := covTurns(6)

	cases := []struct {
		name        string
		turns       []Turn
		chapters    []SessionChapter
		minHotTurns int
		want        int
	}{
		{
			name: "corrupt leading range prevents skipping history", turns: turns10,
			chapters: []SessionChapter{covChapter(1, 1, 0, 2, turns10, true, "invalid"), covChapter(2, 2, 1, 4, turns10, true, "valid")}, want: 0,
		}, {
			name:  "normal contiguous prefix keeps two hot floors",
			turns: turns10,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 4, turns10, true, "前四楼"),
				covChapter(2, 2, 5, 8, turns10, true, "五到八楼"),
			},
			minHotTurns: 4,
			want:        8,
		},
		{
			name:  "gap in middle is not crossed by max floor",
			turns: turns12,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 4, turns12, true, "前四楼"),
				covChapter(2, 2, 9, 12, turns12, true, "九到十二楼"),
			},
			minHotTurns: 4,
			want:        4,
		},
		{
			name:  "out of range chapter is ignored conservatively",
			turns: turns8,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 10, turns8, true, "越界章节"),
			},
			minHotTurns: 4,
			want:        0,
		},
		{
			name:  "overlapping chapter stops before overlap",
			turns: turns10,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 4, turns10, true, "前四楼"),
				covChapter(2, 2, 3, 6, turns10, true, "重叠章节"),
			},
			minHotTurns: 4,
			want:        4,
		},
		{
			name:  "disabled middle chapter stops prefix",
			turns: turns12,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 4, turns12, true, "前四楼"),
				covChapter(2, 2, 5, 8, turns12, false, "停用章节"),
				covChapter(3, 3, 9, 12, turns12, true, "九到十二楼"),
			},
			minHotTurns: 4,
			want:        4,
		},
		{
			name:  "empty summary middle chapter stops prefix",
			turns: turns12,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 4, turns12, true, "前四楼"),
				covChapter(2, 2, 5, 8, turns12, true, "   "),
				covChapter(3, 3, 9, 12, turns12, true, "九到十二楼"),
			},
			minHotTurns: 4,
			want:        4,
		},
		{
			name:  "chapter covering all floors is not partially injected",
			turns: turns6,
			chapters: []SessionChapter{
				covChapter(1, 1, 1, 6, turns6, true, "全部六楼"),
			},
			minHotTurns: 0,
			want:        0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComputeColdCutIndex(len(tc.turns), tc.chapters, tc.minHotTurns); got != tc.want {
				t.Fatalf("ComputeColdCutIndex = %d, want %d", got, tc.want)
			}
			usable, cut := SelectChapterPrefix(tc.turns, tc.chapters)
			if cut != tc.want {
				t.Fatalf("SelectChapterPrefix cut = %d, want %d", cut, tc.want)
			}
			if cut == 0 && len(usable) != 0 {
				t.Fatalf("cut 0 must inject no chapters, got %+v", usable)
			}
			if cut > 0 && len(usable) == 0 {
				t.Fatalf("cut %d must report the injected chapters", cut)
			}
			if cut > 0 {
				last := usable[len(usable)-1]
				if last.EndFloor != cut {
					t.Fatalf("usable prefix ends at floor %d, cut=%d", last.EndFloor, cut)
				}
			}
		})
	}
}

func TestSelectChapterPrefixValidatesActualTurnIDsAndContinuity(t *testing.T) {
	turns := covTurns(10)

	// Positive: two contiguous chapters replace floors 1..8 and keep 9..10 hot.
	t.Run("positive contiguous", func(t *testing.T) {
		chapters := []SessionChapter{
			covChapter(1, 1, 1, 4, turns, true, "前四楼"),
			covChapter(2, 2, 5, 8, turns, true, "五到八楼"),
		}
		usable, cut := SelectChapterPrefix(turns, chapters)
		if cut != 8 || len(usable) != 2 {
			t.Fatalf("got cut=%d usable=%d, want 8/2", cut, len(usable))
		}
		if usable[0].Title != "chapter-1" || usable[1].Title != "chapter-2" {
			t.Fatalf("unexpected usable order: %+v", usable)
		}
	})

	// Endpoint mismatch: chapter built before a turn deletion no longer matches current IDs.
	t.Run("end turn id mismatch", func(t *testing.T) {
		chapters := []SessionChapter{
			covChapter(1, 1, 1, 4, turns, true, "前四楼"),
		}
		chapters[0].EndTurnID = turns[3].ID + 999
		usable, cut := SelectChapterPrefix(turns, chapters)
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("endpoint ID mismatch must not inject, got cut=%d usable=%+v", cut, usable)
		}
	})

	// Deleted middle floor shifted later turns; chapter still points at old endpoint ID.
	t.Run("deleted floor shifted turn ids", func(t *testing.T) {
		shifted := []Turn{
			{ID: 100, Role: "user", Content: "f1"},
			{ID: 101, Role: "assistant", Content: "f2"},
			{ID: 102, Role: "user", Content: "f3"},
			{ID: 104, Role: "assistant", Content: "f5"},
			{ID: 105, Role: "user", Content: "f6"},
		}
		ch := covChapter(1, 1, 1, 4, turns, true, "旧端点")
		if ch.EndTurnID != 103 {
			t.Fatalf("test setup expected old floor 4 turn ID 103, got %d", ch.EndTurnID)
		}
		usable, cut := SelectChapterPrefix(shifted, []SessionChapter{ch})
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("shifted turn IDs must be rejected, got cut=%d usable=%+v", cut, usable)
		}
	})

	// Missing start endpoint ID must also be rejected.
	t.Run("zero endpoint ids rejected", func(t *testing.T) {
		ch := covChapter(1, 1, 1, 4, turns, true, "缺 ID")
		ch.StartTurnID = 0
		usable, cut := SelectChapterPrefix(turns, []SessionChapter{ch})
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("zero start turn ID must be rejected, got cut=%d usable=%+v", cut, usable)
		}
	})

	// Chapter must start at floor 1.
	t.Run("must start at floor one", func(t *testing.T) {
		ch := covChapter(1, 1, 2, 5, turns, true, "从二楼开始")
		usable, cut := SelectChapterPrefix(turns, []SessionChapter{ch})
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("chapter not starting at floor 1 must be rejected, got cut=%d usable=%+v", cut, usable)
		}
	})

	// Regenerate with one leading assistant floor removed leaves only one hot floor, so fall back.
	t.Run("short regenerate history keeps two hot floors", func(t *testing.T) {
		shortTurns := covTurns(5)
		ch := covChapter(1, 1, 1, 4, turns, true, "前四楼")
		usable, cut := SelectChapterPrefix(shortTurns, []SessionChapter{ch})
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("short history with only 1 hot floor must fall back to raw, got cut=%d usable=%+v", cut, usable)
		}
		// With six floors the same chapter leaves exactly two hot floors and is injectable.
		okTurns := covTurns(6)
		usable, cut = SelectChapterPrefix(okTurns, []SessionChapter{ch})
		if cut != 4 || len(usable) != 1 {
			t.Fatalf("six floors should allow chapter 1..4, got cut=%d usable=%d", cut, len(usable))
		}
	})

	// Three floors can fold the first floor while keeping the newest two hot.
	t.Run("minimum history with two hot floors", func(t *testing.T) {
		three := covTurns(3)
		ch := covChapter(1, 1, 1, 1, three, true, "第一楼")
		usable, cut := SelectChapterPrefix(three, []SessionChapter{ch})
		if cut != 1 || len(usable) != 1 {
			t.Fatalf("three floors should allow floor 1 chapter, got cut=%d usable=%d", cut, len(usable))
		}
		two := covTurns(2)
		ch2 := covChapter(1, 1, 1, 1, two, true, "第一楼")
		usable, cut = SelectChapterPrefix(two, []SessionChapter{ch2})
		if cut != 0 || len(usable) != 0 {
			t.Fatalf("two floors must stay fully hot, got cut=%d usable=%+v", cut, usable)
		}
	})
}

func TestSelectChapterPrefixAfterDeletingOrDisablingMiddleChapter(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "chapters_cov.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateSession(ctx, "cov_store_sess", ScratchCardID, "章节覆盖", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 12; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, sess.ID, role, fmt.Sprintf("floor %d", i+1), ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) != 12 {
		t.Fatalf("ListTurns len=%d err=%v", len(turns), err)
	}
	makeChapter := func(idx, startFloor, endFloor int, summary string) SessionChapter {
		ch := covChapter(0, idx, startFloor, endFloor, turns, true, summary)
		ch.SessionID = sess.ID
		return ch
	}
	ch1, err := st.AppendSessionChapter(ctx, makeChapter(1, 1, 4, "前四楼"))
	if err != nil {
		t.Fatalf("append ch1: %v", err)
	}
	ch2, err := st.AppendSessionChapter(ctx, makeChapter(2, 5, 8, "五到八楼"))
	if err != nil {
		t.Fatalf("append ch2: %v", err)
	}
	ch3, err := st.AppendSessionChapter(ctx, makeChapter(3, 9, 12, "九到十二楼"))
	if err != nil {
		t.Fatalf("append ch3: %v", err)
	}
	// Baseline: floors 1..8 reusable (12-2=10 cap, chapter 3 ends 12 > cap) -> cut 8.
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	usable, cut := SelectChapterPrefix(turns, chapters)
	if cut != 8 || len(usable) != 2 {
		t.Fatalf("baseline expected cut 8 with 2 usable, got cut=%d usable=%d", cut, len(usable))
	}

	// Disable middle chapter -> prefix stops at floor 4.
	if _, err := st.UpdateSessionChapter(ctx, sess.ID, ch2.ID, "", "五到八楼", "", "", false); err != nil {
		t.Fatalf("disable ch2: %v", err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	usable, cut = SelectChapterPrefix(turns, chapters)
	if cut != 4 || len(usable) != 1 || usable[0].ID != ch1.ID {
		t.Fatalf("disabled middle chapter must stop at floor 4, got cut=%d usable=%+v", cut, usable)
	}

	// Re-enable, then delete middle chapter -> gap 5..8 stops at floor 4.
	if _, err := st.UpdateSessionChapter(ctx, sess.ID, ch2.ID, "", "五到八楼", "", "", true); err != nil {
		t.Fatalf("re-enable ch2: %v", err)
	}
	if err := st.DeleteSessionChapter(ctx, sess.ID, ch2.ID); err != nil {
		t.Fatalf("delete ch2: %v", err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	usable, cut = SelectChapterPrefix(turns, chapters)
	if cut != 4 || len(usable) != 1 || usable[0].ID != ch1.ID {
		t.Fatalf("deleted middle chapter must stop at floor 4, got cut=%d usable=%+v", cut, usable)
	}

	// Removing trailing chapter 3 still stops at floor 4 because floors 5..8 are missing.
	if err := st.DeleteSessionChapter(ctx, sess.ID, ch3.ID); err != nil {
		t.Fatalf("delete ch3: %v", err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	usable, cut = SelectChapterPrefix(turns, chapters)
	if cut != 4 || len(usable) != 1 || usable[0].ID != ch1.ID {
		t.Fatalf("missing trailing chapter keeps prefix at floor 4, got cut=%d usable=%+v", cut, usable)
	}
	if !strings.Contains(usable[0].Summary, "前四楼") {
		t.Fatalf("unexpected usable chapter: %+v", usable[0])
	}
}
