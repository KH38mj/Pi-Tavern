package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func dpChapter(id int64, sid string, idx, startFloor, endFloor int, summary string) store.SessionChapter {
	return store.SessionChapter{
		ID: id, SessionID: sid, ChapterIndex: idx,
		StartTurnID: int64(startFloor * 10), EndTurnID: int64(endFloor * 10),
		StartFloor: startFloor, EndFloor: endFloor,
		Title: "章" + string(rune('0'+idx)), Summary: summary,
		StateNote: "状态", Hooks: "伏笔", Pinned: true,
		CreatedAt: 100 + id, UpdatedAt: 200 + id,
	}
}

func dpDigest(sid, view, policy, summary string, sources ...store.SessionChapter) store.ChapterDigest {
	return store.ChapterDigest{SessionID: sid, View: view, Policy: policy, Summary: summary, Sources: sources}
}

func dpEqual(a, b []store.SessionChapter) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func dpTurns(n int) []store.Turn {
	out := make([]store.Turn, n)
	for i := range out {
		out[i] = store.Turn{ID: int64((i + 1) * 10)}
	}
	return out
}

func TestProjectDigestPrefixReplacesContiguousRangeAndPreservesCut(t *testing.T) {
	const sid, view, policy = "sess-1", "view-a", "pol-v1"
	ch1 := dpChapter(1, sid, 1, 1, 2, strings.Repeat("很长的一级剧情摘要甲", 6))
	ch2 := dpChapter(2, sid, 2, 3, 4, strings.Repeat("很长的一级剧情摘要乙", 6))
	ch3 := dpChapter(3, sid, 3, 5, 6, strings.Repeat("很长的一级剧情摘要丙", 6))
	ch4 := dpChapter(4, sid, 4, 7, 8, strings.Repeat("很长的一级剧情摘要丁", 6))
	chapters := []store.SessionChapter{ch1, ch2, ch3, ch4}
	orig := append([]store.SessionChapter(nil), chapters...)
	turns := dpTurns(10)
	usable, cut := store.SelectChapterPrefix(turns, chapters)
	if cut != 8 {
		t.Fatalf("setup cut = %d", cut)
	}
	digests := []store.ChapterDigest{
		dpDigest(sid, view, policy, "前六楼合并提要。", ch1, ch2, ch3),
	}
	got := projectDigestPrefix(usable, digests, sid, view, policy, false)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
	}
	v := got[0]
	if v.StartFloor != 1 || v.EndFloor != 6 || v.StartTurnID != ch1.StartTurnID || v.EndTurnID != ch3.EndTurnID {
		t.Fatalf("virtual range mismatch: %+v", v)
	}
	if !v.Pinned || v.Summary != "前六楼合并提要。" {
		t.Fatalf("virtual content mismatch: %+v", v)
	}
	if got[1] != ch4 {
		t.Fatalf("tail chapter changed: %+v", got[1])
	}
	if !dpEqual(chapters, orig) || usable[0] != ch1 || usable[2] != ch3 {
		t.Fatal("input slices were mutated")
	}
	if len(FormatFrozenChaptersPrefix(got, false)) >= len(FormatFrozenChaptersPrefix(usable, false)) {
		t.Fatal("digest projection must strictly shorten formatted prefix with wrapper")
	}
	pUsable, pCut := store.SelectChapterPrefix(turns, got)
	if pCut != cut || len(pUsable) != len(got) || pUsable[0] != got[0] || pUsable[1] != got[1] {
		t.Fatalf("projected prefix cut=%d usable=%+v, want cut %d", pCut, pUsable, cut)
	}
}

