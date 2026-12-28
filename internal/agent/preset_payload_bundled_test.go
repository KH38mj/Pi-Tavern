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
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type fixtureToolCall struct {
	id   string
	name string
	args string
}

type presetPayloadUpstream struct {
	mu     sync.Mutex
	phase  string
	step   int
	bodies []map[string]any
}

func (u *presetPayloadUpstream) start(phase string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.phase = phase
	u.step = 0
	return len(u.bodies)
}

func (u *presetPayloadUpstream) snapshot(from int) []map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]map[string]any, len(u.bodies)-from)
	copy(out, u.bodies[from:])
	return out
}

func writeFixtureSSE(w http.ResponseWriter, calls []fixtureToolCall, finalText string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	if len(calls) > 0 {
		deltaCalls := make([]map[string]any, 0, len(calls))
		for i, c := range calls {
			deltaCalls = append(deltaCalls, map[string]any{
				"index": i, "id": c.id, "type": "function",
				"function": map[string]any{"name": c.name, "arguments": c.args},
			})
		}
		delta := map[string]any{"role": "assistant", "tool_calls": deltaCalls}
		if finalText != "" {
			delta["content"] = finalText
		}
		chunk := map[string]any{
			"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1, "model": "qa-model",
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": nil,
			}},
		}
		raw, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
		done := map[string]any{
			"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1, "model": "qa-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
		}
		raw, _ = json.Marshal(done)
		fmt.Fprintf(w, "data: %s\n\n", raw)
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	chunk := map[string]any{
		"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1, "model": "qa-model",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": finalText},
			"finish_reason": nil,
		}},
	}
	raw, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	flusher.Flush()
	done := map[string]any{
		"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1, "model": "qa-model",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	}
	raw, _ = json.Marshal(done)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func (u *presetPayloadUpstream) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		u.mu.Lock()
		u.bodies = append(u.bodies, body)
		phase, step := u.phase, u.step
		u.step++
		u.mu.Unlock()

		switch phase {
		case "A_direct":
			if step == 0 {
				writeFixtureSSE(w, []fixtureToolCall{
					{id: "call_preset_1", name: "roll_dice_preset", args: `{"sides":6,"bonus":1}`},
					{id: "call_vars_1", name: "update_vars", args: `{"patch":{"counter":11}}`},
					{id: "call_lore_1", name: "card_lore", args: `{"query":"月结"}`},
					{id: "call_mem_1", name: "memory_store", args: `{"action":"save","category":"fact","content":"记忆验收令牌 MEMO_OK","importance":60}`},
				}, "")
				return
			}
			if step == 1 {
				writeFixtureSSE(w, []fixtureToolCall{
					{id: "call_recall_1", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				}, "")
				return
			}
			writeFixtureSSE(w, nil, "结算完成A")
		case "A_pi":
			if step == 0 {
				writeFixtureSSE(w, []fixtureToolCall{
					{id: "call_preset_1", name: "preset_tool", args: `{"name":"roll_dice_preset","arguments":{"sides":6,"bonus":1}}`},
					{id: "call_vars_1", name: "update_vars", args: `{"patch":{"counter":11}}`},
					{id: "call_lore_1", name: "card_lore", args: `{"query":"月结"}`},
					{id: "call_mem_1", name: "memory_store", args: `{"action":"save","category":"fact","content":"记忆验收令牌 MEMO_OK","importance":60}`},
				}, "")
				return
			}
			if step == 1 {
				writeFixtureSSE(w, []fixtureToolCall{
					{id: "call_recall_1", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				}, "")
				return
			}
			writeFixtureSSE(w, nil, "结算完成A")
		default:
			writeFixtureSSE(w, nil, "切换后回复-"+phase)
		}
	}
}

func toolNamesFromBody(body map[string]any) []string {
	tools, _ := body["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		tm, _ := raw.(map[string]any)
		if fn, ok := tm["function"].(map[string]any); ok {
			names = append(names, fmt.Sprint(fn["name"]))
		}
	}
	return names
}

func indexOfString(list []string, want string) int {
	for i, s := range list {
		if s == want {
			return i
		}
	}
	return -1
}

func messageContentString(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		b, _ := json.Marshal(v)
		return string(b)
	default:
		if raw == nil {
			return ""
		}
		return fmt.Sprint(raw)
	}
}

