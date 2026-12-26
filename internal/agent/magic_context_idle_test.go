package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestMagicContextRollupDeferredUntilCacheTTLIdle(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>旧梦归档</title><summary>前四楼的约定与出发。</summary><state>清晨，港口。</state><hooks>归还怀表。</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "新一天的回应。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "idle.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_idle", store.ScratchCardID, "空闲归档", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	// Fresh activity must not trigger a rollup during the TTL window.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "刚说完的新问题", "")
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn fresh: %v", err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("rollup must be deferred while cache TTL has not elapsed, got %+v", chapters)
	}

	// Waiting longer than CacheTTLSeconds makes the next turn roll up old floors first.
	time.Sleep(1100 * time.Millisecond)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "很久以后的新问题", "")
	var events []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("RunTurn idle: %v", err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].Title != "旧梦归档" || chapters[0].EndFloor != 4 {
		t.Fatalf("expected deferred rollup of first four floors, got %+v", chapters)
	}
	foundEvent := false
	for _, ev := range events {
		if ev.Type == "chapter_rollup" && ev.Chapter != nil && ev.Chapter.Title == "旧梦归档" {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Fatalf("expected chapter_rollup event on idle sweep, got %+v", events)
	}
	mu.Lock()
	last := requests[len(requests)-1]
	mu.Unlock()
	if !strings.Contains(last, "archived_story_chapters") || !strings.Contains(last, "旧梦归档") {
		t.Fatalf("idle rollup should appear in prefix of subsequent turn, got %s", last)
	}
}
