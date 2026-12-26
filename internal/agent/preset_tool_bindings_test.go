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
	"time"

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
	ctx := context.Background()
	runtimes, warnings := compilePresetToolRuntimes(ctx, bindings)
	if len(warnings) != 0 || len(runtimes) != 1 {
		t.Fatalf("compile failed: warnings=%v runtimes=%d", warnings, len(runtimes))
	}
	defs := presetToolDefs(runtimes)
	if len(defs) != 1 || defs[0]["function"].(map[string]any)["name"] != "ping_tool" {
		t.Fatalf("tool definition not generated: %+v", defs)
	}
	out, err := runtimes[0].invoke(ctx, `{"x":"yes"}`)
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

func TestPresetToolBindingTimeoutCancelSizeAndStrictJSON(t *testing.T) {
	ctx := context.Background()

	// 1. Oversized tool script rejected
	oversizedBindings := []card.PresetToolBinding{{
		UUID: "big",
		Name: "big_tool",
		Code: "return { name: 'big_tool', action: () => 'ok' }; // " + strings.Repeat("x", presetScriptMaxBytes),
	}}
	runtimes, warnings := compilePresetToolRuntimes(ctx, oversizedBindings)
	if len(runtimes) != 0 || len(warnings) == 0 {
		t.Fatalf("expected oversized tool binding to be rejected, runtimes=%d warnings=%v", len(runtimes), warnings)
	}

	// 2. Infinite loop during compile terminates promptly
	start := time.Now()
	loopCompile := []card.PresetToolBinding{{
		UUID: "loop_compile",
		Name: "loop_compile",
		Code: `while (true) {}`,
	}}
	runtimes, warnings = compilePresetToolRuntimes(ctx, loopCompile)
	if len(runtimes) != 0 || len(warnings) == 0 {
		t.Fatalf("expected compile-time infinite loop to fail, runtimes=%d warnings=%v", len(runtimes), warnings)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("compile-time infinite loop took too long: %v", elapsed)
	}

	// 3. Strict JSON parsing rejects non-JSON JS expression in invoke
	echoBindings := []card.PresetToolBinding{{
		UUID: "echo",
		Name: "echo_tool",
		Code: `return {
			name: "echo_tool",
			description: "echo",
			action: (args) => JSON.stringify(args),
		};`,
	}}
	runtimes, warnings = compilePresetToolRuntimes(ctx, echoBindings)
	if len(warnings) != 0 || len(runtimes) != 1 {
		t.Fatalf("compile echo_tool failed: warnings=%v", warnings)
	}
	out, err := runtimes[0].invoke(ctx, `(function(){return {x:'JS_EVAL_'+(1+1)};})()`)
	if err == nil {
		t.Fatalf("expected non-JSON JS expression to be rejected, got out=%q", out)
	}
	if strings.Contains(out, "JS_EVAL_2") {
		t.Fatalf("non-JSON JS expression was evaluated: %q", out)
	}

	// 4. Infinite loop in action terminates promptly on timeout and on canceled context
	loopAction := []card.PresetToolBinding{{
		UUID: "loop_action",
		Name: "loop_action",
		Code: `return {
			name: "loop_action",
			description: "loop",
			action: () => { while (true) {} },
		};`,
	}}
	runtimes, warnings = compilePresetToolRuntimes(ctx, loopAction)
	if len(warnings) != 0 || len(runtimes) != 1 {
		t.Fatalf("compile loop_action failed: warnings=%v", warnings)
	}
	start = time.Now()
	if _, err := runtimes[0].invoke(ctx, `{}`); err == nil {
		t.Fatalf("expected timeout error from infinite loop action")
	} else if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("action infinite loop took too long: %v", elapsed)
	}

	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := runtimes[0].invoke(cctx, `{}`); err == nil {
		t.Fatalf("expected cancellation error from canceled context")
	} else if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("canceled action took too long: %v", elapsed)
	}
}
