package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPresetChatSquashMergesHistoryAndAppliesPostScript(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "chat-squash.db"))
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
				"ChatSquash": map[string]any{
					"enabled": true, "role": "follow", "separate_chat_history": true,
					"user_prefix": "U:", "user_suffix": "",
					"char_prefix": "C:", "char_suffix": "",
					"enable_squashed_separator":   false,
					"squashed_separator_string":   "",
					"squashed_post_script_enable": true,
					"squashed_post_script":        `content => content + "|POST"`,
					"enable_stop_string":          true, "stop_string": `["<end>", "<stop2>"]`,
				},
			},
		},
	}
	rawBytes, _ := json.Marshal(raw)
	parsed, err := card.ParsePresetBytes(rawBytes, "压缩预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if parsed.Scripts.ChatSquash == nil || !parsed.Scripts.ChatSquash.Enabled {
		t.Fatalf("ChatSquash not parsed: %+v", parsed.Scripts.ChatSquash)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		captured = append(captured, body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"回答\"}}]}\n\ndata: [DONE]\n\n"))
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
	sess, _ := st.CreateSession(ctx, "s_squash", store.ScratchCardID, "压缩测试", "", `{}`)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "甲", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "乙", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "丙", "")
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(captured) == 0 {
		t.Fatalf("upstream never called")
	}
	body := captured[0]
	msgs, _ := body["messages"].([]any)
	squashed := ""
	nonSystem := 0
	for _, item := range msgs {
		m, _ := item.(map[string]any)
		if m["role"] == "system" {
			continue
		}
		nonSystem++
		squashed, _ = m["content"].(string)
		if m["role"] != "user" {
			t.Fatalf("follow role should follow last user history, got %v", m["role"])
		}
	}
	if nonSystem != 1 || squashed != "U:甲C:乙U:丙|POST" {
		t.Fatalf("squashed history wrong: count=%d content=%q", nonSystem, squashed)
	}
	stop, _ := json.Marshal(body["stop"])
	if !strings.Contains(string(stop), "end") || !strings.Contains(string(stop), "stop2") {
		t.Fatalf("stop strings from ChatSquash not applied: %s", stop)
	}
}