func findToolResult(msgs []any, callID string) (string, bool) {
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] == "tool" && fmt.Sprint(m["tool_call_id"]) == callID {
			return messageContentString(m["content"]), true
		}
	}
	return "", false
}

func findAssistantToolCallOrder(t *testing.T, msgs []any, callIDs ...string) int {
	t.Helper()
	for i, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] != "assistant" {
			continue
		}
		serialized := mustJSON(t, m)
		last := -1
		ok := true
		for _, id := range callIDs {
			pos := strings.Index(serialized, id)
			if pos <= last {
				ok = false
				break
			}
			last = pos
		}
		if ok {
			return i
		}
	}
	return -1
}

func assertSamplingPayload(t *testing.T, label string, body map[string]any, wantMaxField string) {
	t.Helper()
	var forbidMaxField string
	switch wantMaxField {
	case "max_tokens":
		forbidMaxField = "max_completion_tokens"
	case "max_completion_tokens":
		forbidMaxField = "max_tokens"
	default:
		t.Fatalf("%s invalid wantMaxField=%q", label, wantMaxField)
	}
	want := map[string]float64{
		"temperature":       0.35,
		"top_p":             0.82,
		"frequency_penalty": 0.15,
		"presence_penalty":  0.25,
		wantMaxField:        333,
		"seed":              4242,
	}
	for field, wantVal := range want {
		got, ok := body[field].(float64)
		if !ok || got != wantVal {
			t.Fatalf("%s payload %s=%v want %v (body=%v)", label, field, body[field], wantVal, body)
		}
	}
	if got, exists := body[forbidMaxField]; exists {
		t.Fatalf("%s payload must not include %q=%v when expecting %q (body=%v)", label, forbidMaxField, got, wantMaxField, body)
	}
	if got, want := mustJSON(t, body["stop"]), mustJSON(t, []string{"<END_A>", "STOP_A"}); got != want {
		t.Fatalf("%s payload stop=%s want preset stop sequence", label, got)
	}
	for _, forbidden := range []string{"top_k", "min_p", "repetition_penalty", "max_output_tokens"} {
		if _, ok := body[forbidden]; ok {
			t.Fatalf("%s payload leaked unsupported sampling field %q", label, forbidden)
		}
	}
}

func assertNoStaleMaxTokens(t *testing.T, label string, body map[string]any, activeField string, staleVal float64) {
	t.Helper()
	var forbidField string
	switch activeField {
	case "max_tokens":
		forbidField = "max_completion_tokens"
	case "max_completion_tokens":
		forbidField = "max_tokens"
	default:
		t.Fatalf("%s invalid activeField=%q", label, activeField)
	}
	if got, exists := body[forbidField]; exists {
		t.Fatalf("%s leaked alternate max field %q=%v (expected only %q if set by Pi)", label, forbidField, got, activeField)
	}
	if got, exists := body["max_output_tokens"]; exists {
		t.Fatalf("%s leaked max_output_tokens=%v", label, got)
	}
	if got, exists := body[activeField]; exists {
		if num, ok := got.(float64); ok && num == staleVal {
			t.Fatalf("%s leaked stale preset %s=%v", label, activeField, got)
		}
	}
}

