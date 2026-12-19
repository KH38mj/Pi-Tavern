package agent

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestPresetOutputProcessorStreamingHoldAndConsole(t *testing.T) {
	script := `({ buffer, final, state = {} }) => {
		console.log("debug");
		let text = (state.tail || "") + buffer;
		let out = "";
		if (!state.started) {
			const nl = text.indexOf("\n");
			if (nl < 0 && !final) return { output: "", hold: "", state };
			if (text.startsWith("finishReason:")) text = nl >= 0 ? text.slice(nl + 1) : "";
			state = { ...state, started: true };
		}
		let hold = "";
		if (!final) {
			const idx = text.lastIndexOf("<");
			if (idx !== -1 && text.indexOf(">", idx) === -1) { hold = text.slice(idx); text = text.slice(0, idx); }
		}
		out = text.replace(/<[^>]*>/g, "");
		return { output: out, hold, state };
	}`
	p, err := newPresetOutputProcessor(script)
	if err != nil {
		t.Fatalf("newPresetOutputProcessor: %v", err)
	}
	var got strings.Builder
	chunks := []string{"finishReason: STOP\n你", "好<ga", "me>世界"}
	for _, c := range chunks {
		got.WriteString(p.Feed(c, false))
	}
	got.WriteString(p.Feed("", true))
	if got.String() != "你好世界" {
		t.Fatalf("unexpected processed stream: %q", got.String())
	}
}

func TestOutputPreprocessingExecutesInEngineAndPersistsAcrossStore(t *testing.T) {
	tmp := t.TempDir()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3",
		"data": map[string]any{"name": "回声", "description": "回声测试角色。", "first_mes": "测试开始。"},
	})
	_ = os.WriteFile(filepath.Join(tmp, "echo.json"), cardBytes, 0644)
	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 1)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}

	var gotReq string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotReq = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, txt := range []string{"hello ", "world"} {
			payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": txt}}}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(tmp, "script.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	_ = st.UpsertCardSummaries(ctx, summaries)

	presetRaw, _ := json.Marshal(map[string]any{
		"temperature": 0.8,
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "测试预设"},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"OutputPreprocessing": map[string]any{
					"enabled": true,
					"script":  `({ buffer, final, state = {} }) => ({ output: buffer.toUpperCase(), hold: "", state })`,
				},
			},
		},
	})
	parsed, err := card.ParsePresetBytes(presetRaw, "输出脚本预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if parsed.Scripts.OutputPreprocessing == "" {
		t.Fatalf("output preprocessing script did not survive parsing: %+v", parsed.Scripts)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}
	loaded, err := st.GetPreset(ctx, parsed.Name)
	if err != nil || loaded == nil || loaded.Scripts.OutputPreprocessing == "" {
		t.Fatalf("saved preset lost script body: %+v err=%v", loaded, err)
	}

	cfg, _ := st.GetSettings(ctx, true)
	cfg.RuntimeMode = "direct"
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL + "/v1"
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.ActivePresetName = parsed.Name
	cfg.MagicContextEnabled = false
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_script", summaries[0].ID, "脚本测试", "测试开始。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "测试开始。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "请回应", "")

	var deltaText strings.Builder
	if err := NewEngine(st).RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			deltaText.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if gotReq == "" {
		t.Fatalf("mock upstream never received request")
	}
	if deltaText.String() != "HELLO WORLD" {
		t.Fatalf("expected preset output preprocessing applied to stream, got %q", deltaText.String())
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) == 0 || !strings.Contains(turns[len(turns)-1].Content, "HELLO WORLD") {
		t.Fatalf("persisted turn did not get processed text: %+v", turns)
	}
}
