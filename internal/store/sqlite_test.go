package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestStoreUpsertAndList(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory sqlite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	items := []card.CardSummary{
		{ID: "c1", FilePath: "/cards/b.png", FileSize: 100, ModTimeUnixNano: 1, Kind: card.KindCharacterCard, Spec: "chara_card_v3:3.0", Name: "Beta"},
		{ID: "c2", FilePath: "/cards/a.png", FileSize: 200, ModTimeUnixNano: 2, Kind: card.KindCharacterCard, Spec: "chara_card_v1", Name: "Alpha"},
	}
	if err := st.UpsertCardSummaries(ctx, items); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	got, err := st.ListCards(ctx)
	if err != nil {
		t.Fatalf("ListCards: %v", err)
	}
	if len(got) != 2 || got[0].Name != "Alpha" || got[1].Name != "Beta" {
		t.Fatalf("unexpected sorted cards: %+v", got)
	}
}

func TestStoreAtomicTurnCommitAndSwipeSnapshotRollback(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory sqlite: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, "c1", "TestCard", "T1", `{"hp":100}`, "hi")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "attack", ""); err != nil {
		t.Fatalf("AppendTurn user: %v", err)
	}
	st1 := `{"preVarsJson":"{\"hp\":100}","preWiStateJson":"{\"round\":1}","postVarsJson":"{\"hp\":80}","postWiStateJson":"{\"round\":2}"}`
	t1, err := st.CommitAssistantTurnState(ctx, sess.ID, "reply1", st1, `{"hp":80}`, `{"round":2}`)
	if err != nil || t1 == nil {
		t.Fatalf("CommitAssistantTurnState: %v", err)
	}
	// Swipe candidate 2 changes hp to 50
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "reply2", nil, `{"hp":100}`, `{"round":1}`, `{"hp":50}`, `{"round":3}`); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	// Switch back to swipe 0 -> must restore hp=80 and round=2
	_, updatedSess, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, 0)
	if err != nil || updatedSess == nil {
		t.Fatalf("SwitchTurnSwipeWithSession: %v", err)
	}
	if updatedSess.VarsJSON != `{"hp":80}` || st.GetSessionWIState(ctx, sess.ID) != `{"round":2}` {
		t.Fatalf("expected snapshot rollback to hp=80/round=2, got vars=%s wi=%s", updatedSess.VarsJSON, st.GetSessionWIState(ctx, sess.ID))
	}
}

func TestEphemeralScratchAndPromoteIsolation(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory sqlite: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// 1. Create ephemeral scratch session -> must NOT appear in persisted ListSessions
	eph, err := st.CreateEphemeralSession(ctx, "tmp_t1", ScratchCardID, ScratchActiveName, "", "", `{"mood":"spark"}`, "你是灵感测试助手")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	if !eph.Ephemeral || !IsEphemeralSession(eph.ID) {
		t.Fatalf("expected ephemeral session, got %+v", eph)
	}
	persisted, err := st.ListSessions(ctx)
	if err != nil || len(persisted) != 0 {
		t.Fatalf("expected 0 persisted sessions while ephemeral, got %d (%v)", len(persisted), err)
	}

	// 2. Append user & commit assistant turn + swipe in RAM
	if _, err := st.AppendTurn(ctx, eph.ID, "user", "来一段赛博朋克雨夜开场", ""); err != nil {
		t.Fatalf("AppendTurn ephemeral: %v", err)
	}
	tAsst, err := st.CommitAssistantTurnState(ctx, eph.ID, "霓虹在积水里碎成紫红色的鳞片。", `{"postVarsJson":"{\"mood\":\"neon\"}"}`, `{"mood":"neon"}`, `{"step":1}`)
	if err != nil || !IsEphemeralTurn(tAsst.ID) {
		t.Fatalf("CommitAssistantTurnState ephemeral: %v %+v", err, tAsst)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, eph.ID, "酸雨敲打着义体诊所的铁皮遮雨棚。", nil, `{"mood":"spark"}`, `{}`, `{"mood":"rain"}`, `{"step":2}`); err != nil {
		t.Fatalf("AppendTurnSwipeWithState ephemeral: %v", err)
	}

	// 3. Promote to permanent SQLite session -> auto-derives title from user message and moves under 📌 灵感归档
	saved, turns, err := st.PromoteSession(ctx, eph.ID, "perm_1", "")
	if err != nil {
		t.Fatalf("PromoteSession: %v", err)
	}
	if saved.Ephemeral || saved.ID != "perm_1" || saved.CardName != ScratchCardName || saved.ScratchPrompt != "你是灵感测试助手" {
		t.Fatalf("unexpected promoted session: %+v", saved)
	}
	if saved.VarsJSON != `{"mood":"rain"}` || len(turns) != 2 {
		t.Fatalf("unexpected promoted state: vars=%s turns=%d", saved.VarsJSON, len(turns))
	}
	persisted, err = st.ListSessions(ctx)
	if err != nil || len(persisted) != 1 || persisted[0].ID != "perm_1" {
		t.Fatalf("expected 1 persisted session after promote, got %+v (%v)", persisted, err)
	}
	if _, err := st.GetSession(ctx, eph.ID); err == nil {
		t.Fatalf("expected old ephemeral session %s to be removed from RAM after promote", eph.ID)
	}
}

