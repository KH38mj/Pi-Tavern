package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPresetToolBindingCompilesMergesAndRunsAsyncAction(t *testing.T) {
	bindings := []card.PresetToolBinding{{
		UUID: "u1",
		Name: "ping_tool",
		Code: `return {
			name: "ping_tool",
			description: "ping",
			parameters: { type: "object", properties: { x: { type: "string" } } },
			action: async (args) => JSON.stringify({ ok: true, got: args.x }),
		};`,
	}}
	runtimes, warnings := compilePresetToolRuntimes(bindings)
	if len(warnings) != 0 || len(runtimes) != 1 {
		t.Fatalf("compile failed: warnings=%v runtimes=%d", warnings, len(runtimes))
	}
	defs := presetToolDefs(runtimes)
	if len(defs) != 1 || defs[0]["function"].(map[string]any)["name"] != "ping_tool" {
		t.Fatalf("tool definition not generated: %+v", defs)
	}
	out, err := runtimes[0].invoke(`{"x":"yes"}`)
	if err != nil || !strings.Contains(out, `"ok":true`) || !strings.Contains(out, `"got":"yes"`) {
		t.Fatalf("async tool invocation failed: out=%q err=%v", out, err)
	}
}

func TestPresetToolBindingsMergedIntoUpstreamRequestAndExecuted(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "preset-tools.db"))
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
				"ToolBindings": map[string]any{
					"b1": map[string]any{
						"enabled": true, "resolvedName": "ping_tool",
						"code": `return {
							name: "ping_tool",
							description: "ping",
							parameters: { type: "object", properties: { x: { type: "string" } } },
							action: async (args) => JSON.stringify({ ok: true, got: args.x }),
						};`,
					},
				},
			},
		},
	}
	rawBytes, _ := json.Marshal(raw)
	parsed, err := card.ParsePresetBytes(rawBytes, "工具绑定预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if len(parsed.Scripts.ToolBindings) != 1 {
		t.Fatalf("expected extracted binding, got %+v", parsed.Scripts.ToolBindings)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}
	var mu sync.Mutex
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		payloads = append(payloads, body)
		n := len(payloads)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_ping\",\"function\":{\"name\":\"ping_tool\",\"arguments\":\"{\\\"x\\\":\\\"hi\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"完成\"}}]}\n\ndata: [DONE]\n\n"))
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
	sess, _ := st.CreateSession(ctx, "s_preset_tool", store.ScratchCardID, "工具绑定测试", "", `{}`)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "叫我一下", "")
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) < 2 {
		t.Fatalf("expected tool hop followed by final request, got %d payloads", len(payloads))
	}
	tools, _ := payloads[0]["tools"].([]any)
	found := false
	for _, item := range tools {
		if m, ok := item.(map[string]any); ok {
			if fn, ok := m["function"].(map[string]any); ok && fn["name"] == "ping_tool" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("preset tool binding missing from upstream tools: %+v", tools)
	}
	msgs, _ := payloads[1]["messages"].([]any)
	joined, _ := json.Marshal(msgs)
	if !strings.Contains(string(joined), `"got":"hi"`) && !strings.Contains(string(joined), `\"got\":\"hi\"`) {
		t.Fatalf("tool result was not returned to model: %s", joined)
	}
}
