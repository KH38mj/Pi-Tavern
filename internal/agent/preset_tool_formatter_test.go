package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPresetToolCallFormatterConsumesReplyToolIntoText(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "fmt.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	raw := map[string]any{
		"temperature": 1.0,
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "文风"},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"OutputPreprocessing": map[string]any{
					"enabled": true, "consumeToolCalls": true,
					"script": "",
					"toolCallFormatter": map[string]any{
						"enabled": true,
						"script":  `({ calls }) => calls.map(c => { const a = typeof c.arguments === "string" ? JSON.parse(c.arguments || "{}") : (c.arguments || {}); return "<game>\n" + (a.game_content || "") + "\n</game>"; }).join("\n")`,
					},
				},
			},
		},
	}
	rawBytes, _ := json.Marshal(raw)
	parsed, err := card.ParsePresetBytes(rawBytes, "工具格式化预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if parsed.Scripts.ConsumeToolCalls != true || parsed.Scripts.OutputToolCallFormatter == "" {
		t.Fatalf("formatter fields not parsed: %+v", parsed.Scripts)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_reply\",\"function\":{\"name\":\"soliumbra_reply\",\"arguments\":\"{\\\"game_content\\\":\\\"雨夜正文\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.RuntimeMode = "direct"
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.DefaultModel = "mock-model"
	cfg.ActivePresetName = parsed.Name
	cfg.StylePrompt = parsed.StylePrompt
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, _ := st.CreateSession(ctx, "s_fmt", store.ScratchCardID, "格式化测试", "", `{}`)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "继续", "")
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if calls != 1 {
		t.Fatalf("consumed tool call should not trigger another upstream step, calls=%d", calls)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	last := turns[len(turns)-1]
	if last.Role != "assistant" || !strings.Contains(last.Content, "<game>\n雨夜正文\n</game>") {
		t.Fatalf("formatted text not persisted: %+v", last)
	}
}

func TestPresetToolCallFormatterTimeoutCancelAndSizeGuard(t *testing.T) {
	ctx := context.Background()

	// Oversized script rejected
	oversized := "({ defaultText }) => defaultText // " + strings.Repeat("z", presetScriptMaxBytes)
	if _, err := newPresetToolCallFormatter(ctx, oversized); err == nil {
		t.Fatalf("expected oversized formatter script to be rejected")
	}

	// Infinite loop at compile time terminates promptly
	start := time.Now()
	if _, err := newPresetToolCallFormatter(ctx, `(() => { while (true) {} })()`); err == nil {
		t.Fatalf("expected compile-time infinite loop to error")
	} else if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("compile-time infinite loop took too long: %v", elapsed)
	}

	// Infinite loop during Format terminates promptly on timeout and canceled context
	f, err := newPresetToolCallFormatter(ctx, `({ calls }) => { while (true) {} }`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	calls := []toolCall{{ID: "c1", Function: toolFunction{Name: "reply", Arguments: `{}`}}}
	start = time.Now()
	if _, err := f.Format(ctx, calls, "fallback"); err == nil {
		t.Fatalf("expected timeout error from formatter infinite loop")
	} else if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("formatter infinite loop took too long: %v", elapsed)
	}

	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := f.Format(cctx, calls, "fallback"); err == nil {
		t.Fatalf("expected cancellation error from formatter")
	} else if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("canceled formatter took too long: %v", elapsed)
	}
}
