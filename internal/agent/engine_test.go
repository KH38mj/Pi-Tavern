package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestEngineStreamingWithToolLoop(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Create a card + external worldbook in tmp dir
	wbBytes, _ := json.Marshal(map[string]any{
		"entries": map[string]any{
			"0": map[string]any{
				"uid":     1,
				"comment": "黑市行情",
				"keys":    []string{"黑市", "行情"},
				"content": "奥德赛星港黑市今日反物质燃料单价为 320 信用点。",
				"enabled": true,
			},
		},
	})
	_ = os.WriteFile(filepath.Join(tmp, "ext_world.json"), wbBytes, 0644)

	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "老杰克",
			"description": "{{char}}是星港情报贩子，称呼{{user}}为船长。",
			"first_mes":   "欢迎来到星港，船长。",
			"extensions": map[string]any{
				"world": "ext_world",
			},
		},
	})
	cardPath := filepath.Join(tmp, "jack.json")
	_ = os.WriteFile(cardPath, cardBytes, 0644)

	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	_ = st.UpsertCardSummaries(context.Background(), summaries)

	// Mock SSE OpenAI server: Round 1 calls card_lore + update_vars; Round 2 streams final prose + cache usage
	var reqCount atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gemini-4-carbon"},{"id":"gpt-6.2-sol"}]}`))
			return
		}
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			chunks := []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"card_lore","arguments":"{\"query\":\"黑市\"}"}},{"index":1,"id":"c2","function":{"name":"update_vars","arguments":"{\"patch\":{\"credits\":880}}"}}]}}]}`,
				`data: [DONE]`,
			}
			for _, c := range chunks {
				fmt.Fprintln(w, c)
				fmt.Fprintln(w)
				flusher.Flush()
			}
			return
		}
		chunks := []string{
			`data: {"choices":[{"delta":{"content":"船长，今日反物质燃料"}}]}`,
			`data: {"choices":[{"delta":{"content":"单价 320 信用点，已替您记账。"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":10000,"prompt_tokens_details":{"cached_tokens":9800}}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintln(w, c)
			fmt.Fprintln(w)
			flusher.Flush()
		}
	}))
	defer mockUpstream.Close()

	_, _ = st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "gemini-4-carbon",
		UserName:     "艾琳",
		Temperature:  0.7,
	})

	sess, err := st.CreateSession(context.Background(), "s1", summaries[0].ID, "测试分支", "欢迎来到星港。", `{"credits":1200}`)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, _ = st.AppendTurn(context.Background(), sess.ID, "user", "帮我查查黑市燃料价格并扣款", "")

	eng := NewEngine(st)
	models, err := eng.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
	})
	if err != nil || len(models) != 2 {
		t.Fatalf("FetchModels failed: %v %v", err, models)
	}

	var (
		gotText    strings.Builder
		gotTraces  []string
		gotVars    string
		gotCache   float64
	)
	err = eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		switch ev.Type {
		case "delta":
			gotText.WriteString(ev.Delta)
		case "tool_trace":
			gotTraces = append(gotTraces, ev.ToolName)
		case "vars_updated":
			gotVars = ev.VarsJSON
		case "usage":
			gotCache = ev.CacheRatio
		}
	})
	if err != nil {
		t.Fatalf("RunTurn err: %v", err)
	}
	if !strings.Contains(gotText.String(), "320 信用点") {
		t.Fatalf("unexpected streamed text: %q", gotText.String())
	}
	// Expect: worldinfo_auto (keyword "黑市" auto-activated!) + card_lore + update_vars
	if len(gotTraces) != 3 || gotTraces[0] != "worldinfo_auto" || gotTraces[1] != "card_lore" || gotTraces[2] != "update_vars" {
		t.Fatalf("expected [worldinfo_auto card_lore update_vars], got %v", gotTraces)
	}
	if !strings.Contains(gotVars, "880") {
		t.Fatalf("expected updated vars with 880, got %s", gotVars)
	}
	if gotCache < 97.9 {
		t.Fatalf("expected ~98%% cache ratio, got %.2f", gotCache)
	}

	// Verify sidecar GenerateRaw works without mutating session turns
	rawOut, err := eng.GenerateRaw(context.Background(), GenerateRawRequest{
		SystemPrompt: "你是副脑",
		UserInput:    "汇报黑市价格",
	})
	if err != nil {
		t.Fatalf("GenerateRaw err: %v", err)
	}
	if !strings.Contains(rawOut, "320 信用点") {
		t.Fatalf("unexpected GenerateRaw output: %q", rawOut)
	}
}

func TestApplyDepthInjectionsPreservesSlotsAndRoles(t *testing.T) {
	msgs := []chatMsg{
		{Role: "system", Content: "ROOT"},
		{Role: "user", Content: "U1"},
		{Role: "assistant", Content: "A1"},
		{Role: "user", Content: "U2"},
	}
	injects := []depthInjection{
		{Depth: 0, Role: "system", Content: "D0_SYS"},
		{Depth: 2, Role: "assistant", Content: "D2_ASST"},
		{Depth: 99, Role: "user", Content: "CLAMP_AFTER_ROOT"},
	}
	got := applyDepthInjections(msgs, injects, false)
	if got[0].Content != "ROOT" {
		t.Fatalf("root system prompt shifted: %+v", got)
	}
	if got[1].Content != "CLAMP_AFTER_ROOT" || got[1].Role != "user" {
		t.Fatalf("expected depth=99 clamped after root at idx 1, got %+v", got[1])
	}
	if got[len(got)-1].Content != "D0_SYS" || got[len(got)-1].Role != "system" {
		t.Fatalf("expected depth=0 appended at tail, got %+v", got[len(got)-1])
	}
	foundD2 := false
	for _, m := range got {
		if m.Content == "D2_ASST" && m.Role == "assistant" {
			foundD2 = true
		}
	}
	if !foundD2 {
		t.Fatalf("expected D2_ASST preserved with role=assistant, got %+v", got)
	}
}
