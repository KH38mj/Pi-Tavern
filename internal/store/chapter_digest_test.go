package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func openDigestTestStore(t *testing.T) *Store {
	t.Helper()
	st := openRollupTestStore(t)
	if _, err := st.db.Exec(digestSchema); err != nil {
		t.Fatalf("install digestSchema: %v", err)
	}
	return st
}

func newDigestTurns(t *testing.T, st *Store, sid string, pairs int) []Turn {
	t.Helper()
	if _, err := st.CreateSession(context.Background(), sid, "card_digest", "提要测试", "", `{}`); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return appendRollupTurns(t, st, sid, pairs)
}

func addDigestChapter(t *testing.T, st *Store, sid string, turns []Turn, start, end int) SessionChapter {
	t.Helper()
	ch, err := st.AppendSessionChapter(context.Background(), SessionChapter{
		SessionID:   sid,
		StartTurnID: turns[start-1].ID,
		EndTurnID:   turns[end-1].ID,
		StartFloor:  start,
		EndFloor:    end,
		Title:       "章",
		Summary:     "一级章节摘要",
		Pinned:      true,
	})
	if err != nil {
		t.Fatalf("AppendSessionChapter: %v", err)
	}
	return *ch
}

func digestTableColumns(t *testing.T, st *Store, table string) string {
	t.Helper()
	rows, err := st.db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

func TestChapterDigestSaveAndListOrderedIsolated(t *testing.T) {
	ctx := context.Background()
	st := openDigestTestStore(t)
	turns := newDigestTurns(t, st, "s1", 4)
	chs := make([]SessionChapter, 0, 4)
	for i := 0; i < 4; i++ {
		chs = append(chs, addDigestChapter(t, st, "s1", turns, i*2+1, i*2+2))
	}
	early := ChapterDigest{SessionID: "s1", View: "view-a", Policy: "p1", Summary: "前段提要", Sources: []SessionChapter{chs[0], chs[1]}}
	late := ChapterDigest{SessionID: "s1", View: "view-a", Policy: "p1", Summary: "后段提要", Sources: []SessionChapter{chs[2], chs[3]}}
	if err := st.SaveDigest(ctx, late); err != nil {
		t.Fatalf("SaveDigest late: %v", err)
	}
	if err := st.SaveDigest(ctx, early); err != nil {
		t.Fatalf("SaveDigest early: %v", err)
	}
	got, err := st.ListDigests(ctx, "s1", "view-a", "p1")
	if err != nil || len(got) != 2 {
		t.Fatalf("ListDigests s1/view-a: %+v err=%v", got, err)
	}
	if got[0].Summary != "前段提要" || got[1].Summary != "后段提要" {
		t.Fatalf("digest floor order lost: %+v", got)
	}
	if len(got[0].Sources) != 2 || got[0].Sources[0] != chs[0] || got[0].Sources[1] != chs[1] || got[1].Sources[0] != chs[2] {
		t.Fatalf("digest sources mismatch: %+v", got)
	}
	if got[0].SessionID != "s1" || got[0].View != "view-a" || got[0].Policy != "p1" {
		t.Fatalf("digest scope lost: %+v", got[0])
	}

	otherView := early
	otherView.View, otherView.Policy, otherView.Summary = "view-b", "p2", "另一视角提要"
	if err := st.SaveDigest(ctx, otherView); err != nil {
		t.Fatalf("cross view same range rejected: %v", err)
	}
	if got, _ := st.ListDigests(ctx, "s1", "view-b", "p2"); len(got) != 1 || got[0].Summary != "另一视角提要" {
		t.Fatalf("cross view list: %+v", got)
	}
	if got, _ := st.ListDigests(ctx, "s1", "view-a", "p1"); len(got) != 2 {
		t.Fatalf("view-a polluted by view-b: %+v", got)
	}

	turns2 := newDigestTurns(t, st, "s2", 2)
	c2 := addDigestChapter(t, st, "s2", turns2, 1, 2)
	c3 := addDigestChapter(t, st, "s2", turns2, 3, 4)
	if err := st.SaveDigest(ctx, ChapterDigest{SessionID: "s2", View: "view-a", Policy: "p1", Summary: "另一局提要", Sources: []SessionChapter{c2, c3}}); err != nil {
		t.Fatalf("cross session same range rejected: %v", err)
	}
	if got, _ := st.ListDigests(ctx, "s2", "view-a", "p1"); len(got) != 1 || got[0].Summary != "另一局提要" {
		t.Fatalf("cross session list: %+v", got)
	}
	if got, _ := st.ListDigests(ctx, "s1", "view-a", "p1"); len(got) != 2 {
		t.Fatalf("s1 polluted by s2: %+v", got)
	}
	if got, err := st.ListDigests(ctx, "missing", "view-a", "p1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty scope should return empty slice: %+v err=%v", got, err)
	}
	if cols := digestTableColumns(t, st, "chapter_digests"); cols != "id,session_id,view,policy,summary" {
		t.Fatalf("digest table stores more than minimal fields: %s", cols)
	}
	if cols := digestTableColumns(t, st, "chapter_digest_sources"); cols != "digest_id,chapter_id,seq" {
		t.Fatalf("digest source map stores more than ids: %s", cols)
	}
}

