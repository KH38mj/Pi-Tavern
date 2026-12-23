package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func appendRollupTurns(t *testing.T, st *Store, sessionID string, pairs int) []Turn {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < pairs; i++ {
		if _, err := st.AppendTurn(ctx, sessionID, "user", "推进剧情", ""); err != nil {
			t.Fatalf("AppendTurn user: %v", err)
		}
		if _, err := st.AppendTurn(ctx, sessionID, "assistant", "回应剧情", ""); err != nil {
			t.Fatalf("AppendTurn assistant: %v", err)
		}
	}
	turns, err := st.ListTurns(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	return turns
}

func openRollupTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "rollup.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestChapterRollupCommitAtomicallyPersistsChapterAndTailCandidateMemories(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	sess, err := st.CreateSession(ctx, "sess_rollup_ok", "card_rollup_ok", "归档成功", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	turns := appendRollupTurns(t, st, sess.ID, 2)
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "尾楼第二候选正文", nil, "", "", "", ""); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	turns, err = st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListTurns after swipe: %v", err)
	}
	chapters, err := st.ListSessionChapters(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListSessionChapters: %v", err)
	}
	snapshot := CaptureChapterRollupSnapshot(turns, 1, chapters)
	ch, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
		SessionID: sess.ID,
		Snapshot:  snapshot,
		Chapter:   SessionChapter{Title: "钟楼之约", Summary: "两人约定归还钥匙。", Pinned: true},
		Memories: []ChapterRollupMemory{
			{Category: "promise", Content: "艾琳答应满月前归还钥匙"},
			{Category: "fact", Content: "暗门需要银色钥匙"},
		},
	})
	if err != nil {
		t.Fatalf("CommitChapterRollup: %v", err)
	}
	if ch.ID == 0 || ch.ChapterIndex != 1 || ch.StartFloor != 1 || ch.EndFloor != 4 ||
		ch.StartTurnID != turns[0].ID || ch.EndTurnID != turns[3].ID || !ch.Pinned {
		t.Fatalf("unexpected chapter: %+v", ch)
	}
	gotChapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(gotChapters) != 1 || gotChapters[0].ID != ch.ID {
		t.Fatalf("chapter not persisted: %+v", gotChapters)
	}
	mems, err := st.SearchMemories(ctx, "card_rollup_ok", "", 10)
	if err != nil || len(mems) != 2 {
		t.Fatalf("expected two memories, got %+v err=%v", mems, err)
	}
	for _, m := range mems {
		if m.SourceSessionID != sess.ID || m.SourceTurnID != turns[3].ID || m.SourceSwipeIdx != 1 {
			t.Fatalf("memory provenance must point at tail turn active candidate (turn=%d swipe=1): %+v", turns[3].ID, m)
		}
	}
}

