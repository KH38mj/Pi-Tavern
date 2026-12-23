package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func appendEphemeralHistoryTurns(t *testing.T, st *Store, sessionID string, n int) []Turn {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, sessionID, role, fmt.Sprintf("原始%d楼", i+1), `{}`); err != nil {
			t.Fatalf("AppendTurn floor %d: %v", i+1, err)
		}
	}
	turns, err := st.ListTurns(ctx, sessionID)
	if err != nil || len(turns) != n {
		t.Fatalf("ListTurns len=%d err=%v", len(turns), err)
	}
	return turns
}

func appendEphemeralHistoryChapter(t *testing.T, st *Store, sessionID, title string, turns []Turn, startFloor, endFloor int) *SessionChapter {
	t.Helper()
	ch, err := st.AppendSessionChapter(context.Background(), SessionChapter{
		SessionID:   sessionID,
		StartTurnID: turns[startFloor-1].ID,
		EndTurnID:   turns[endFloor-1].ID,
		StartFloor:  startFloor,
		EndFloor:    endFloor,
		Title:       title,
		Summary:     title + "摘要",
		Pinned:      true,
	})
	if err != nil {
		t.Fatalf("AppendSessionChapter %s: %v", title, err)
	}
	return ch
}

func formalHistoryRowCount(t *testing.T, st *Store) int {
	t.Helper()
	tables := []string{
		"sessions", "turns", "memories", "session_chapters", "session_var_events",
		"turn_transactions", "turn_transaction_ops", "turn_tool_calls", "turn_audit",
	}
	total := 0
	for _, table := range tables {
		var n int
		if err := st.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		total += n
	}
	return total
}

func TestEphemeralHistoryEditInvalidatesOnlyContainingChapter(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_history_edit", "card_history_edit", "合成卡", "编辑", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	turns := appendEphemeralHistoryTurns(t, st, sess.ID, 6)
	ch1 := appendEphemeralHistoryChapter(t, st, sess.ID, "第一章", turns, 1, 2)
	ch2 := appendEphemeralHistoryChapter(t, st, sess.ID, "第二章", turns, 3, 4)
	ch3 := appendEphemeralHistoryChapter(t, st, sess.ID, "第三章", turns, 5, 6)
	beforeVars := sess.VarsJSON
	beforeWI := st.GetSessionWIState(ctx, sess.ID)

	// Same text is not an actual source change: chapters and revision stay untouched.
	if _, err := st.UpdateTurnContent(ctx, turns[0].ID, turns[0].Content); err != nil {
		t.Fatal(err)
	}
	if chapters, _ := st.ListSessionChapters(ctx, sess.ID); len(chapters) != 3 {
		t.Fatalf("identical edit must keep all chapters, got %+v", chapters)
	}

	edited, err := st.UpdateTurnContent(ctx, turns[2].ID, "改写3楼正文")
	if err != nil || edited.Content != "改写3楼正文" {
		t.Fatalf("UpdateTurnContent changed: turn=%+v err=%v", edited, err)
	}
	chapters, err := st.ListSessionChapters(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) != 2 || chapters[0].ID != ch1.ID || chapters[1].ID != ch3.ID {
		t.Fatalf("only chapter covering floor 3 should be removed, got %+v", chapters)
	}
	if chapters[0].ChapterIndex != 1 || chapters[1].ChapterIndex != 2 || chapters[1].StartFloor != 5 || chapters[1].EndFloor != 6 {
		t.Fatalf("remaining chapters must keep floors and reindex cleanly, got %+v", chapters)
	}
	if chapters[0].ID == ch2.ID || chapters[1].ID == ch2.ID {
		t.Fatalf("edited chapter survived: %+v", chapters)
	}
	if got, _ := st.GetSession(ctx, sess.ID); got.VarsJSON != beforeVars || st.GetSessionWIState(ctx, sess.ID) != beforeWI {
		t.Fatalf("edit must not rewrite variable snapshots: vars=%s wi=%s", got.VarsJSON, st.GetSessionWIState(ctx, sess.ID))
	}
	if events, _ := st.ListVariableEvents(ctx, sess.ID, 20); len(events) != 0 {
		t.Fatalf("edit must not append variable ledger events: %+v", events)
	}
}