func twoChapterDigest(sid, view, policy, summary string, chs []SessionChapter) ChapterDigest {
	return ChapterDigest{SessionID: sid, View: view, Policy: policy, Summary: summary, Sources: []SessionChapter{chs[0], chs[1]}}
}

func TestChapterDigestRejectsBadInputAndStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	st := openDigestTestStore(t)
	turns := newDigestTurns(t, st, "s1", 9)
	chs := make([]SessionChapter, 0, 9)
	for i := 0; i < 9; i++ {
		chs = append(chs, addDigestChapter(t, st, "s1", turns, i*2+1, i*2+2))
	}
	base := twoChapterDigest("s1", "view-a", "p1", "有效提要", chs)
	invalid := func(label string, mutate func(*ChapterDigest)) {
		t.Helper()
		d := base
		d.Sources = append([]SessionChapter(nil), base.Sources...)
		mutate(&d)
		if err := st.SaveDigest(ctx, d); !errors.Is(err, ErrChapterDigestInvalid) {
			t.Fatalf("%s: want ErrChapterDigestInvalid, got %v", label, err)
		}
	}
	invalid("ephemeral", func(d *ChapterDigest) { d.SessionID = EphemeralPrefix + "draft" })
	invalid("empty session", func(d *ChapterDigest) { d.SessionID = "" })
	invalid("empty view", func(d *ChapterDigest) { d.View = "  " })
	invalid("empty policy", func(d *ChapterDigest) { d.Policy = "" })
	invalid("long view", func(d *ChapterDigest) { d.View = strings.Repeat("v", 129) })
	invalid("empty summary", func(d *ChapterDigest) { d.Summary = " \n\t" })
	invalid("overlong summary", func(d *ChapterDigest) { d.Summary = strings.Repeat("字", MaxDigestSummaryBytes) })
	invalid("nil sources", func(d *ChapterDigest) { d.Sources = nil })
	invalid("one source", func(d *ChapterDigest) { d.Sources = d.Sources[:1] })
	invalid("duplicate source", func(d *ChapterDigest) { d.Sources[1] = d.Sources[0] })
	invalid("floor gap", func(d *ChapterDigest) { d.Sources[1] = chs[2] })
	invalid("foreign session source", func(d *ChapterDigest) { d.Sources[1].SessionID = "other" })
	invalid("disabled snapshot", func(d *ChapterDigest) { d.Sources[1].Pinned = false })
	invalid("zero chapter id", func(d *ChapterDigest) { d.Sources[1].ID = 0 })

	conflict := func(label string, mutate func(*ChapterDigest)) {
		t.Helper()
		d := base
		d.Sources = append([]SessionChapter(nil), base.Sources...)
		mutate(&d)
		if err := st.SaveDigest(ctx, d); !errors.Is(err, ErrChapterDigestConflict) {
			t.Fatalf("%s: want ErrChapterDigestConflict, got %v", label, err)
		}
		if got, err := st.ListDigests(ctx, "s1", "view-a", "p1"); err != nil || len(got) != 0 {
			t.Fatalf("%s persisted partial digest: %+v err=%v", label, got, err)
		}
	}
	conflict("edited summary snapshot", func(d *ChapterDigest) { d.Sources[1].Summary = "伪造摘要" })
	conflict("edited title snapshot", func(d *ChapterDigest) { d.Sources[0].Title = "伪造标题" })
	conflict("edited timestamp snapshot", func(d *ChapterDigest) { d.Sources[0].UpdatedAt++ })
	conflict("forged chapter id", func(d *ChapterDigest) { d.Sources[1].ID = chs[2].ID })

	valid := base
	valid.Sources = append([]SessionChapter(nil), base.Sources...)
	if err := st.SaveDigest(ctx, valid); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
	tooMany := base
	tooMany.Sources = append([]SessionChapter(nil), chs...)
	if err := st.SaveDigest(ctx, tooMany); !errors.Is(err, ErrChapterDigestInvalid) {
		t.Fatalf("9 sources: want ErrChapterDigestInvalid, got %v", err)
	}
}

