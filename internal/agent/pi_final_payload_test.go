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
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestRealPiFinalModelPayloadMatchesFrozenDirectContext(t *testing.T) {
	bundled := strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) != ""
	if !bundled && strings.TrimSpace(os.Getenv(pirpc.EnvPiBin)) == "" {
		t.Skip("neither PI_TAVERN_PI_RUNTIME nor PI_TAVERN_PI_BIN set")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "real_payload.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "真实载荷卡", "description": "稳定角色设定", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "payload.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, summaries[0].ID, "fact", "蓝灯笼的秘密藏在钟楼", "seed_session", 0, 80, 0.9); err != nil {
		t.Fatalf("AddMemoryWithMeta: %v", err)
	}

	var bodies []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["_path"] = r.URL.Path
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		lastRole := ""
		lastText := ""
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m, ok := msgs[len(msgs)-1].(map[string]any); ok {
				lastRole = fmt.Sprint(m["role"])
				lastText = fmt.Sprint(m["content"])
			}
		}
		if lastRole == "user" && strings.Contains(lastText, "请更新好感度") {
			args := "{\"patch\":{\"affinity\":9}}"
			fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_fixture_1\",\"type\":\"function\",\"function\":{\"name\":\"update_vars\",\"arguments\":%q}}]},\"finish_reason\":null}]}\n\n", args)
			flusher.Flush()
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"fixture reply\"},\"finish_reason\":null}]}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	settings := store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "qa-model", UserName: "玩家", Temperature: 0.7,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	stateJSON := `{"images":[{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC","name":"clue.png"}]}`
	makeSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "载荷对照", "你好", `{"affinity":5}`)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", id, err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "蓝灯笼的秘密是什么？", stateJSON); err != nil {
			t.Fatalf("AppendTurn %s: %v", id, err)
		}
		return s
	}
	directSess := makeSession("s_real_direct")
	piSess := makeSession("s_real_pi")
	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected one direct upstream request, got %d", len(bodies))
	}
	directBody := bodies[0]
	bodies = nil
	if _, err := st.AppendTurn(ctx, directSess.ID, "user", "请更新好感度", "{}"); err != nil {
		t.Fatalf("append direct second turn: %v", err)
	}
	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct tool RunTurn: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected tool call and tool result requests for direct, got %d", len(bodies))
	}
	directToolResultBody := bodies[1]
	bodies = nil

	piClientDir := filepath.Join(tmp, "pirpc-data")
	agentDir := filepath.Join(tmp, "pi-agent")
	if bundled {
		agentDir = filepath.Join(piClientDir, "pi")
	} else {
		t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	}
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	// Bundled runtime fixture stays free of samplingParams so the real request
	// sampling must come from tavern settings/preset. The explicit external owner
	// fixture restores its original model sampling setting: external Pi keeps
	// owner sampling and never receives tavern providerParams injection.
	qaModel := map[string]any{"id": "qa-model", "name": "QA Model", "input": []string{"text", "image"}}
	if !bundled {
		qaModel["samplingParams"] = map[string]any{"temperature": 0.7}
	}
	models := map[string]any{
		"providers": map[string]any{
			"qa": map[string]any{
				"baseUrl": upstream.URL + "/v1",
				"api":     "openai-completions",
				"apiKey":  "sk-fixture",
				"models":  []any{qaModel},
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
	piCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi RunTurn: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected one real Pi upstream request, got %d", len(bodies))
	}
	piBody := bodies[0]
	bodies = nil
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "请更新好感度", "{}"); err != nil {
		t.Fatalf("append pi second turn: %v", err)
	}
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi tool RunTurn: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected tool call and tool result requests for pi, got %d", len(bodies))
	}
	piToolResultBody := bodies[1]

	directJSON, _ := json.MarshalIndent(directBody, "", "  ")
	piJSON, _ := json.MarshalIndent(piBody, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "direct.json"), directJSON, 0o644); err != nil {
		t.Fatalf("write direct snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "pi.json"), piJSON, 0o644); err != nil {
		t.Fatalf("write pi snapshot: %v", err)
	}
	_ = directJSON
	_ = piJSON
	t.Logf("DIRECT=%s", summarizePayloadForLog(directBody))
	t.Logf("PI=%s", summarizePayloadForLog(piBody))

	// Core semantic checks on both actual model-facing payloads.
	for name, body := range map[string]map[string]any{"direct": directBody, "pi": piBody} {
		msgs, _ := body["messages"].([]any)
		if len(msgs) < 2 {
			t.Fatalf("%s payload has too few messages: %+v", name, body)
		}
		all, _ := json.Marshal(msgs)
		for _, want := range []string{"稳定角色设定", "蓝灯笼的秘密藏在钟楼", "蓝灯笼的秘密是什么？", "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"} {
			if !strings.Contains(string(all), want) {
				t.Fatalf("%s payload missing %q: %s", name, want, string(all))
			}
		}
		sys, _ := msgs[0].(map[string]any)
		if sys["role"] != "system" {
			t.Fatalf("%s payload first message not system: %+v", name, sys)
		}
		tools, _ := body["tools"].([]any)
		if len(tools) < 4 {
			t.Fatalf("%s payload tool definitions missing: %d", name, len(tools))
		}
	}
	directMsgs, _ := directBody["messages"].([]any)
	piMsgs, _ := piBody["messages"].([]any)
	if mustJSON(t, directMsgs[0]) != mustJSON(t, piMsgs[0]) {
		t.Fatalf("real Pi system prompt differs from direct:\nDIRECT=%v\nPI=%v", directMsgs[0], piMsgs[0])
	}
	// Tools, history and the current user message (text + image) must match exactly;
	// preset_tool is only exposed when preset ToolBindings exist.
	if mustJSON(t, bodyTools(directBody)) != mustJSON(t, bodyTools(piBody)) {
		t.Fatalf("tool contract differs:\nDIRECT=%s\nPI=%s", mustJSON(t, bodyTools(directBody)), mustJSON(t, bodyTools(piBody)))
	}
	if mustJSON(t, directMsgs[1]) != mustJSON(t, piMsgs[1]) {
		t.Fatalf("history message differs:\nDIRECT=%v\nPI=%v", directMsgs[1], piMsgs[1])
	}
	// Documented representation difference: direct injects dynamic recall as a
	// separate system message before the user turn, while Pi appends the same
	// tail to the user message (Pi drops mid-conversation system messages).
	if len(directMsgs) != 4 || len(piMsgs) != 3 {
		t.Fatalf("unexpected message layout direct=%d pi=%d", len(directMsgs), len(piMsgs))
	}
	directTail := directMsgs[2].(map[string]any)
	if directTail["role"] != "system" {
		t.Fatalf("direct dynamic tail is not a system message: %+v", directTail)
	}
	piUser := piMsgs[2].(map[string]any)
	directUser := directMsgs[3].(map[string]any)
	if piUser["role"] != "user" || directUser["role"] != "user" {
		t.Fatalf("current user message role mismatch: direct=%v pi=%v", directUser["role"], piUser["role"])
	}
	piParts, _ := piUser["content"].([]any)
	if len(piParts) != 3 || !strings.HasSuffix(fmt.Sprint(piParts[2].(map[string]any)["text"]), fmt.Sprint(directTail["content"])) {
		t.Fatalf("Pi user tail does not match direct system tail:\nDIRECT=%v\nPI=%v", directTail, piUser)
	}
	piUserBase := map[string]any{"role": "user", "content": piParts[:2]}
	if mustJSON(t, directUser) != mustJSON(t, piUserBase) {
		t.Fatalf("user text/image differing:\nDIRECT=%v\nPI=%v", directUser, piUserBase)
	}
	for _, field := range []string{"model", "stream", "temperature"} {
		if mustJSON(t, directBody[field]) != mustJSON(t, piBody[field]) {
			t.Fatalf("payload field %q differs: direct=%v pi=%v", field, directBody[field], piBody[field])
		}
	}
	if !bundled && piBody["temperature"] != 0.7 {
		t.Fatalf("external Pi must retain owner samplingParams temperature=0.7, got %v", piBody["temperature"])
	}
	// Multi-step tool result payloads: compare the tool use assistant message and
	// the tool result message produced after update_vars executed in each kernel.
	dm := bodyMessages(directToolResultBody)
	pm := bodyMessages(piToolResultBody)
	var dToolUse, dToolResult, pToolUse, pToolResult any
	for _, raw := range dm {
		m, _ := raw.(map[string]any)
		if m["role"] == "assistant" && strings.Contains(mustJSON(t, m), "call_fixture_1") {
			dToolUse = m
		}
		if m["role"] == "tool" {
			dToolResult = m
		}
	}
	for _, raw := range pm {
		m, _ := raw.(map[string]any)
		if m["role"] == "assistant" && strings.Contains(mustJSON(t, m), "call_fixture_1") {
			pToolUse = m
		}
		if m["role"] == "tool" {
			pToolResult = m
		}
	}
	if dToolUse == nil || pToolUse == nil || dToolResult == nil || pToolResult == nil {
		t.Fatalf("missing tool roundtrip messages: direct use=%v result=%v pi use=%v result=%v", dToolUse, dToolResult, pToolUse, pToolResult)
	}
	if normalizeToolUseMessage(t, dToolUse) != normalizeToolUseMessage(t, pToolUse) {
		t.Fatalf("tool call assistant message differs:\nDIRECT=%v\nPI=%v", dToolUse, pToolUse)
	}
	if normalizeToolResultMessage(t, dToolResult) != normalizeToolResultMessage(t, pToolResult) {
		t.Fatalf("tool result message differs:\nDIRECT=%v\nPI=%v", dToolResult, pToolResult)
	}
}

func normalizeToolResultMessage(t *testing.T, raw any) string {
	t.Helper()
	m, _ := raw.(map[string]any)
	// OpenAI-compatible providers may include an optional `name` on tool
	// messages; compare the semantically required role/id/content fields.
	copyMap := map[string]any{"role": m["role"], "tool_call_id": m["tool_call_id"], "content": m["content"]}
	return mustJSON(t, copyMap)
}

func normalizeToolUseMessage(t *testing.T, raw any) string {
	t.Helper()
	m, _ := raw.(map[string]any)
	copyMap := make(map[string]any, len(m))
	for k, v := range m {
		if k == "content" && v == nil {
			continue
		}
		copyMap[k] = v
	}
	return mustJSON(t, copyMap)
}

func bodyMessages(body map[string]any) []any { msgs, _ := body["messages"].([]any); return msgs }
func bodyTools(body map[string]any) []any    { tools, _ := body["tools"].([]any); return tools }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func summarizePayloadForLog(body map[string]any) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "path=%v model=%v stream=%v temp=%v top_p=%v max_tokens=%v stop=%v\n", body["_path"], body["model"], body["stream"], body["temperature"], body["top_p"], body["max_tokens"], body["stop"])
	for i, raw := range bodyMessages(body) {
		m, _ := raw.(map[string]any)
		c, _ := json.Marshal(m["content"])
		cs := string(c)
		if len(cs) > 280 {
			cs = cs[:280] + "…"
		}
		fmt.Fprintf(&sb, "MSG[%d] role=%v content=%s\n", i, m["role"], cs)
	}
	tools := bodyTools(body)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		tm, _ := raw.(map[string]any)
		if fn, ok := tm["function"].(map[string]any); ok {
			names = append(names, fmt.Sprint(fn["name"]))
		}
	}
	fmt.Fprintf(&sb, "TOOLS=%v", names)
	return sb.String()
}
