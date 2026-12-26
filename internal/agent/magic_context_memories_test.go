package agent

import (
	"context"
	"encoding/json"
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

func TestChapterRollupPersistsDistilledLongTermMemories(t *testing.T) {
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{
			"content": `<chapter_card><title>钟楼之约</title><summary>两人在钟楼约定归还钥匙。</summary><state>夜色。</state><hooks>归还钥匙。</hooks><memories><item category="promise">艾琳答应在满月前归还钟楼钥匙</item><item category="fact">钟楼地下的暗门需要银色钥匙开启</item></memories></chapter_card>`,
		}}}})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(tmp, "mem_rollup.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	_ = st.UpsertCardSummaries(ctx, summaries)
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL + "/v1"
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_mem_rollup", summaries[0].ID, "归档沉淀", "开始记录。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 3; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "推进钟楼剧情", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "钟楼里传来回声。", "")
	}
	ch, err := newLoopbackTestEngine(st).RollupSessionChapter(ctx, sess.ID, true)
	if err != nil || ch == nil {
		t.Fatalf("RollupSessionChapter: %v", err)
	}
	mems, err := st.SearchMemories(ctx, summaries[0].ID, "", 10)
	if err != nil || len(mems) != 2 {
		t.Fatalf("expected two memories persisted from rollup, got %+v err=%v", mems, err)
	}
	joined := mems[0].Content + " | " + mems[1].Content
	if !strings.Contains(joined, "满月前归还钟楼钥匙") || !strings.Contains(joined, "银色钥匙开启") {
		t.Fatalf("unexpected distilled memories: %s", joined)
	}
	if mems[0].SourceSessionID != sess.ID || mems[0].SourceTurnID == 0 || mems[0].UpdatedAt == 0 {
		t.Fatalf("memory provenance missing: %+v", mems[0])
	}
}