func TestEphemeralHistorySwipeChangesInvalidateOnlyContainingChapter(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_history_swipe", "card_history_swipe", "合成卡", "候选", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "问1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "A回复", `{"postVarsJson":"{\"hp\":90}","postWiStateJson":"{\"round\":1}"}`, `{"hp":90}`, `{"round":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "B回复", nil, `{"hp":100}`, `{"round":0}`, `{"hp":50}`, `{"round":2}`); err != nil {
		t.Fatal(err)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	appendEphemeralHistoryChapter(t, st, sess.ID, "第一章", turns, 1, 2)

	updated, switchedSess, err := st.SwitchTurnSwipeWithSession(ctx, turns[1].ID, 0)
	if err != nil || updated.Content != "A回复" || switchedSess.VarsJSON != `{"hp":90}` || st.GetSessionWIState(ctx, sess.ID) != `{"round":1}` {
		t.Fatalf("switch floor 2: turn=%+v sess=%+v wi=%s err=%v", updated, switchedSess, st.GetSessionWIState(ctx, sess.ID), err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("switching floor 2 must remove chapter 1, got %+v", chapters)
	}

	for _, spec := range [][2]string{{"user", "问2"}, {"assistant", "答2"}, {"user", "问3"}, {"assistant", "答3"}} {
		if _, err := st.AppendTurn(ctx, sess.ID, spec[0], spec[1], `{}`); err != nil {
			t.Fatal(err)
		}
	}
	turns, _ = st.ListTurns(ctx, sess.ID)
	appendEphemeralHistoryChapter(t, st, sess.ID, "第二章", turns, 3, 4)
	appendEphemeralHistoryChapter(t, st, sess.ID, "第三章", turns, 5, 6)

	if _, _, err := st.ReplaceTurnSwipes(ctx, turns[3].ID, []string{"改写4楼"}, 0); err != nil {
		t.Fatal(err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].Title != "第三章" || chapters[0].ChapterIndex != 1 {
		t.Fatalf("replacing floor 4 swipes must remove only chapter 2, got %+v", chapters)
	}

	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "追加6楼候选", nil, `{"hp":90}`, `{"round":1}`, `{"hp":70}`, `{"round":3}`); err != nil {
		t.Fatal(err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("appending swipe to floor 6 must remove chapter 3, got %+v", chapters)
	}
}

func TestEphemeralHistoryDeleteAndTruncateKeepExactChapterSources(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_history_delete", "card_history_delete", "合成卡", "删楼", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	turns := appendEphemeralHistoryTurns(t, st, sess.ID, 8)
	chA := appendEphemeralHistoryChapter(t, st, sess.ID, "甲章", turns, 1, 2)
	chB := appendEphemeralHistoryChapter(t, st, sess.ID, "乙章", turns, 3, 5)
	chC := appendEphemeralHistoryChapter(t, st, sess.ID, "丙章", turns, 6, 8)

	// Deleting an interior floor invalidates 乙章 even though both endpoint turns survive.
	if err := st.DeleteTurn(ctx, turns[3].ID, false); err != nil {
		t.Fatal(err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 2 || chapters[0].ID != chA.ID || chapters[1].ID != chC.ID {
		t.Fatalf("interior delete must drop only 乙章, got %+v", chapters)
	}
	if chapters[0].StartFloor != 1 || chapters[0].EndFloor != 2 || chapters[0].ChapterIndex != 1 {
		t.Fatalf("甲章 must stay unchanged: %+v", chapters[0])
	}
	if chapters[1].StartFloor != 5 || chapters[1].EndFloor != 7 || chapters[1].ChapterIndex != 2 ||
		chapters[1].StartTurnID != turns[5].ID || chapters[1].EndTurnID != turns[7].ID {
		t.Fatalf("shifted complete 丙章 must recalibrate floors and endpoints: %+v", chapters[1])
	}
	if chapters[0].ID == chB.ID || chapters[1].ID == chB.ID {
		t.Fatal("invalid 乙章 survived")
	}

	afterDelete, _ := st.ListTurns(ctx, sess.ID)
	// Truncating through floor 6 removes 丙章's source interval but keeps 甲章 intact.
	if err := st.DeleteTurn(ctx, afterDelete[5].ID, true); err != nil {
		t.Fatal(err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].ID != chA.ID || chapters[0].StartFloor != 1 || chapters[0].EndFloor != 2 {
		t.Fatalf("truncate must keep only unaffected 甲章, got %+v", chapters)
	}

	afterTruncate, _ := st.ListTurns(ctx, sess.ID)
	if len(afterTruncate) != 5 {
		t.Fatalf("expected 5 floors after delete+truncate, got %d", len(afterTruncate))
	}
	// Deleting an endpoint floor removes the chapter that depended on it.
	if err := st.DeleteTurn(ctx, afterTruncate[1].ID, false); err != nil {
		t.Fatal(err)
	}
	if chapters, _ = st.ListSessionChapters(ctx, sess.ID); len(chapters) != 0 {
		t.Fatalf("endpoint delete must drop 甲章, got %+v", chapters)
	}
}

func TestEphemeralHistoryForkPromoteAndCancelledTransaction(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_history_fork", "card_history_fork", "合成卡", "分支", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	turns := appendEphemeralHistoryTurns(t, st, sess.ID, 8)
	appendEphemeralHistoryChapter(t, st, sess.ID, "一", turns, 1, 2)
	appendEphemeralHistoryChapter(t, st, sess.ID, "二", turns, 3, 4)
	appendEphemeralHistoryChapter(t, st, sess.ID, "三", turns, 5, 6)
	appendEphemeralHistoryChapter(t, st, sess.ID, "四", turns, 7, 8)

	branch, err := st.ForkSession(ctx, "tmp_history_branch", sess.ID, turns[4].ID)
	if err != nil {
		t.Fatal(err)
	}
	branchTurns, _ := st.ListTurns(ctx, branch.ID)
	branchChapters, _ := st.ListSessionChapters(ctx, branch.ID)
	if len(branchTurns) != 5 || len(branchChapters) != 2 {
		t.Fatalf("fork should keep first 5 floors and 2 complete chapters, turns=%d chapters=%+v", len(branchTurns), branchChapters)
	}
	if branchChapters[0].StartTurnID != branchTurns[0].ID || branchChapters[0].EndTurnID != branchTurns[1].ID ||
		branchChapters[1].StartTurnID != branchTurns[2].ID || branchChapters[1].EndTurnID != branchTurns[3].ID ||
		branchChapters[0].StartFloor != 1 || branchChapters[0].EndFloor != 2 || branchChapters[1].StartFloor != 3 || branchChapters[1].EndFloor != 4 {
		t.Fatalf("fork chapter source mapping wrong: %+v", branchChapters)
	}
	if sourceChapters, _ := st.ListSessionChapters(ctx, sess.ID); len(sourceChapters) != 4 {
		t.Fatalf("fork must not mutate source chapters: %+v", sourceChapters)
	}
	if formalHistoryRowCount(t, st) != 0 {
		t.Fatal("ephemeral fork must not write formal tables")
	}

	if _, _, err := st.PromoteSession(ctx, branch.ID, "perm_history_branch", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSession(ctx, branch.ID); err == nil {
		t.Fatal("promoted ephemeral branch must be removed from RAM")
	}
	promotedTurns, _ := st.ListTurns(ctx, "perm_history_branch")
	promotedChapters, _ := st.ListSessionChapters(ctx, "perm_history_branch")
	if len(promotedTurns) != 5 || len(promotedChapters) != 2 {
		t.Fatalf("promote should persist 5 turns and 2 chapters, turns=%d chapters=%+v", len(promotedTurns), promotedChapters)
	}
	if promotedChapters[0].StartTurnID != promotedTurns[0].ID || promotedChapters[0].EndTurnID != promotedTurns[1].ID ||
		promotedChapters[1].StartTurnID != promotedTurns[2].ID || promotedChapters[1].EndTurnID != promotedTurns[3].ID ||
		promotedChapters[0].StartFloor != 1 || promotedChapters[0].EndFloor != 2 || promotedChapters[1].StartFloor != 3 || promotedChapters[1].EndFloor != 4 {
		t.Fatalf("promoted chapters must remap to formal turn IDs: %+v", promotedChapters)
	}

	// Editing an archived floor then promoting must not resurrect the invalidated chapter.
	if _, err := st.UpdateTurnContent(ctx, turns[4].ID, "改写5楼正文"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.PromoteSession(ctx, sess.ID, "perm_history_source", ""); err != nil {
		t.Fatal(err)
	}
	sourceTurns, _ := st.ListTurns(ctx, "perm_history_source")
	sourceChapters, _ := st.ListSessionChapters(ctx, "perm_history_source")
	if len(sourceChapters) != 3 || sourceChapters[0].Title != "一" || sourceChapters[1].Title != "二" || sourceChapters[2].Title != "四" {
		t.Fatalf("promote after edit kept wrong chapters: %+v", sourceChapters)
	}
	if sourceChapters[2].StartTurnID != sourceTurns[6].ID || sourceChapters[2].EndTurnID != sourceTurns[7].ID || sourceChapters[2].StartFloor != 7 || sourceChapters[2].EndFloor != 8 {
		t.Fatalf("promoted surviving chapter source wrong: %+v", sourceChapters[2])
	}

	// Cancelled ephemeral turn transaction: no chapter drift, no formal writes, memory_save never persisted.
	cancelSess, err := st.CreateEphemeralSession(ctx, "tmp_history_cancel", "card_history_cancel", "合成卡", "取消", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	cancelTurns := appendEphemeralHistoryTurns(t, st, cancelSess.ID, 4)
	appendEphemeralHistoryChapter(t, st, cancelSess.ID, "取消一", cancelTurns, 1, 2)
	appendEphemeralHistoryChapter(t, st, cancelSess.ID, "取消二", cancelTurns, 3, 4)
	beforeFormal := formalHistoryRowCount(t, st)
	tx, err := st.BeginTurnTransaction(ctx, cancelSess.ID, "send", []string{"memory_store"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StageTurnOperation(ctx, tx, "call_cancel", "memory_save", StagedMemoryPayload{
		Category: "story", Content: "无痕取消不得写正式库", SourceSessionID: cancelSess.ID, Importance: 80, Confidence: 0.9,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "user cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "迟到回复", StateJSON: `{}`, PostVarsJSON: `{"hp":1}`, VarsJSON: `{"hp":1}`,
	}); !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("expected ErrTurnRevoked after cancel, got %v", err)
	}
	if chapters, _ := st.ListSessionChapters(ctx, cancelSess.ID); len(chapters) != 2 {
		t.Fatalf("cancelled transaction changed chapters: %+v", chapters)
	}
	if got, _ := st.ListTurns(ctx, cancelSess.ID); len(got) != 4 || got[3].Content != "原始4楼" {
		t.Fatalf("cancelled transaction changed turns: %+v", got)
	}
	if got, _ := st.GetSession(ctx, cancelSess.ID); got.VarsJSON != `{"hp":100}` {
		t.Fatalf("cancelled transaction changed vars: %s", got.VarsJSON)
	}
	if formalHistoryRowCount(t, st) != beforeFormal {
		t.Fatal("cancelled ephemeral transaction wrote formal tables")
	}
}

func TestEphemeralHistoryRegenerateInvalidatesChapterWithoutFormalMemory(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_history_regen", "card_history_regen", "合成卡", "重生成", "", `{"hp":100}`, "")
	if err != nil {
		t.Fatal(err)
	}
	turns := appendEphemeralHistoryTurns(t, st, sess.ID, 4)
	ch1 := appendEphemeralHistoryChapter(t, st, sess.ID, "保留章", turns, 1, 2)
	appendEphemeralHistoryChapter(t, st, sess.ID, "重生成章", turns, 3, 4)

	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", []string{"memory_store"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StageTurnOperation(ctx, tx, "call_regen", "memory_save", StagedMemoryPayload{
		Category: "story", Content: "无痕工具记忆不得落库", SourceSessionID: sess.ID, Importance: 80, Confidence: 0.9,
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "重生成的4楼正文", StateJSON: `{}`, Regenerate: true,
		PreVarsJSON: `{"hp":100}`, PostVarsJSON: `{"hp":80}`, VarsJSON: `{"hp":80}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID != turns[3].ID || saved.Content != "重生成的4楼正文" {
		t.Fatalf("regenerate should reuse floor ID and replace content: saved=%+v old=%+v", saved, turns[3])
	}
	gotTurns, _ := st.ListTurns(ctx, sess.ID)
	if len(gotTurns) != 4 || gotTurns[3].Content != "重生成的4楼正文" {
		t.Fatalf("unexpected turns after regenerate: %+v", gotTurns)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].ID != ch1.ID || chapters[0].Title != "保留章" {
		t.Fatalf("regenerate must remove only chapter covering floor 4, got %+v", chapters)
	}
	if got, _ := st.GetSession(ctx, sess.ID); got.VarsJSON != `{"hp":80}` {
		t.Fatalf("regenerate vars not committed: %s", got.VarsJSON)
	}
	if formalHistoryRowCount(t, st) != 0 {
		t.Fatal("ephemeral regenerate leaked formal rows")
	}
	if mems, _ := st.SearchMemories(ctx, "card_history_regen", "", 10); len(mems) != 0 {
		t.Fatalf("ephemeral memory_save leaked formal memories: %+v", mems)
	}
}
