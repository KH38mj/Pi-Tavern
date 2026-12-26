package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func chapterEngineFloorText(i int) string {
	return fmt.Sprintf("楼层%d原文内容", i)
}

func chapterEngineHasRawTurn(body string, floor int) bool {
	return strings.Contains(body, fmt.Sprintf(`"content":"%s","role":`, chapterEngineFloorText(floor)))
}

func chapterEngineMakeChapter(idx, startFloor, endFloor int, turns []store.Turn, pinned bool, summary string) store.SessionChapter {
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

func runChapterCoverageEngineTurn(t *testing.T, turnCount int, buildChapters func(turns []store.Turn) []store.SessionChapter, regenerate bool) string {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "新的回应内容。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "chapters_engine_cov.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "sess_chapters_engine_cov", store.ScratchCardID, "章节引擎覆盖", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 1; i <= turnCount; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, sess.ID, role, chapterEngineFloorText(i), ""); err != nil {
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
	if !regenerate {
		if _, err := st.AppendTurn(ctx, sess.ID, "user", "现在的新问题内容", ""); err != nil {
			t.Fatalf("AppendTurn pending user: %v", err)
		}
	}
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", regenerate, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) == 0 {
		t.Fatal("expected at least one upstream request")
	}
	return requests[len(requests)-1]
}

func TestEngineInjectsOnlyReplacingContiguousChapterPrefix(t *testing.T) {
	t.Run("contiguous prefix injects chapters and omits raw floors", func(t *testing.T) {
		req := runChapterCoverageEngineTurn(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterEngineMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
				chapterEngineMakeChapter(2, 5, 8, turns, true, "五到八楼摘要"),
			}
		}, false)
		for _, want := range []string{"archived_story_chapters", "前四楼摘要", "五到八楼摘要", "现在的新问题内容"} {
			if !strings.Contains(req, want) {
				t.Fatalf("expected request to contain %q, got: %s", want, req)
			}
		}
		for _, wantFloor := range []int{9, 12} {
			if !chapterEngineHasRawTurn(req, wantFloor) {
				t.Fatalf("expected raw hot floor %d as a role message, got: %s", wantFloor, req)
			}
		}
		for _, omitFloor := range []int{1, 4, 5, 8} {
			if chapterEngineHasRawTurn(req, omitFloor) {
				t.Fatalf("archived raw floor %d must not be sent as a hot message alongside its summary, got: %s", omitFloor, req)
			}
		}
	})

	t.Run("disabled middle chapter stops later pinned chapter", func(t *testing.T) {
		req := runChapterCoverageEngineTurn(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterEngineMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
				chapterEngineMakeChapter(2, 5, 8, turns, false, "停用中章摘要"),
				chapterEngineMakeChapter(3, 9, 11, turns, true, "后段章节摘要"),
			}
		}, false)
		if !strings.Contains(req, "前四楼摘要") {
			t.Fatalf("expected first chapter injected, got: %s", req)
		}
		for _, omit := range []string{"停用中章摘要", "后段章节摘要"} {
			if strings.Contains(req, omit) {
				t.Fatalf("request must omit %q after disabled middle chapter, got: %s", omit, req)
			}
		}
		for _, omitFloor := range []int{1, 4} {
			if chapterEngineHasRawTurn(req, omitFloor) {
				t.Fatalf("archived raw floor %d must not be hot after disabled middle chapter, got: %s", omitFloor, req)
			}
		}
		for _, wantFloor := range []int{5, 9, 12} {
			if !chapterEngineHasRawTurn(req, wantFloor) {
				t.Fatalf("expected raw hot floor %d, got: %s", wantFloor, req)
			}
		}
	})

	t.Run("gap between chapters is not crossed", func(t *testing.T) {
		req := runChapterCoverageEngineTurn(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterEngineMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
				chapterEngineMakeChapter(2, 9, 11, turns, true, "后段章节摘要"),
			}
		}, false)
		if !strings.Contains(req, "前四楼摘要") {
			t.Fatalf("expected first chapter injected, got: %s", req)
		}
		if strings.Contains(req, "后段章节摘要") || chapterEngineHasRawTurn(req, 1) {
			t.Fatalf("gap chapter must not be injected and archived floor 1 must stay out of hot turns, got: %s", req)
		}
		for _, wantFloor := range []int{5, 9} {
			if !chapterEngineHasRawTurn(req, wantFloor) {
				t.Fatalf("expected raw floor %d across the gap, got: %s", wantFloor, req)
			}
		}
	})

	t.Run("regenerate with short history falls back to raw history", func(t *testing.T) {
		req := runChapterCoverageEngineTurn(t, 6, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterEngineMakeChapter(1, 1, 4, turns, true, "前四楼摘要"),
			}
		}, true)
		if strings.Contains(req, "archived_story_chapters") || strings.Contains(req, "前四楼摘要") {
			t.Fatalf("short regenerate history must fall back to raw history without chapter prefix, got: %s", req)
		}
		for _, wantFloor := range []int{1, 4, 5} {
			if !chapterEngineHasRawTurn(req, wantFloor) {
				t.Fatalf("expected raw floor %d in fallback, got: %s", wantFloor, req)
			}
		}
	})

	t.Run("chapter covering all original floors is not partially injected", func(t *testing.T) {
		req := runChapterCoverageEngineTurn(t, 12, func(turns []store.Turn) []store.SessionChapter {
			return []store.SessionChapter{
				chapterEngineMakeChapter(1, 1, 12, turns, true, "全部十二楼摘要"),
			}
		}, false)
		if strings.Contains(req, "archived_story_chapters") || strings.Contains(req, "全部十二楼摘要") {
			t.Fatalf("out-of-range chapter must not be injected, got: %s", req)
		}
		for _, wantFloor := range []int{1, 12} {
			if !chapterEngineHasRawTurn(req, wantFloor) {
				t.Fatalf("expected raw floor %d when chapter rejected, got: %s", wantFloor, req)
			}
		}
		if !strings.Contains(req, "现在的新问题内容") {
			t.Fatalf("expected pending user message, got: %s", req)
		}
	})
}