func TestChapterDigestRejectsDuplicateAndOverlap(t *testing.T) {
	ctx := context.Background()
	st := openDigestTestStore(t)
	turns := newDigestTurns(t, st, "s1", 4)
	chs := make([]SessionChapter, 0, 4)
	for i := 0; i < 4; i++ {
		chs = append(chs, addDigestChapter(t, st, "s1", turns, i*2+1, i*2+2))
	}
	save := func(label string, src []SessionChapter, want error) {
		t.Helper()
		d := ChapterDigest{SessionID: "s1", View: "view-a", Policy: "p1", Summary: label, Sources: src}
		if err := st.SaveDigest(ctx, d); !errors.Is(err, want) {
			t.Fatalf("%s: want %v got %v", label, want, err)
		}
	}
	save("first", chs[0:2], nil)
	save("duplicate", chs[0:2], ErrChapterDigestConflict)
	save("overlap", chs[1:3], ErrChapterDigestConflict)
	save("adjacent", chs[2:4], nil)
	save("duplicate tail", chs[2:4], ErrChapterDigestConflict)
	if got, err := st.ListDigests(ctx, "s1", "view-a", "p1"); err != nil || len(got) != 2 || got[0].Summary != "first" || got[1].Summary != "adjacent" {
		t.Fatalf("unexpected digests after overlap checks: %+v err=%v", got, err)
	}
}

func TestChapterDigestInvalidatedByChapterTurnAndSessionChanges(t *testing.T) {
	ctx := context.Background()
	st := openDigestTestStore(t)
	setup := func(sid string) ([]Turn, []SessionChapter) {
		t.Helper()
		turns := newDigestTurns(t, st, sid, 4)
		chs := []SessionChapter{addDigestChapter(t, st, sid, turns, 1, 2), addDigestChapter(t, st, sid, turns, 3, 4)}
		if err := st.SaveDigest(ctx, twoChapterDigest(sid, "view-a", "p1", "提要", chs)); err != nil {
			t.Fatalf("setup digest: %v", err)
		}
		return turns, chs
	}
	assertGone := func(label, sid string) {
		t.Helper()
		got, err := st.ListDigests(ctx, sid, "view-a", "p1")
		if err != nil || len(got) != 0 {
			t.Fatalf("%s: digest survived: %+v err=%v", label, got, err)
		}
	}

	_, chs := setup("edit")
	if _, err := st.UpdateSessionChapter(ctx, "edit", chs[0].ID, "", "改写后的一级摘要", "", "", true); err != nil {
		t.Fatal(err)
	}
	assertGone("chapter edit", "edit")
	if err := st.SaveDigest(ctx, twoChapterDigest("edit", "view-a", "p1", "迟到提要", chs)); !errors.Is(err, ErrChapterDigestConflict) {
		t.Fatalf("stale snapshot after edit: want conflict got %v", err)
	}
	if _, err := st.UpdateSessionChapter(ctx, "edit", chs[0].ID, "", "一级章节摘要", "", "", true); err != nil {
		t.Fatal(err)
	}
	assertGone("chapter edit revert", "edit")

	_, chs = setup("disable")
	if _, err := st.UpdateSessionChapter(ctx, "disable", chs[1].ID, "", "一级章节摘要", "", "", false); err != nil {
		t.Fatal(err)
	}
	assertGone("chapter disable", "disable")
	if _, err := st.UpdateSessionChapter(ctx, "disable", chs[1].ID, "", "一级章节摘要", "", "", true); err != nil {
		t.Fatal(err)
	}
	assertGone("chapter re-enable", "disable")

	_, chs = setup("delch")
	if err := st.DeleteSessionChapter(ctx, "delch", chs[0].ID); err != nil {
		t.Fatal(err)
	}
	assertGone("chapter delete", "delch")

	turns, _ := setup("turnedit")
	if _, err := st.UpdateTurnContent(ctx, turns[0].ID, "玩家改写"); err != nil {
		t.Fatal(err)
	}
	assertGone("turn edit", "turnedit")
	if _, err := st.UpdateTurnContent(ctx, turns[0].ID, turns[0].Content); err != nil {
		t.Fatal(err)
	}
	assertGone("turn edit revert", "turnedit")

	turns, _ = setup("turndel")
	if err := st.DeleteTurn(ctx, turns[3].ID, false); err != nil {
		t.Fatal(err)
	}
	assertGone("turn delete", "turndel")

	_, _ = setup("sessdel")
	if err := st.DeleteSession(ctx, "sessdel"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"chapter_digests", "chapter_digest_sources"} {
		var n int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s rows left after DeleteSession: %d err=%v", table, n, err)
		}
	}
}