func TestBundledPiPresetPayloadSamplingAndToolProxy(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "preset_payload.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name": "月结卡", "description": "稳定角色设定", "first_mes": "你好",
			"character_book": map[string]any{"entries": []any{map[string]any{
				"keys": []string{"月结"}, "comment": "月结规则", "enabled": true,
				"content": "LORE_TOKEN_OK 每月结算按契约执行",
			}}},
		},
	})
	if err := os.WriteFile(filepath.Join(tmp, "preset_payload.json"), cardBytes, 0o644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	presetA := &card.ParsedPreset{
		Name:        "月结预设A",
		Temperature: 0.35,
		Entries: []card.PresetEntry{
			{Identifier: "pre1", Role: "system", Position: "pre", Enabled: true, Content: "PRE_ALPHA 第一条预设"},
			{Identifier: "pre2", Role: "system", Position: "pre", Enabled: true, Content: "PRE_BETA 第二条预设"},
		},
		Sampling: card.PresetSampling{
			TopP: f64(0.82), TopK: iptr(40), MinP: f64(0.05), MaxTokens: iptr(333),
			FrequencyPenalty: f64(0.15), PresencePenalty: f64(0.25), RepetitionPenalty: f64(1.1),
			Stop: []string{"<END_A>", "STOP_A"}, Seed: i64(4242),
		},
		Scripts: card.PresetScripts{
			MessageInjections: []card.PresetMessageInjection{{
				Enabled: true,
				ToolCalls: []card.PresetInjectedToolCall{
					{ID: "call_inj_1", Name: "dice_roll", Arguments: json.RawMessage(`{"sides":6}`)},
					{ID: "call_inj_2", Name: "fmt_shop", Arguments: json.RawMessage(`{"tag":"x"}`)},
				},
				ToolResults: []card.PresetInjectedToolResult{
					{ToolCallID: "call_inj_1", Name: "dice_roll", Content: "INJ_RESULT_1"},
					{ToolCallID: "call_inj_2", Name: "fmt_shop", Content: "INJ_RESULT_2"},
				},
			}},
			ToolBindings: []card.PresetToolBinding{
				{UUID: "01", Name: "roll_dice_preset", Description: "掷骰结算", Code: `return {
					name: "roll_dice_preset",
					description: "掷骰结算",
					parameters: { type: "object", properties: { sides: { type: "number" }, bonus: { type: "number" } } },
					action: async (args) => "PRESET_ROLL_OK:" + String(Number(args.sides) + Number(args.bonus)),
				};`},
				{UUID: "02", Name: "fmt_shop_preset", Description: "商店排版", Code: `return {
					name: "fmt_shop_preset",
					description: "商店排版",
					parameters: { type: "object", properties: { tag: { type: "string" } } },
					action: async (args) => "SHOP_FMT_OK:" + String(args.tag),
				};`},
			},
		},
	}
	if _, err := st.UpsertParsedPreset(ctx, presetA); err != nil {
		t.Fatalf("UpsertParsedPreset A: %v", err)
	}
	presetB := &card.ParsedPreset{
		Name:        "月结预设B",
		Temperature: 0.95,
		Entries: []card.PresetEntry{
			{Identifier: "bpre", Role: "system", Position: "pre", Enabled: true, Content: "PRE_GAMMA 预设B正文"},
		},
		Sampling: card.PresetSampling{TopP: f64(0.6), Stop: []string{"<END_B>"}},
	}
	if _, err := st.UpsertParsedPreset(ctx, presetB); err != nil {
		t.Fatalf("UpsertParsedPreset B: %v", err)
	}

	upstreamState := &presetPayloadUpstream{}
	upstream := httptest.NewServer(upstreamState.handler(t))
	defer upstream.Close()

	settings := store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "qa-model", UserName: "玩家", Temperature: 0.7, ActivePresetName: presetA.Name,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings direct: %v", err)
	}
	eng := newLoopbackTestEngine(st)
	stateJSON := `{"images":[{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC","name":"clue.png"}]}`
	makeSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "预设载荷对照", "你好", `{}`)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", id, err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "请开始月结", stateJSON); err != nil {
			t.Fatalf("AppendTurn %s: %v", id, err)
		}
		return s
	}

	// --- Direct kernel: independent preset tool definitions ---
	directSess := makeSession("s_preset_direct")
	directStart := upstreamState.start("A_direct")
	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}
	directReqs := upstreamState.snapshot(directStart)
	if len(directReqs) != 3 {
		t.Fatalf("direct expected 3 requests, got %d", len(directReqs))
	}

	// --- Bundled Pi kernel: proxy preset_tool, same tavern sampling/context ---
	piClientDir := filepath.Join(tmp, "pirpc-data")
	agentDir := filepath.Join(piClientDir, "pi")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	// Deliberately no samplingParams: all sampling must come from tavern preset/settings.
	// Configure two models under openai-completions to verify both locked Pi
	// capabilities strictly:
	//   1. qa-model: default Pi Chat Completions -> max_completion_tokens
	//   2. qa-model-legacy: explicit compat.maxTokensField="max_tokens" -> max_tokens
	models := map[string]any{
		"providers": map[string]any{
			"qa": map[string]any{
				"baseUrl": upstream.URL + "/v1",
				"api":     "openai-completions",
				"apiKey":  "sk-fixture",
				"models": []map[string]any{
					{"id": "qa-model", "name": "QA Model", "input": []string{"text", "image"}},
					{
						"id":     "qa-model-legacy",
						"name":   "QA Model Legacy",
						"input":  []string{"text", "image"},
						"compat": map[string]any{"maxTokensField": "max_tokens"},
					},
				},
			},
		},
	}
	modelsRaw, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), modelsRaw, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
	settings.RuntimeMode = "pi_rpc"
	settings.DefaultModel = "qa/qa-model"
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings pi: %v", err)
	}
	cli, err := pirpc.NewClient(piClientDir)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cli.Close()
	eng.SetPiClient(cli)
	piCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	piSess := makeSession("s_preset_pi")
	piStart := upstreamState.start("A_pi")
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi preset RunTurn: %v", err)
	}
	piReqs := upstreamState.snapshot(piStart)
	if len(piReqs) != 3 {
		t.Fatalf("pi expected 3 requests, got %d", len(piReqs))
	}

	// Sampling must be present on the initial request AND tool-continuation rounds:
	// Direct HTTP uses max_tokens; locked Pi default Chat Completions uses max_completion_tokens.
	for i, body := range directReqs {
		assertSamplingPayload(t, fmt.Sprintf("direct req#%d", i+1), body, "max_tokens")
	}
	for i, body := range piReqs {
		assertSamplingPayload(t, fmt.Sprintf("pi default req#%d", i+1), body, "max_completion_tokens")
	}

	// Preset messages, ordering, image, tool definitions and proxy semantics.
	for _, tc := range []struct {
		label string
		body  map[string]any
		pi    bool
	}{
		{"direct", directReqs[0], false},
		{"pi", piReqs[0], true},
	} {
		msgs, _ := tc.body["messages"].([]any)
		if len(msgs) < 4 {
			t.Fatalf("%s too few messages: %d", tc.label, len(msgs))
		}
		first, _ := msgs[0].(map[string]any)
		if first["role"] != "system" {
			t.Fatalf("%s first message not system: %+v", tc.label, first)
		}
		sys := messageContentString(first["content"])
		if idxA, idxB := strings.Index(sys, "PRE_ALPHA"), strings.Index(sys, "PRE_BETA"); idxA < 0 || idxB < 0 || idxA > idxB {
			t.Fatalf("%s preset pre entries order broken: A=%d B=%d sys=%s", tc.label, idxA, idxB, sys)
		}
		if tc.pi {
			idxRoll, idxFmt := strings.Index(sys, "roll_dice_preset"), strings.Index(sys, "fmt_shop_preset")
			if idxRoll < 0 || idxFmt < 0 || idxRoll > idxFmt {
				t.Fatalf("%s Pi system missing ordered preset tool list: roll=%d fmt=%d sys=%s", tc.label, idxRoll, idxFmt, sys)
			}
		}
		injIdx := findAssistantToolCallOrder(t, msgs, "call_inj_1", "call_inj_2")
		if injIdx < 0 {
			t.Fatalf("%s preset message injection tool call order missing: %v", tc.label, msgs)
		}
		histIdx := -1
		for i, raw := range msgs {
			m, _ := raw.(map[string]any)
			if m["role"] == "assistant" && strings.Contains(messageContentString(m["content"]), "你好") {
				histIdx = i
				break
			}
		}
		if histIdx < 0 || injIdx >= histIdx {
			t.Fatalf("%s injection pair must precede history: inj=%d hist=%d", tc.label, injIdx, histIdx)
		}
		allMsgs := mustJSON(t, msgs)
		if !strings.Contains(allMsgs, "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC") {
			t.Fatalf("%s payload missing current user image: %s", tc.label, allMsgs)
		}
		if strings.Index(allMsgs, "INJ_RESULT_1") > strings.Index(allMsgs, "INJ_RESULT_2") {
			t.Fatalf("%s preset injection results order broken", tc.label)
		}
		names := toolNamesFromBody(tc.body)
		for _, host := range []string{"card_lore", "update_vars", "memory_store", "recall_history"} {
			if indexOfString(names, host) < 0 {
				t.Fatalf("%s missing host tool %s: %v", tc.label, host, names)
			}
		}
		if tc.pi {
			if indexOfString(names, "preset_tool") < 0 {
				t.Fatalf("pi missing preset_tool proxy: %v", names)
			}
			if indexOfString(names, "roll_dice_preset") >= 0 || indexOfString(names, "fmt_shop_preset") >= 0 {
				t.Fatalf("pi must proxy preset tools, not flatten definitions: %v", names)
			}
		} else {
			if indexOfString(names, "preset_tool") >= 0 {
				t.Fatalf("direct must not expose preset_tool proxy: %v", names)
			}
			idxRoll, idxFmt := indexOfString(names, "roll_dice_preset"), indexOfString(names, "fmt_shop_preset")
			if idxRoll < 0 || idxFmt < 0 || idxRoll > idxFmt {
				t.Fatalf("direct preset tool binding order broken: roll=%d fmt=%d names=%v", idxRoll, idxFmt, names)
			}
		}
	}

	// Both kernels actually execute the preset tool (direct native vs Pi proxy) and
	// the four host tools; the continuation request carries the real tool results.
	for _, tc := range []struct {
		label string
		reqs  []map[string]any
	}{
		{"direct", directReqs},
		{"pi", piReqs},
	} {
		msgs2, _ := tc.reqs[1]["messages"].([]any)
		for callID, wantSubstr := range map[string]string{
			"call_preset_1": "PRESET_ROLL_OK:7",
			"call_lore_1":   "LORE_TOKEN_OK",
		} {
			content, ok := findToolResult(msgs2, callID)
			if !ok || !strings.Contains(content, wantSubstr) {
				t.Fatalf("%s continuation missing tool result %s=%q (ok=%v): %v", tc.label, callID, content, ok, msgs2)
			}
		}
		for _, callID := range []string{"call_vars_1", "call_mem_1"} {
			content, ok := findToolResult(msgs2, callID)
			if !ok || strings.TrimSpace(content) == "" {
				t.Fatalf("%s continuation missing host tool result %s: %v", tc.label, callID, msgs2)
			}
		}
		msgs3, _ := tc.reqs[2]["messages"].([]any)
		if content, ok := findToolResult(msgs3, "call_recall_1"); !ok || strings.TrimSpace(content) == "" {
			t.Fatalf("%s continuation missing recall_history result: %v", tc.label, msgs3)
		}
	}

	for _, sid := range []string{directSess.ID, piSess.ID} {
		sess, _ := st.GetSession(ctx, sid)
		if !strings.Contains(sess.VarsJSON, `"counter":11`) {
			t.Fatalf("%s update_vars not committed: %s", sid, sess.VarsJSON)
		}
	}
	mems, _ := st.SearchMemories(ctx, summaries[0].ID, "MEMO_OK", 10)
	if len(mems) == 0 || !strings.Contains(mems[0].Content, "MEMO_OK") {
		t.Fatalf("memory_store tool did not save memory: %+v", mems)
	}

	// --- Switch to preset B on the same session/process: new params, no old tools/injections ---
	settings.ActivePresetName = presetB.Name
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings preset B: %v", err)
	}
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "换预设继续", "{}"); err != nil {
		t.Fatalf("AppendTurn preset B: %v", err)
	}
	bStart := upstreamState.start("B")
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi preset B RunTurn: %v", err)
	}
	bReqs := upstreamState.snapshot(bStart)
	if len(bReqs) != 1 {
		t.Fatalf("preset B expected 1 request, got %d", len(bReqs))
	}
	bBody := bReqs[0]
	if bBody["temperature"] != 0.95 || bBody["top_p"] != 0.6 || mustJSON(t, bBody["stop"]) != mustJSON(t, []string{"<END_B>"}) {
		t.Fatalf("preset B sampling not applied: temp=%v top_p=%v stop=%v", bBody["temperature"], bBody["top_p"], bBody["stop"])
	}
	for _, field := range []string{"frequency_penalty", "presence_penalty", "seed"} {
		if _, ok := bBody[field]; ok {
			t.Fatalf("preset B leaked stale sampling field %q=%v", field, bBody[field])
		}
	}
	assertNoStaleMaxTokens(t, "pi default preset B", bBody, "max_completion_tokens", 333)
	bMsgs := mustJSON(t, bBody["messages"])
	if strings.Contains(bMsgs, "INJ_RESULT_1") || strings.Contains(bMsgs, "PRE_ALPHA") || strings.Contains(bMsgs, "roll_dice_preset") {
		t.Fatalf("preset A messages/tools leaked into preset B payload: %s", bMsgs)
	}
	bNames := toolNamesFromBody(bBody)
	if indexOfString(bNames, "preset_tool") >= 0 {
		t.Fatalf("preset_tool must disappear when preset B has no bindings: %v", bNames)
	}
	firstB, _ := bodyMessages(bBody)[0].(map[string]any)
	if !strings.Contains(messageContentString(firstB["content"]), "PRE_GAMMA") {
		t.Fatalf("preset B pre entry missing: %s", mustJSON(t, firstB))
	}

	// --- No-preset negative control: only settings temperature, no preset payload fields ---
	settings.ActivePresetName = ""
	settings.Temperature = 0.7
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings no preset: %v", err)
	}
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "无预设继续", "{}"); err != nil {
		t.Fatalf("AppendTurn no preset: %v", err)
	}
	nStart := upstreamState.start("N")
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi no-preset RunTurn: %v", err)
	}
	nReqs := upstreamState.snapshot(nStart)
	if len(nReqs) != 1 {
		t.Fatalf("no-preset expected 1 request, got %d", len(nReqs))
	}
	nBody := nReqs[0]
	if nBody["temperature"] != 0.7 {
		t.Fatalf("no-preset settings temperature not applied: %v", nBody["temperature"])
	}
	for _, field := range []string{"top_p", "frequency_penalty", "presence_penalty", "stop", "seed"} {
		if _, ok := nBody[field]; ok {
			t.Fatalf("no-preset leaked preset field %q=%v", field, nBody[field])
		}
	}
	assertNoStaleMaxTokens(t, "pi default no-preset", nBody, "max_completion_tokens", 333)
	nNames := toolNamesFromBody(nBody)
	if indexOfString(nNames, "preset_tool") >= 0 {
		t.Fatalf("no-preset must not expose preset_tool: %v", nNames)
	}
	nMsgs := mustJSON(t, nBody["messages"])
	if strings.Contains(nMsgs, "INJ_RESULT_1") || strings.Contains(nMsgs, "PRE_GAMMA") {
		t.Fatalf("preset payload leaked into no-preset turn: %s", nMsgs)
	}

	// --- Group 2: Bundled Pi explicit legacy-compat Chat (compat.maxTokensField="max_tokens") ---
	settings.DefaultModel = "qa/qa-model-legacy"
	settings.ActivePresetName = presetA.Name
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings pi legacy: %v", err)
	}
	legacySess := makeSession("s_preset_pi_legacy")
	legacyStart := upstreamState.start("A_pi")
	if err := eng.RunTurn(piCtx, legacySess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi legacy preset A RunTurn: %v", err)
	}
	legacyReqs := upstreamState.snapshot(legacyStart)
	if len(legacyReqs) != 3 {
		t.Fatalf("pi legacy expected 3 requests, got %d", len(legacyReqs))
	}
	for i, body := range legacyReqs {
		assertSamplingPayload(t, fmt.Sprintf("pi legacy req#%d", i+1), body, "max_tokens")
	}

	// Legacy-compat: switch to preset B -> clears max_tokens and all other stale Preset A fields.
	settings.ActivePresetName = presetB.Name
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings pi legacy preset B: %v", err)
	}
	if _, err := st.AppendTurn(ctx, legacySess.ID, "user", "旧兼容换预设继续", "{}"); err != nil {
		t.Fatalf("AppendTurn pi legacy preset B: %v", err)
	}
	lbStart := upstreamState.start("B_legacy")
	if err := eng.RunTurn(piCtx, legacySess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi legacy preset B RunTurn: %v", err)
	}
	lbReqs := upstreamState.snapshot(lbStart)
	if len(lbReqs) != 1 {
		t.Fatalf("pi legacy preset B expected 1 request, got %d", len(lbReqs))
	}
	lbBody := lbReqs[0]
	if lbBody["temperature"] != 0.95 || lbBody["top_p"] != 0.6 || mustJSON(t, lbBody["stop"]) != mustJSON(t, []string{"<END_B>"}) {
		t.Fatalf("pi legacy preset B sampling not applied: temp=%v top_p=%v stop=%v", lbBody["temperature"], lbBody["top_p"], lbBody["stop"])
	}
	for _, field := range []string{"frequency_penalty", "presence_penalty", "seed"} {
		if _, ok := lbBody[field]; ok {
			t.Fatalf("pi legacy preset B leaked stale sampling field %q=%v", field, lbBody[field])
		}
	}
	assertNoStaleMaxTokens(t, "pi legacy preset B", lbBody, "max_tokens", 333)
	if indexOfString(toolNamesFromBody(lbBody), "preset_tool") >= 0 {
		t.Fatalf("pi legacy preset B must not expose preset_tool")
	}

	// Legacy-compat: clear preset -> only settings temperature, no preset fields.
	settings.ActivePresetName = ""
	settings.Temperature = 0.7
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings pi legacy no preset: %v", err)
	}
	if _, err := st.AppendTurn(ctx, legacySess.ID, "user", "旧兼容清空预设继续", "{}"); err != nil {
		t.Fatalf("AppendTurn pi legacy no preset: %v", err)
	}
	lnStart := upstreamState.start("N_legacy")
	if err := eng.RunTurn(piCtx, legacySess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi legacy no-preset RunTurn: %v", err)
	}
	lnReqs := upstreamState.snapshot(lnStart)
	if len(lnReqs) != 1 {
		t.Fatalf("pi legacy no-preset expected 1 request, got %d", len(lnReqs))
	}
	lnBody := lnReqs[0]
	if lnBody["temperature"] != 0.7 {
		t.Fatalf("pi legacy no-preset settings temperature not applied: %v", lnBody["temperature"])
	}
	for _, field := range []string{"top_p", "frequency_penalty", "presence_penalty", "stop", "seed"} {
		if _, ok := lnBody[field]; ok {
			t.Fatalf("pi legacy no-preset leaked preset field %q=%v", field, lnBody[field])
		}
	}
	assertNoStaleMaxTokens(t, "pi legacy no-preset", lnBody, "max_tokens", 333)

	// Switch back from legacy-compat model to default Chat model with Preset A:
	// must cleanly switch back to max_completion_tokens=333 (and no max_tokens).
	settings.DefaultModel = "qa/qa-model"
	settings.ActivePresetName = presetA.Name
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings switch back to default: %v", err)
	}
	if _, err := st.AppendTurn(ctx, legacySess.ID, "user", "切回默认模型继续", "{}"); err != nil {
		t.Fatalf("AppendTurn switch back to default: %v", err)
	}
	swStart := upstreamState.start("S_default")
	if err := eng.RunTurn(piCtx, legacySess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi switch-back RunTurn: %v", err)
	}
	swReqs := upstreamState.snapshot(swStart)
	if len(swReqs) != 1 {
		t.Fatalf("pi switch-back expected 1 request, got %d", len(swReqs))
	}
	assertSamplingPayload(t, "pi switch-back to default", swReqs[0], "max_completion_tokens")
}