func TestChapterRollupCommitRejectsLateEditsAndChapterListDrift(t *testing.T) {
	ctx := context.Background()

	t.Run("late turn content edit", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_late_edit", "card_late_edit", "迟到编辑", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 2)
		snapshot := CaptureChapterRollupSnapshot(turns, 1, nil)
		if _, err := st.UpdateTurnContent(ctx, turns[1].ID, "生成期间被改写的正文"); err != nil {
			t.Fatalf("UpdateTurnContent: %v", err)
		}
		_, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "迟到编辑后不得提交", Pinned: true},
			Memories:  []ChapterRollupMemory{{Category: "fact", Content: "不应落库"}},
		})
		if !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ErrChapterRollupConflict, got %v", err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		mems, _ := st.SearchMemories(ctx, "card_late_edit", "", 10)
		if len(chapters) != 0 || len(mems) != 0 {
			t.Fatalf("late edit leaked chapter=%+v mems=%+v", chapters, mems)
		}
	})

	t.Run("deleted turn before target shifts ids and floors", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_late_delete", "card_late_delete", "删旧楼", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 2)
		snapshot := CaptureChapterRollupSnapshot(turns[2:4], 3, nil)
		if err := st.DeleteTurn(ctx, turns[0].ID, false); err != nil {
			t.Fatalf("DeleteTurn: %v", err)
		}
		_, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "楼号与 ID 已漂移", Pinned: true},
			Memories:  []ChapterRollupMemory{{Category: "fact", Content: "不应落库"}},
		})
		if !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ErrChapterRollupConflict, got %v", err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		mems, _ := st.SearchMemories(ctx, "card_late_delete", "", 10)
		if len(chapters) != 0 || len(mems) != 0 {
			t.Fatalf("floor shift leaked chapter=%+v mems=%+v", chapters, mems)
		}
	})

	t.Run("late swipe candidate change", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_late_swipe", "card_late_swipe", "迟到切候选", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 2)
		if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "第二候选", nil, "", "", "", ""); err != nil {
			t.Fatalf("AppendTurnSwipeWithState: %v", err)
		}
		turns, _ = st.ListTurns(ctx, sess.ID)
		snapshot := CaptureChapterRollupSnapshot(turns, 1, nil)
		if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turns[3].ID, 0); err != nil {
			t.Fatalf("SwitchTurnSwipeWithSession: %v", err)
		}
		_, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "切候选后不得提交", Pinned: true},
		})
		if !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ErrChapterRollupConflict, got %v", err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		if len(chapters) != 0 {
			t.Fatalf("swipe drift leaked chapter: %+v", chapters)
		}
	})

	t.Run("deleted middle chapter with unchanged max end floor", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_mid_del", "card_mid_del", "删中章", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 4)
		var ids []int64
		for i := 0; i < 3; i++ {
			ch, err := st.AppendSessionChapter(ctx, SessionChapter{
				SessionID:    sess.ID,
				ChapterIndex: i + 1,
				StartTurnID:  turns[i*2].ID,
				EndTurnID:    turns[i*2+1].ID,
				StartFloor:   i*2 + 1,
				EndFloor:     i*2 + 2,
				Title:        "旧章",
				Summary:      "旧摘要",
				Pinned:       true,
			})
			if err != nil {
				t.Fatalf("AppendSessionChapter %d: %v", i+1, err)
			}
			ids = append(ids, ch.ID)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		snapshot := CaptureChapterRollupSnapshot(turns[6:8], 7, chapters)
		if err := st.DeleteSessionChapter(ctx, sess.ID, ids[1]); err != nil {
			t.Fatalf("DeleteSessionChapter: %v", err)
		}
		_, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "旧章节清单已变化", Pinned: true},
			Memories:  []ChapterRollupMemory{{Category: "fact", Content: "不应落库"}},
		})
		if !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ErrChapterRollupConflict after deleting middle chapter, got %v", err)
		}
		got, _ := st.ListSessionChapters(ctx, sess.ID)
		mems, _ := st.SearchMemories(ctx, "card_mid_del", "", 10)
		if len(got) != 2 || len(mems) != 0 {
			t.Fatalf("middle chapter delete leaked chapter/memories: chapters=%+v mems=%+v", got, mems)
		}
	})

	t.Run("old chapter disabled during generation", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_pin_flip", "card_pin_flip", "停用旧章", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 2)
		ch1, err := st.AppendSessionChapter(ctx, SessionChapter{
			SessionID: sess.ID, ChapterIndex: 1,
			StartTurnID: turns[0].ID, EndTurnID: turns[1].ID,
			StartFloor: 1, EndFloor: 2, Title: "旧章", Summary: "旧摘要", Pinned: true,
		})
		if err != nil {
			t.Fatalf("AppendSessionChapter: %v", err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		snapshot := CaptureChapterRollupSnapshot(turns[2:4], 3, chapters)
		if _, err := st.UpdateSessionChapter(ctx, sess.ID, ch1.ID, "", "旧摘要", "", "", false); err != nil {
			t.Fatalf("UpdateSessionChapter: %v", err)
		}
		_, err = st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "旧章节状态已变化", Pinned: true},
		})
		if !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ErrChapterRollupConflict after disabling old chapter, got %v", err)
		}
	})
}

