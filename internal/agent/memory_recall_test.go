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
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestLongTermMemoriesAutoRecalledInDynamicTail(t *testing.T) {
	tmp := t.TempDir()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3",
		"data": map[string]any{"name": "守夜人", "description": "沉默寡言的灯塔守夜人。", "first_mes": "灯塔亮着。"},
	})
	cardPath := filepath.Join(tmp, "keeper.json")
	_ = os.WriteFile(cardPath, cardBytes, 0644)
	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 1)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}

	var mu sync.Mutex
	var captured []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": "我记得那枚怀表。"}}}})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(tmp, "recall.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	_ = st.UpsertCardSummaries(ctx, summaries)
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = upstream.URL + "/v1"
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = false
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_recall", summaries[0].ID, "记忆召回", "灯塔亮着。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "灯塔亮着。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "之前约定的怀表暗号是什么？", "")
	_, _ = st.AddMemoryWithSource(ctx, summaries[0].ID, "promise", "星港怀表的秘密约定只有船长知道", sess.ID, 9)

	var events []StreamEvent
	if err := newLoopbackTestEngine(st).RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	mu.Lock()
	req := captured[len(captured)-1]
	mu.Unlock()
	if !strings.Contains(req, "long_term_memories") || !strings.Contains(req, "星港怀表的秘密约定只有船长知道") {
		t.Fatalf("expected long-term memory auto-recall in request tail, got %s", req)
	}
	// Memory recall must come after the stable character/system prefix, not before it.
	if sysStart, memStart := strings.Index(req, "守夜人"), strings.Index(req, "星港怀表的秘密约定只有船长知道"); sysStart < 0 || memStart < sysStart {
		t.Fatalf("unexpected recall position: system=%d memory=%d", sysStart, memStart)
	}
	foundTrace := false
	for _, ev := range events {
		if ev.Type == "tool_trace" && ev.ToolName == "long_term_recall" {
			foundTrace = true
		}
	}
	if !foundTrace {
		t.Fatalf("expected long_term_recall trace, got %+v", events)
	}
}