func TestProjectDigestPrefixRejectsStaleScopeAndBadValues(t *testing.T) {
	const sid, view, policy = "sess-1", "view-a", "pol-v1"
	base := []store.SessionChapter{
		dpChapter(1, sid, 1, 1, 2, strings.Repeat("长摘要甲", 8)),
		dpChapter(2, sid, 2, 3, 4, strings.Repeat("长摘要乙", 8)),
		dpChapter(3, sid, 3, 5, 6, strings.Repeat("长摘要丙", 8)),
	}
	ok := dpDigest(sid, view, policy, "合并提要。", base[0], base[1])
	cases := []struct {
		name    string
		ch      []store.SessionChapter
		d       []store.ChapterDigest
		s, v, p string
	}{
		{"wrong view", base, []store.ChapterDigest{ok}, sid, "view-b", policy},
		{"wrong policy", base, []store.ChapterDigest{ok}, sid, view, "pol-v2"},
		{"wrong session", base, []store.ChapterDigest{ok}, "other", view, policy},
		{"stale summary", base, []store.ChapterDigest{func() store.ChapterDigest {
			d := ok
			d.Sources = append([]store.SessionChapter(nil), ok.Sources...)
			d.Sources[1].Summary = "改过"
			return d
		}()}, sid, view, policy},
		{"stale metadata", base, []store.ChapterDigest{func() store.ChapterDigest {
			d := ok
			d.Sources = append([]store.SessionChapter(nil), ok.Sources...)
			d.Sources[0].UpdatedAt++
			return d
		}()}, sid, view, policy},
		{"stale state note", base, []store.ChapterDigest{func() store.ChapterDigest {
			d := ok
			d.Sources = append([]store.SessionChapter(nil), ok.Sources...)
			d.Sources[0].Hooks = ""
			return d
		}()}, sid, view, policy},
		{"one source", base, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[0])}, sid, view, policy},
		{"nine sources", base, []store.ChapterDigest{func() store.ChapterDigest {
			var srcs []store.SessionChapter
			for i := 0; i < 9; i++ {
				srcs = append(srcs, base[i%3])
			}
			return dpDigest(sid, view, policy, "短", srcs...)
		}()}, sid, view, policy},
		{"gap", base, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[0], base[2])}, sid, view, policy},
		{"out of range", base, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[1], dpChapter(9, sid, 9, 5, 6, "不存在"))}, sid, view, policy},
		{"out of order", base, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[1], base[0])}, sid, view, policy},
		{"duplicate source", base, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[0], base[0])}, sid, view, policy},
		{"empty summary", base, []store.ChapterDigest{dpDigest(sid, view, policy, "   ", base[0], base[1])}, sid, view, policy},
		{"oversized summary", base, []store.ChapterDigest{dpDigest(sid, view, policy, strings.Repeat("x", store.MaxDigestSummaryBytes+1), base[0], base[1])}, sid, view, policy},
		{"nul summary", base, []store.ChapterDigest{dpDigest(sid, view, policy, "ok\x00bad", base[0], base[1])}, sid, view, policy},
		{"bad scope sid", base, []store.ChapterDigest{ok}, " bad", view, policy},
		{"empty scope view", base, []store.ChapterDigest{ok}, sid, "", policy},
		{"ephemeral sid", base, []store.ChapterDigest{ok}, "tmp_abc", view, policy},
		{"unpinned digest source", []store.SessionChapter{base[0], func() store.SessionChapter {
			c := base[1]
			c.Pinned = false
			return c
		}()}, []store.ChapterDigest{dpDigest(sid, view, policy, "短", base[0], base[1])}, sid, view, policy},
		{"non shortening", []store.SessionChapter{
			dpChapter(1, sid, 1, 1, 2, "短"),
			dpChapter(2, sid, 2, 3, 4, "短"),
		}, []store.ChapterDigest{dpDigest(sid, view, policy, strings.Repeat("长", 200), func() store.SessionChapter {
			c := dpChapter(1, sid, 1, 1, 2, "短")
			return c
		}(), dpChapter(2, sid, 2, 3, 4, "短"))}, sid, view, policy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]store.SessionChapter(nil), tc.ch...)
			got := projectDigestPrefix(tc.ch, tc.d, tc.s, tc.v, tc.p, false)
			if !dpEqual(got, tc.ch) {
				t.Fatalf("must fall back to original chapters, got %+v", got)
			}
			if !dpEqual(tc.ch, orig) {
				t.Fatal("input mutated")
			}
		})
	}
}