func TestChapterRollupCommitRollsBackChapterWhenMemoryWriteFails(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	sess, _ := st.CreateSession(ctx, "sess_mem_fail", "card_mem_fail", "记忆失败回滚", "", `{}`)
	turns := appendRollupTurns(t, st, sess.ID, 2)
	snapshot := CaptureChapterRollupSnapshot(turns, 1, nil)
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fail_second_rollup_memory BEFORE INSERT ON memories WHEN NEW.content = '第二条会失败的事实' BEGIN SELECT RAISE(ABORT, 'injected memory failure'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	_, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
		SessionID: sess.ID,
		Snapshot:  snapshot,
		Chapter:   SessionChapter{Title: "整章失败", Summary: "不得留下半章", Pinned: true},
		Memories: []ChapterRollupMemory{
			{Category: "fact", Content: "第一条事实"},
			{Category: "fact", Content: "第二条会失败的事实"},
		},
	})
	if err == nil {
		t.Fatalf("expected injected memory write failure")
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	mems, _ := st.SearchMemories(ctx, "card_mem_fail", "", 10)
	if len(chapters) != 0 || len(mems) != 0 {
		t.Fatalf("failed rollup left partial data: chapters=%+v mems=%+v", chapters, mems)
	}
}

func TestChapterRollupCommitUsesMaxExistingIndexAndLeavesDisabledChapterDisabled(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	sess, _ := st.CreateSession(ctx, "sess_idx", "card_idx", "索引与停用章", "", `{}`)
	turns := appendRollupTurns(t, st, sess.ID, 2)
	ch1, err := st.AppendSessionChapter(ctx, SessionChapter{
		SessionID: sess.ID, ChapterIndex: 1,
		StartTurnID: turns[0].ID, EndTurnID: turns[0].ID,
		StartFloor: 1, EndFloor: 1, Title: "第一章", Summary: "摘要一", Pinned: true,
	})
	if err != nil {
		t.Fatalf("AppendSessionChapter ch1: %v", err)
	}
	// Non-contiguous index with a disabled chapter (e.g. after a middle chapter was removed).
	ch3, err := st.AppendSessionChapter(ctx, SessionChapter{
		SessionID: sess.ID, ChapterIndex: 3,
		StartTurnID: turns[1].ID, EndTurnID: turns[1].ID,
		StartFloor: 2, EndFloor: 2, Title: "停用章", Summary: "摘要三", Pinned: false,
	})
	if err != nil {
		t.Fatalf("AppendSessionChapter ch3: %v", err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	snapshot := CaptureChapterRollupSnapshot(turns[2:4], 3, chapters)
	ch, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
		SessionID: sess.ID,
		Snapshot:  snapshot,
		Chapter:   SessionChapter{Title: "新章", Summary: "新摘要", Pinned: true},
	})
	if err != nil {
		t.Fatalf("CommitChapterRollup: %v", err)
	}
	if ch.ChapterIndex != 4 {
		t.Fatalf("new chapter index must be max existing index+1, got %d", ch.ChapterIndex)
	}
	got, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(got) != 3 {
		t.Fatalf("expected three chapters, got %+v", got)
	}
	byID := make(map[int64]SessionChapter, len(got))
	for _, c := range got {
		byID[c.ID] = c
	}
	if !byID[ch1.ID].Pinned || byID[ch3.ID].Pinned {
		t.Fatalf("old chapter pin states must be preserved, got ch1=%+v ch3=%+v", byID[ch1.ID], byID[ch3.ID])
	}
}