func TestChapterRollupPruningAndBM25Flashback(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "chapters.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateSession(ctx, "sess_mc_1", ScratchCardID, "记忆长卷测试", "", "{}")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var turns []Turn
	pairs := [][2]string{
		{"你还记得我们在第七星港雨夜约定的暗号吗？", "当然记得，暗号是『银色鸢尾与蓝玫瑰』，我还把星港怀表塞进了你大衣口袋。"},
		{"后来我们去了地下黑市找老铁匠修义体。", "老铁匠收了三枚旧帝国银币，顺手送了你一把激光匕首。"},
		{"第三天清晨我们登上了开往翡翠城的浮空艇。", "浮空艇穿过云海时，你靠在舷窗边睡着了。"},
		{"抵达翡翠城旅馆后先休息整顿。", "旅馆老板娘端来了热腾腾的奶油蘑菇汤。"},
	}
	for _, p := range pairs {
		u, _ := st.AppendTurn(ctx, sess.ID, "user", p[0], "")
		a, _ := st.AppendTurn(ctx, sess.ID, "assistant", p[1], "")
		turns = append(turns, *u, *a)
	}

	// Create 2 frozen chapters (#1~#4 and #5~#6)
	ch1, err := st.AppendSessionChapter(ctx, SessionChapter{
		SessionID:    sess.ID,
		ChapterIndex: 1,
		StartTurnID:  turns[0].ID,
		EndTurnID:    turns[3].ID,
		StartFloor:   1,
		EndFloor:     4,
		Title:        "星港雨夜与地下黑市",
		Summary:      "两人在第七星港立下暗号并去黑市修好义体。",
		StateNote:    "持有星港怀表与激光匕首",
		Hooks:        "银色鸢尾暗号待日后验证",
		Pinned:       true,
	})
	if err != nil || ch1.ID == 0 {
		t.Fatalf("AppendSessionChapter 1: %v", err)
	}
	ch2, err := st.AppendSessionChapter(ctx, SessionChapter{
		SessionID:    sess.ID,
		ChapterIndex: 2,
		StartTurnID:  turns[4].ID,
		EndTurnID:    turns[5].ID,
		StartFloor:   5,
		EndFloor:     6,
		Title:        "登上翡翠城浮空艇",
		Summary:      "清晨乘浮空艇前往翡翠城。",
		Pinned:       true,
	})
	if err != nil || ch2.ID == 0 {
		t.Fatalf("AppendSessionChapter 2: %v", err)
	}

	// Test sub-millisecond CJK+ASCII BM25 Flashback against cold turns (#1~#6)
	hits := SearchColdTurns(turns, 6, "我们在第七星港雨夜约定的暗号是什么？怀表还在吗", 2)
	if len(hits) == 0 || (hits[0].Floor != 1 && hits[0].Floor != 2) {
		t.Fatalf("expected BM25 flashback to recall floor #1/#2 (starport watch/cipher), got: %+v", hits)
	}

	// Test Fork (ForkSession at turn[4] -> keeps 5 floors, so ch2 (#5~#6) must be auto-excluded while ch1 (#1~#4) survives!)
	forked, err := st.ForkSession(ctx, "sess_mc_fork", sess.ID, turns[4].ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	forkChapters, err := st.ListSessionChapters(ctx, forked.ID)
	if err != nil || len(forkChapters) != 1 || forkChapters[0].Title != "星港雨夜与地下黑市" {
		t.Fatalf("expected fork at floor 5 to keep only ch1 (#1~#4), got: %+v (%v)", forkChapters, err)
	}

	// Test DeleteTurn at turn[4] (floor 5) with truncateAfter=true -> remaining 4 floors, so ch2 (#5~#6) must be auto-pruned on main session too!
	if err := st.DeleteTurn(ctx, turns[4].ID, true); err != nil {
		t.Fatalf("DeleteTurn: %v", err)
	}
	remChapters, err := st.ListSessionChapters(ctx, sess.ID)
	if err != nil || len(remChapters) != 1 || remChapters[0].EndFloor != 4 {
		t.Fatalf("expected DeleteTurn to auto-prune ch2 (#5~#6) leaving ch1 (#1~#4), got: %+v (%v)", remChapters, err)
	}
}


