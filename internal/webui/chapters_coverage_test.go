package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

type chapterAPIFixture struct {
	st    *store.Store
	sess  *store.Session
	turns []store.Turn
	srv   *httptest.Server
}

func chapterAPIFloorText(i int) string {
	names := []string{
		"alpha 钟楼钥匙",
		"beta 长街",
		"gamma 旧信",
		"delta 渡口",
		"epsilon 暗门",
		"zeta 灯火",
		"eta 雨夜",
		"theta 钟声",
		"iota 星港怀表",
		"kappa 船票",
		"lambda 约定",
		"mu 归途",
	}
	if i >= 1 && i <= len(names) {
		return fmt.Sprintf("楼层%d %s", i, names[i-1])
	}
	return fmt.Sprintf("楼层%d 额外内容", i)
}

func newChapterAPIFixture(t *testing.T, turnCount int, buildChapters func(turns []store.Turn) []store.SessionChapter) *chapterAPIFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "chapters_api_cov.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg, _ := st.GetSettings(ctx, true)
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "sess_chapters_api_cov", store.ScratchCardID, "章节 API 覆盖", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 1; i <= turnCount; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, sess.ID, role, chapterAPIFloorText(i), ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) != turnCount {
		t.Fatalf("ListTurns len=%d err=%v", len(turns), err)
	}
	if buildChapters != nil {
		for _, ch := range buildChapters(turns) {
			ch.SessionID = sess.ID
			if _, err := st.AppendSessionChapter(ctx, ch); err != nil {
				t.Fatalf("AppendSessionChapter: %v", err)
			}
		}
	}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: t.TempDir()}))
	t.Cleanup(func() {
		srv.Close()
		_ = st.Close()
	})
	return &chapterAPIFixture{st: st, sess: sess, turns: turns, srv: srv}
}

func chapterAPIMakeChapter(idx, startFloor, endFloor int, turns []store.Turn, pinned bool, summary string) store.SessionChapter {
	return store.SessionChapter{
		ChapterIndex: idx,
		StartTurnID:  turns[startFloor-1].ID,
		EndTurnID:    turns[endFloor-1].ID,
		StartFloor:   startFloor,
		EndFloor:     endFloor,
		Title:        fmt.Sprintf("章节%d", idx),
		Summary:      summary,
		Pinned:       pinned,
	}
}

func (f *chapterAPIFixture) getChapters(t *testing.T) (int, int, int) {
	t.Helper()
	res, err := http.Get(f.srv.URL + "/api/sessions/chapters?id=" + f.sess.ID)
	if err != nil {
		t.Fatalf("GET chapters: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET chapters status=%d", res.StatusCode)
	}
	var out struct {
		TotalTurns int `json:"totalTurns"`
		ColdCutIdx int `json:"coldCutIdx"`
		HotTurns   int `json:"hotTurns"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode chapters: %v", err)
	}
	return out.TotalTurns, out.ColdCutIdx, out.HotTurns
}

func (f *chapterAPIFixture) flashback(t *testing.T, query string) (int, []store.FlashbackHit) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"sessionId": f.sess.ID, "query": query})
	res, err := http.Post(f.srv.URL+"/api/sessions/chapters/flashback", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST flashback: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST flashback status=%d", res.StatusCode)
	}
	var out struct {
		Hits       []store.FlashbackHit `json:"hits"`
		ColdCutIdx int                  `json:"coldCutIdx"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode flashback: %v", err)
	}
	return out.ColdCutIdx, out.Hits
}

