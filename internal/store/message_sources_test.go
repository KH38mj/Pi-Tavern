package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type msFixture struct {
	s         *Store
	sid, card string
	turnID    int64
	chapterID int64
	memA      int64
	memB      int64
	memC      int64
	memCh     int64
	pages     []MessagePage
	order     []string
	epoch     int64
}

func msOpen(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func msRows(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%v", vals))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func msSnapshot(t *testing.T, s *Store, sid, card string) string {
	t.Helper()
	parts := []struct {
		q    string
		args []any
	}{
		{`SELECT id, role, content, state_json FROM turns WHERE session_id=? ORDER BY id`, []any{sid}},
		{`SELECT turn_id, slot, candidate_id, selection_epoch FROM message_candidates WHERE session_id=? ORDER BY turn_id, slot`, []any{sid}},
		{`SELECT turn_id, candidate_id, revision, vars_json, init_from FROM message_state WHERE session_id=? ORDER BY turn_id, candidate_id`, []any{sid}},
		{`SELECT session_id, turn_id FROM message_reordering ORDER BY session_id, turn_id`, nil},
		{`SELECT state_revision, vars_json, wi_state_json FROM sessions WHERE id=?`, []any{sid}},
		{`SELECT id, content, source_swipe_index, active, importance, confidence, updated_at FROM memories WHERE card_id=? ORDER BY id`, []any{card}},
		{`SELECT id, memory_id, source_swipe_index, active FROM memory_forgets WHERE card_id=? ORDER BY id`, []any{card}},
		{`SELECT memory_id, chapter_id FROM memory_origins WHERE memory_id IN (SELECT id FROM memories WHERE card_id=?) ORDER BY memory_id`, []any{card}},
		{`SELECT session_id, memory_id, revision, action, content, reason, anchor, previous, since_turn, locked, hidden FROM memory_changes WHERE session_id=? ORDER BY memory_id, revision`, []any{sid}},
		{`SELECT id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor, title, summary, state_note, hooks, pinned FROM session_chapters WHERE session_id=? ORDER BY id`, []any{sid}},
	}
	var b strings.Builder
	for i, p := range parts {
		fmt.Fprintf(&b, "#%d\n%s\n", i, strings.Join(msRows(t, s, p.q, p.args...), "\n"))
	}
	return b.String()
}

func msMemoryID(t *testing.T, s *Store, card, content string) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRow(`SELECT id FROM memories WHERE card_id=? AND content=?`, card, content).Scan(&id); err != nil {
		t.Fatalf("memory %q: %v", content, err)
	}
	return id
}

type msOp struct {
	kind string
	body any
}

func msRegenerate(t *testing.T, s *Store, sid, content string, ops ...msOp) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.BeginTurnTransaction(ctx, sid, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, op := range ops {
		if err := s.StageTurnOperation(ctx, tx, fmt.Sprintf("ms-call-%d", i), op.kind, op.body); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Regenerate: true, Content: content}); err != nil {
		t.Fatal(err)
	}
}