func TestChapterRollupCommitRejectsConcurrentDuplicate(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	sess, _ := st.CreateSession(ctx, "sess_dup", "card_dup", "并发重复", "", `{}`)
	turns := appendRollupTurns(t, st, sess.ID, 2)
	snapshot := CaptureChapterRollupSnapshot(turns, 1, nil)
	commit := ChapterRollupCommit{
		SessionID: sess.ID,
		Snapshot:  snapshot,
		Chapter:   SessionChapter{Title: "唯一章", Summary: "只能成功一次", Pinned: true},
		Memories:  []ChapterRollupMemory{{Category: "fact", Content: "唯一记忆"}},
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = st.CommitChapterRollup(ctx, commit)
		}(i)
	}
	wg.Wait()
	okCount, conflictCount := 0, 0
	for _, err := range errs {
		if err == nil {
			okCount++
		} else if errors.Is(err, ErrChapterRollupConflict) {
			conflictCount++
		} else {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly one success and one conflict, got ok=%d conflict=%d", okCount, conflictCount)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	mems, _ := st.SearchMemories(ctx, "card_dup", "", 10)
	if len(chapters) != 1 || len(mems) != 1 {
		t.Fatalf("duplicate commit produced partial/extra rows: chapters=%+v mems=%+v", chapters, mems)
	}
}

func TestChapterRollupCommitDraftAndEphemeralStayUnpersisted(t *testing.T) {
	ctx := context.Background()

	t.Run("scratch draft writes chapter but no formal memories", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, _ := st.CreateSession(ctx, "sess_draft", ScratchCardID, "灵感草稿", "", `{}`)
		turns := appendRollupTurns(t, st, sess.ID, 2)
		snapshot := CaptureChapterRollupSnapshot(turns, 1, nil)
		if _, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "草稿章", Summary: "草稿不写正式记忆", Pinned: true},
			Memories:  []ChapterRollupMemory{{Category: "fact", Content: "草稿记忆不得沉淀"}},
		}); err != nil {
			t.Fatalf("CommitChapterRollup draft: %v", err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		mems, _ := st.SearchMemories(ctx, ScratchCardID, "", 10)
		if len(chapters) != 1 || len(mems) != 0 {
			t.Fatalf("draft rollup must persist chapter only: chapters=%+v mems=%+v", chapters, mems)
		}
	})

	t.Run("ephemeral validates in lock and stores only in memory", func(t *testing.T) {
		st := openRollupTestStore(t)
		sess, err := st.CreateEphemeralSession(ctx, "tmp_rollup_eph", "card_eph", "无痕", "", "", `{}`, "")
		if err != nil {
			t.Fatalf("CreateEphemeralSession: %v", err)
		}
		appendRollupTurns(t, st, sess.ID, 2)
		turns, _ := st.ListTurns(ctx, sess.ID)
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		snapshot := CaptureChapterRollupSnapshot(turns, 1, chapters)

		// A late edit to the ephemeral source slice is rejected under the same lock.
		if _, err := st.UpdateTurnContent(ctx, turns[1].ID, "无痕生成期间改写"); err != nil {
			t.Fatalf("UpdateTurnContent ephemeral: %v", err)
		}
		if _, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  snapshot,
			Chapter:   SessionChapter{Title: "应失败", Summary: "已过期", Pinned: true},
		}); !errors.Is(err, ErrChapterRollupConflict) {
			t.Fatalf("expected ephemeral ErrChapterRollupConflict, got %v", err)
		}
		chapters, _ = st.ListSessionChapters(ctx, sess.ID)
		if len(chapters) != 0 {
			t.Fatalf("stale ephemeral rollup persisted chapter: %+v", chapters)
		}

		freshTurns, _ := st.ListTurns(ctx, sess.ID)
		freshSnapshot := CaptureChapterRollupSnapshot(freshTurns, 1, chapters)
		ch, err := st.CommitChapterRollup(ctx, ChapterRollupCommit{
			SessionID: sess.ID,
			Snapshot:  freshSnapshot,
			Chapter:   SessionChapter{Title: "无痕章", Summary: "只存内存", Pinned: true},
			Memories:  []ChapterRollupMemory{{Category: "fact", Content: "无痕不落正式记忆"}},
		})
		if err != nil || ch == nil || ch.ID == 0 || ch.ChapterIndex != 1 {
			t.Fatalf("ephemeral CommitChapterRollup: ch=%+v err=%v", ch, err)
		}
		chapters, _ = st.ListSessionChapters(ctx, sess.ID)
		if len(chapters) != 1 || chapters[0].Title != "无痕章" {
			t.Fatalf("ephemeral chapter missing: %+v", chapters)
		}
		mems, _ := st.SearchMemories(ctx, "card_eph", "", 10)
		if len(mems) != 0 {
			t.Fatalf("ephemeral rollup leaked formal memories: %+v", mems)
		}
	})
}
