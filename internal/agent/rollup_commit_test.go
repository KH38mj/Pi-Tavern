package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func setupRollupAgentStore(t *testing.T, srvURL string) (*store.Store, string) {
	t.Helper()
	tmp := t.TempDir()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3",
		"data": map[string]any{"name": "档案员", "description": "负责归档的档案员。", "first_mes": "开始记录。"},
	})
	_ = os.WriteFile(filepath.Join(tmp, "archivist.json"), cardBytes, 0644)
	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 1)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "agent_rollup.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	_ = st.UpsertCardSummaries(ctx, summaries)
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srvURL + "/v1"
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 2
	cfg.RollupChunkTurns = 4
	_, _ = st.SaveSettings(ctx, cfg)
	return st, summaries[0].ID
}

func TestRollupSessionChapterCommitsTailCandidateAndRejectsLateEdit(t *testing.T) {
	ctx := context.Background()

	t.Run("memory provenance uses tail turn active candidate", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{
				"content": `<chapter_card><title>尾楼候选归档</title><summary>前四楼的约定。</summary><state>夜色。</state><hooks>暂无</hooks><memories><item category="promise">尾楼候选约定要保留</item></memories></chapter_card>`,
			}}}})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()
		st, cardID := setupRollupAgentStore(t, srv.URL)
		sess, err := st.CreateSession(ctx, "sess_agent_candidate", cardID, "候选归档", "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		for i := 0; i < 2; i++ {
			_, _ = st.AppendTurn(ctx, sess.ID, "user", "推进", "")
			_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "回应", "")
		}
		if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "尾楼第二候选正文", nil, "", "", "", ""); err != nil {
			t.Fatalf("AppendTurnSwipeWithState: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "后一楼用户", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "后一楼回复", "")
		turns, _ := st.ListTurns(ctx, sess.ID)
		tail := turns[3]
		ch, err := newLoopbackTestEngine(st).RollupSessionChapter(ctx, sess.ID, true)
		if err != nil || ch == nil {
			t.Fatalf("RollupSessionChapter: ch=%+v err=%v", ch, err)
		}
		if ch.EndFloor != 4 || ch.EndTurnID != tail.ID {
			t.Fatalf("unexpected chapter range: %+v", ch)
		}
		mems, err := st.SearchMemories(ctx, cardID, "", 10)
		if err != nil || len(mems) != 1 {
			t.Fatalf("expected one memory, got %+v err=%v", mems, err)
		}
		if mems[0].SourceSessionID != sess.ID || mems[0].SourceTurnID != tail.ID || mems[0].SourceSwipeIdx != 1 {
			t.Fatalf("memory must come from tail turn active candidate (turn=%d swipe=1), got %+v", tail.ID, mems[0])
		}
	})

	t.Run("late edit during model call fails whole chapter", func(t *testing.T) {
		var editStore *store.Store
		var editTurnID int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if editTurnID > 0 {
				if _, err := editStore.UpdateTurnContent(context.Background(), editTurnID, "模型调用期间用户改写了源码楼"); err != nil {
					t.Errorf("late UpdateTurnContent: %v", err)
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{
				"content": `<chapter_card><title>迟到包</title><summary>不应落库。</summary><state>夜色。</state><hooks>暂无</hooks><memories><item category="fact">迟到包不得写正式记忆</item></memories></chapter_card>`,
			}}}})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()
		st, cardID := setupRollupAgentStore(t, srv.URL)
		editStore = st
		sess, err := st.CreateSession(ctx, "sess_agent_late", cardID, "迟到编辑", "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		for i := 0; i < 3; i++ {
			_, _ = st.AppendTurn(ctx, sess.ID, "user", "推进", "")
			_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "回应", "")
		}
		turns, _ := st.ListTurns(ctx, sess.ID)
		editTurnID = turns[1].ID
		ch, err := newLoopbackTestEngine(st).RollupSessionChapter(ctx, sess.ID, true)
		if !errors.Is(err, store.ErrChapterRollupConflict) || ch != nil {
			t.Fatalf("expected ErrChapterRollupConflict and nil chapter, got ch=%+v err=%v", ch, err)
		}
		chapters, _ := st.ListSessionChapters(ctx, sess.ID)
		mems, _ := st.SearchMemories(ctx, cardID, "", 10)
		if len(chapters) != 0 || len(mems) != 0 {
			t.Fatalf("late rollup leaked data: chapters=%+v mems=%+v", chapters, mems)
		}
	})
}

func TestParseChapterMemoriesReturnsCommitItems(t *testing.T) {
	items := parseChapterMemories(`<chapter_card><memories><item category="promise">满月前归还钟楼钥匙</item><item category="fact">银色钥匙开启暗门</item></memories></chapter_card>`)
	if len(items) != 2 || !strings.Contains(items[0].Content, "归还钟楼钥匙") || items[1].Category != "fact" {
		t.Fatalf("unexpected parsed memories: %+v", items)
	}
}