func TestProjectDigestPrefixRejectsOverlapAndKeepsOtherDigest(t *testing.T) {
	const sid, view, policy = "sess-1", "view-a", "pol-v1"
	chs := []store.SessionChapter{
		dpChapter(1, sid, 1, 1, 2, strings.Repeat("一级甲", 12)),
		dpChapter(2, sid, 2, 3, 4, strings.Repeat("一级乙", 12)),
		dpChapter(3, sid, 3, 5, 6, strings.Repeat("一级丙", 12)),
		dpChapter(4, sid, 4, 7, 8, strings.Repeat("一级丁", 12)),
	}
	first := dpDigest(sid, view, policy, "一二楼合并。", chs[0], chs[1])
	overlap := dpDigest(sid, view, policy, "二三四楼合并。", chs[1], chs[2], chs[3])
	other := dpDigest(sid, view, policy, "其余范围不适用。", chs[0], chs[1])
	got := projectDigestPrefix(chs, []store.ChapterDigest{first, overlap, other}, sid, view, policy, false)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if got[0].Summary != first.Summary || got[0].StartFloor != 1 || got[0].EndFloor != 4 {
		t.Fatalf("first digest not applied: %+v", got[0])
	}
	if got[1] != chs[2] || got[2] != chs[3] {
		t.Fatalf("overlapping digest must fall back, got %+v", got)
	}
	// A digest arriving before an overlapping earlier-floor one still wins deterministically.
	rev := projectDigestPrefix(chs, []store.ChapterDigest{overlap}, sid, view, policy, false)
	if len(rev) != 2 || rev[0] != chs[0] || rev[1].StartFloor != 3 || rev[1].EndFloor != 8 {
		t.Fatalf("single digest should apply to its exact range: %+v", rev)
	}
	if !dpEqual(chs, []store.SessionChapter{chs[0], chs[1], chs[2], chs[3]}) {
		t.Fatal("input mutated")
	}
}

func TestProjectDigestPrefixFromStoredDigestsAndInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "digest.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	const sid, view, policy = "stored-sess", "view-a", "pol-v1"
	if _, err := st.CreateSession(ctx, sid, "card-dp", "提要来源", "", `{}`); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 8; i++ {
		if _, err := st.AppendTurn(ctx, sid, "user", "旧楼", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
	}
	turns, err := st.ListTurns(ctx, sid)
	if err != nil || len(turns) != 8 {
		t.Fatalf("ListTurns: %d err=%v", len(turns), err)
	}
	for i := 0; i < 3; i++ {
		ch := store.SessionChapter{SessionID: sid, StartTurnID: turns[i*2].ID, EndTurnID: turns[i*2+1].ID,
			StartFloor: i*2 + 1, EndFloor: i*2 + 2, Title: "章", Summary: strings.Repeat("一级长摘要", 12), Pinned: true}
		if _, err := st.AppendSessionChapter(ctx, ch); err != nil {
			t.Fatalf("AppendSessionChapter: %v", err)
		}
	}
	chs, err := st.ListSessionChapters(ctx, sid)
	if err != nil || len(chs) != 3 {
		t.Fatalf("ListSessionChapters: %+v err=%v", chs, err)
	}
	usable, cut := store.SelectChapterPrefix(turns, chs)
	if cut != 6 {
		t.Fatalf("cut = %d, want 6", cut)
	}
	d := store.ChapterDigest{SessionID: sid, View: view, Policy: policy, Summary: "前四楼合并提要。", Sources: []store.SessionChapter{chs[0], chs[1]}}
	if err := st.SaveDigest(ctx, d); err != nil {
		t.Fatalf("SaveDigest: %v", err)
	}
	digests, err := st.ListDigests(ctx, sid, view, policy)
	if err != nil || len(digests) != 1 {
		t.Fatalf("ListDigests: %+v err=%v", digests, err)
	}
	got := projectDigestPrefix(usable, digests, sid, view, policy, false)
	if len(got) != 2 || got[0].Summary != d.Summary || got[0].StartFloor != 1 || got[0].EndFloor != 4 || got[1] != chs[2] {
		t.Fatalf("stored digest projection mismatch: %+v", got)
	}
	if other := projectDigestPrefix(usable, digests, sid, "view-b", policy, false); !dpEqual(other, usable) {
		t.Fatalf("other view must not reuse digest: %+v", other)
	}
	if _, err := st.UpdateSessionChapter(ctx, sid, chs[0].ID, "", strings.Repeat("一级长摘要改了", 12), "状态", "伏笔", true); err != nil {
		t.Fatalf("UpdateSessionChapter: %v", err)
	}
	stale, err := st.ListDigests(ctx, sid, view, policy)
	if err != nil || len(stale) != 0 {
		t.Fatalf("edited source must invalidate digest: %+v err=%v", stale, err)
	}
	fallback := projectDigestPrefix(usable, stale, sid, view, policy, false)
	if !dpEqual(fallback, usable) {
		t.Fatalf("stale digest must fall back to original chapters: %+v", fallback)
	}
}