func msBuildFixture(t *testing.T) *msFixture {
	t.Helper()
	ctx := context.Background()
	s := msOpen(t)
	sid, card := "ms-session", "ms-card"
	if _, err := s.CreateSession(ctx, sid, card, "换序身份", "", `{"hp":10}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendTurn(ctx, sid, "user", "开场白", ""); err != nil {
		t.Fatal(err)
	}
	turn, err := s.AppendTurn(ctx, sid, "assistant", "正文A", "")
	if err != nil {
		t.Fatal(err)
	}
	ma, err := s.AddMemoryWithSource(ctx, card, "story", "候选A记忆", sid, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReviseMemory(ctx, MemoryChange{
		SessionID: sid, ID: ma.ID, Action: "replace", Content: "候选A记忆·手工修订", Reason: "手工修正",
	}); err != nil {
		t.Fatal(err)
	}
	msRegenerate(t, s, sid, "正文B", msOp{"memory_save", StagedMemoryPayload{Category: "story", Content: "候选B记忆"}})
	mbID := msMemoryID(t, s, card, "候选B记忆")
	msRegenerate(t, s, sid, "正文C",
		msOp{"memory_save", StagedMemoryPayload{Category: "story", Content: "候选C记忆"}},
		msOp{"memory_forget", StagedMemoryPayload{MemoryID: mbID}},
	)
	turns, err := s.ListTurns(ctx, sid)
	if err != nil || len(turns) != 2 {
		t.Fatalf("turns %d err %v", len(turns), err)
	}
	ch, err := s.CommitChapterRollup(ctx, ChapterRollupCommit{
		SessionID: sid,
		Snapshot:  CaptureChapterRollupSnapshot(turns, 1, nil),
		Chapter:   SessionChapter{Title: "卷宗", Summary: "摘要", Hooks: "钩子", Pinned: true},
		Memories:  []ChapterRollupMemory{{Category: "story", Content: "章节提取事实"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pages, err := s.MessagePages(ctx, sid, turn.ID)
	if err != nil || len(pages) != 3 || !pages[2].Selected {
		t.Fatalf("pages %#v err %v", pages, err)
	}
	return &msFixture{
		s: s, sid: sid, card: card, turnID: turn.ID, chapterID: ch.ID,
		memA: ma.ID, memB: mbID,
		memC:  msMemoryID(t, s, card, "候选C记忆"),
		memCh: msMemoryID(t, s, card, "章节提取事实"),
		pages: pages,
		order: []string{pages[2].CandidateID, pages[0].CandidateID, pages[1].CandidateID},
		epoch: pages[0].SelectionEpoch,
	}
}

func msVisible(t *testing.T, s *Store, card, sid, query string) []string {
	t.Helper()
	items, err := s.SearchMemoriesVisible(context.Background(), card, sid, query, 50)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Content)
	}
	sort.Strings(out)
	return out
}

func msWantVisible(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("visible=%v want=%v", got, want)
	}
}

func msTurnSwipe(t *testing.T, s *Store, tid int64) (int, []string) {
	t.Helper()
	var raw string
	if err := s.db.QueryRow(`SELECT state_json FROM turns WHERE id=?`, tid).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var st TurnState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	contents := make([]string, 0, len(st.Swipes))
	for _, sw := range st.Swipes {
		contents = append(contents, sw.Content)
	}
	return st.SwipeIndex, contents
}

type msMemState struct {
	content       string
	swipe, active int
}

func msReadMemories(t *testing.T, s *Store, card string) map[int64]msMemState {
	t.Helper()
	rows, err := s.db.Query(`SELECT id, content, source_swipe_index, active FROM memories WHERE card_id=? ORDER BY id`, card)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]msMemState{}
	for rows.Next() {
		var id int64
		var st msMemState
		if err := rows.Scan(&id, &st.content, &st.swipe, &st.active); err != nil {
			t.Fatal(err)
		}
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

type msForgetState struct {
	memoryID      int64
	swipe, active int
}

func msReadForgets(t *testing.T, s *Store, card string) []msForgetState {
	t.Helper()
	rows, err := s.db.Query(`SELECT memory_id, source_swipe_index, active FROM memory_forgets WHERE card_id=? ORDER BY id`, card)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []msForgetState
	for rows.Next() {
		var f msForgetState
		if err := rows.Scan(&f.memoryID, &f.swipe, &f.active); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReorderMessagePagesPreservesSourcesByIdentity(t *testing.T) {
	ctx := context.Background()
	fx := msBuildFixture(t)
	if err := fx.s.ReorderMessagePages(ctx, fx.sid, fx.turnID, fx.epoch, fx.order); err != nil {
		t.Fatal(err)
	}
	pages, err := fx.s.MessagePages(ctx, fx.sid, fx.turnID)
	if err != nil {
		t.Fatal(err)
	}
	for newSlot, oldSlot := range []int{2, 0, 1} {
		p := pages[newSlot]
		if p.CandidateID != fx.pages[oldSlot].CandidateID {
			t.Fatalf("slot %d identity got %s want %s", newSlot, p.CandidateID, fx.pages[oldSlot].CandidateID)
		}
		if p.Selected != (newSlot == 0) || p.Revision != fx.pages[oldSlot].Revision {
			t.Fatalf("slot %d selection/revision lost: %#v", newSlot, p)
		}
		if p.SelectionEpoch <= fx.pages[oldSlot].SelectionEpoch {
			t.Fatalf("slot %d epoch not advanced: %d", newSlot, p.SelectionEpoch)
		}
	}
	if idx, contents := msTurnSwipe(t, fx.s, fx.turnID); idx != 0 || strings.Join(contents, "|") != "正文C|正文A|正文B" {
		t.Fatalf("turn swipe state %d %v", idx, contents)
	}

	wantMem := map[int64]msMemState{
		fx.memA:  {"候选A记忆", 1, 0},
		fx.memB:  {"候选B记忆", 2, 0},
		fx.memC:  {"候选C记忆", 0, 1},
		fx.memCh: {"章节提取事实", 0, 1},
	}
	gotMem := msReadMemories(t, fx.s, fx.card)
	if len(gotMem) != len(wantMem) {
		t.Fatalf("memories=%+v", gotMem)
	}
	for id, want := range wantMem {
		if got := gotMem[id]; got != want {
			t.Fatalf("memory %d got=%+v want=%+v", id, got, want)
		}
	}
	wantForget := []msForgetState{{fx.memB, 0, 1}}
	if got := msReadForgets(t, fx.s, fx.card); len(got) != 1 || got[0] != wantForget[0] {
		t.Fatalf("forgets=%+v want=%+v", got, wantForget)
	}

	origins := map[int64]int64{}
	for _, line := range msRows(t, fx.s, `SELECT memory_id, chapter_id FROM memory_origins WHERE memory_id IN (SELECT id FROM memories WHERE card_id=?) ORDER BY memory_id`, fx.card) {
		var id, ch int64
		if _, err := fmt.Sscanf(strings.Trim(line, "[]"), "%d %d", &id, &ch); err != nil {
			t.Fatal(err)
		}
		origins[id] = ch
	}
	if len(origins) != 4 || origins[fx.memCh] != fx.chapterID || origins[fx.memA] != 0 || origins[fx.memB] != 0 || origins[fx.memC] != 0 {
		t.Fatalf("origins=%v", origins)
	}
	changes := msRows(t, fx.s, `SELECT memory_id, revision, action, content, reason FROM memory_changes WHERE session_id=? ORDER BY memory_id, revision`, fx.sid)
	if len(changes) != 1 || changes[0] != fmt.Sprintf("[%d 1 replace 候选A记忆·手工修订 手工修正]", fx.memA) {
		t.Fatalf("changes=%v", changes)
	}
	chapters, err := fx.s.ListSessionChapters(ctx, fx.sid)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters=%#v err=%v", chapters, err)
	}
	if ch := chapters[0]; ch.ID != fx.chapterID || ch.Title != "卷宗" || ch.StartFloor != 1 || ch.EndFloor != 2 || ch.EndTurnID != fx.turnID {
		t.Fatalf("chapter=%+v", ch)
	}

	// Selected identity C keeps its memory and chapter memory visible.
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "候选"), "候选C记忆")
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "章节"), "章节提取事实")

	// New slot 1 is candidate A: its manual revision resurfaces with it.
	if _, _, err := fx.s.SwitchTurnSwipeWithSession(ctx, fx.turnID, 1); err != nil {
		t.Fatal(err)
	}
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "候选"), "候选A记忆·手工修订")
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "章节"))
	if got := msReadForgets(t, fx.s, fx.card); len(got) != 1 || got[0] != (msForgetState{fx.memB, 0, 0}) {
		t.Fatalf("forgets after slot1=%+v", got)
	}

	// New slot 2 is candidate B: the forget tombstone is inactive there.
	if _, _, err := fx.s.SwitchTurnSwipeWithSession(ctx, fx.turnID, 2); err != nil {
		t.Fatal(err)
	}
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "候选"), "候选B记忆")
	msWantVisible(t, msVisible(t, fx.s, fx.card, fx.sid, "章节"))
}

func TestReorderMessagePagesRejectsUnmappedOrderAtomically(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		ids  func(o []string) []string
	}{
		{"missing", func(o []string) []string { return append([]string{}, o[:2]...) }},
		{"unknown", func(o []string) []string { return []string{o[0], o[1], "c_missing"} }},
		{"duplicate", func(o []string) []string { return []string{o[0], o[1], o[0]} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := msBuildFixture(t)
			before := msSnapshot(t, fx.s, fx.sid, fx.card)
			err := fx.s.ReorderMessagePages(ctx, fx.sid, fx.turnID, fx.epoch, tc.ids(fx.order))
			if !errors.Is(err, ErrMessageShape) {
				t.Fatalf("got %v want %v", err, ErrMessageShape)
			}
			if after := msSnapshot(t, fx.s, fx.sid, fx.card); after != before {
				t.Fatalf("rejected reorder left partial state\nbefore:\n%s\nafter:\n%s", before, after)
			}
			pages, err := fx.s.MessagePages(ctx, fx.sid, fx.turnID)
			if err != nil {
				t.Fatal(err)
			}
			for i, p := range pages {
				if p.CandidateID != fx.pages[i].CandidateID || p.Selected != fx.pages[i].Selected {
					t.Fatalf("slot %d changed: %#v", i, p)
				}
			}
		})
	}
}

func TestReorderMessagePagesTriggerFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	fx := msBuildFixture(t)
	before := msSnapshot(t, fx.s, fx.sid, fx.card)
	if _, err := fx.s.db.Exec(`CREATE TRIGGER ms_reject_reorder BEFORE UPDATE OF state_revision ON sessions BEGIN SELECT RAISE(ABORT,'injected reorder failure'); END`); err != nil {
		t.Fatal(err)
	}
	err := fx.s.ReorderMessagePages(ctx, fx.sid, fx.turnID, fx.epoch, fx.order)
	if err == nil || !strings.Contains(err.Error(), "injected reorder failure") {
		t.Fatalf("got %v want injected failure", err)
	}
	if after := msSnapshot(t, fx.s, fx.sid, fx.card); after != before {
		t.Fatalf("failed reorder left partial state\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if n := len(msRows(t, fx.s, `SELECT session_id, turn_id FROM message_reordering`)); n != 0 {
		t.Fatalf("left %d message_reordering rows", n)
	}
	if _, err := fx.s.db.Exec(`DROP TRIGGER ms_reject_reorder`); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.ReorderMessagePages(ctx, fx.sid, fx.turnID, fx.epoch, fx.order); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	pages, err := fx.s.MessagePages(ctx, fx.sid, fx.turnID)
	if err != nil {
		t.Fatal(err)
	}
	for i, oldSlot := range []int{2, 0, 1} {
		if pages[i].CandidateID != fx.pages[oldSlot].CandidateID || pages[i].Selected != (i == 0) {
			t.Fatalf("slot %d after retry: %#v", i, pages[i])
		}
	}
	if got := msReadForgets(t, fx.s, fx.card); len(got) != 1 || got[0] != (msForgetState{fx.memB, 0, 1}) {
		t.Fatalf("forgets after retry=%+v", got)
	}
}