func TestChaptersAPIColdCutMatchesInjectedPrefixCoverage(t *testing.T) {
	t.Run("contiguous prefix positive", func(t *testing.T) {
		f := newChapterAPIFixture(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterAPIMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
				chapterAPIMakeChapter(2, 5, 8, turns, true, "五到八楼摘要"),
			}
		})
		total, cut, hot := f.getChapters(t)
		if total != 12 || cut != 8 || hot != 4 {
			t.Fatalf("GET chapters got total=%d cut=%d hot=%d, want 12/8/4", total, cut, hot)
		}
		cut, hits := f.flashback(t, "alpha")
		if cut != 8 || len(hits) == 0 || hits[0].Floor != 1 {
			t.Fatalf("flashback alpha got cut=%d hits=%+v, want cut 8 first floor 1", cut, hits)
		}
		for _, h := range hits {
			if h.Floor > cut {
				t.Fatalf("flashback returned hot floor %d beyond coldCutIdx %d", h.Floor, cut)
			}
		}
		cut, hits = f.flashback(t, "iota")
		if cut != 8 || len(hits) != 0 {
			t.Fatalf("hot floor 9 must not be recalled as cold, got cut=%d hits=%+v", cut, hits)
		}
	})

	t.Run("disabled middle chapter stops at floor four", func(t *testing.T) {
		f := newChapterAPIFixture(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterAPIMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
				chapterAPIMakeChapter(2, 5, 8, turns, false, "停用中章摘要"),
				chapterAPIMakeChapter(3, 9, 11, turns, true, "后段章节摘要"),
			}
		})
		total, cut, hot := f.getChapters(t)
		if total != 12 || cut != 4 || hot != 8 {
			t.Fatalf("GET chapters got total=%d cut=%d hot=%d, want 12/4/8", total, cut, hot)
		}
		cut, hits := f.flashback(t, "alpha")
		if cut != 4 || len(hits) == 0 || hits[0].Floor != 1 {
			t.Fatalf("flashback alpha got cut=%d hits=%+v, want cut 4 first floor 1", cut, hits)
		}
		for _, h := range hits {
			if h.Floor > cut {
				t.Fatalf("flashback returned hot floor %d beyond coldCutIdx %d", h.Floor, cut)
			}
		}
		for _, query := range []string{"epsilon", "iota", "lambda"} {
			cut, hits = f.flashback(t, query)
			if cut != 4 || len(hits) != 0 {
				t.Fatalf("query %q must not search hot floors after disabled chapter, got cut=%d hits=%+v", query, cut, hits)
			}
		}
	})

	t.Run("out of range chapter rejected", func(t *testing.T) {
		f := newChapterAPIFixture(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterAPIMakeChapter(1, 1, 12, turns, true, "全部十二楼摘要"),
			}
		})
		total, cut, hot := f.getChapters(t)
		if total != 12 || cut != 0 || hot != 12 {
			t.Fatalf("GET chapters got total=%d cut=%d hot=%d, want 12/0/12", total, cut, hot)
		}
		cut, hits := f.flashback(t, "alpha")
		if len(hits) == 0 || hits[0].Floor != 1 {
			t.Fatal("zero cold prefix should still allow manual preview across all floors")
		}
		if cut != 0 {
			t.Fatalf("flashback must report coldCutIdx 0 when no chapter is injected, got %d", cut)
		}
	})

	t.Run("short history keeps two hot floors", func(t *testing.T) {
		f := newChapterAPIFixture(t, 5, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterAPIMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
			}
		})
		total, cut, hot := f.getChapters(t)
		if total != 5 || cut != 0 || hot != 5 {
			t.Fatalf("GET chapters got total=%d cut=%d hot=%d, want 5/0/5", total, cut, hot)
		}
	})

	t.Run("magic context disabled reports zero while chapters exist", func(t *testing.T) {
		f := newChapterAPIFixture(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterAPIMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
			}
		})
		cfg, _ := f.st.GetSettings(context.Background(), true)
		cfg.MagicContextEnabled = false
		if _, err := f.st.SaveSettings(context.Background(), cfg); err != nil {
			t.Fatalf("SaveSettings disable magic context: %v", err)
		}
		total, cut, hot := f.getChapters(t)
		if total != 12 || cut != 0 || hot != 12 {
			t.Fatalf("GET chapters got total=%d cut=%d hot=%d, want 12/0/12", total, cut, hot)
		}
		cut, hits := f.flashback(t, "alpha")
		if len(hits) == 0 || hits[0].Floor != 1 {
			t.Fatal("zero cold prefix should still allow manual preview across all floors")
		}
		if cut != 0 {
			t.Fatalf("flashback must report coldCutIdx 0 when magic context disabled, got %d", cut)
		}
	})
}
