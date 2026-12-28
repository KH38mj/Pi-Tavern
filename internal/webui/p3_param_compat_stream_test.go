package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// TestP3OfficialChatEntryCompatNotesEndToEnd verifies through the official HTTP
// entry points (POST /api/presets/upload -> POST /api/chat/stream -> GET /api/sessions/detail):
//  1. Importing a synthetic preset with frequency_penalty, presence_penalty, seed,
//     stop=["DONE_NOW"], and oversized max_tokens=99999 and running a turn against
//     Anthropic Messages (initial + tool-continuation requests via real BridgeExtensionTS
//     in Node + strict loopback Anthropic mock upstream) sends stop_sequences=["DONE_NOW"],
//     clamps max_tokens to model cap 4096, and leaks 0 of the 4 raw OpenAI Chat fields.
//  2. The official chat SSE stream receives a sanitized non-prose tool_trace
//     (toolName="protocol_param_compat") describing the mapped, omitted, and clamped
//     parameters, with 0 raw stop values/secrets and 0 compat text mixed into story prose.
//  3. Turn 1 persists the sanitized protocol_param_compat trace in stateJson (non-prose),
//     and Turn 2 (after clearing the preset / switching to Chat without unsupported params)
//     emits 0 protocol_param_compat SSE events and has 0 cross-turn residue in stateJson.
func TestP3OfficialChatEntryCompatNotesEndToEnd(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p3_webui_compat.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Strict loopback Anthropic Messages mock upstream: rejects any raw OpenAI Chat
	// fields with HTTP 400 and records initial + tool-continuation payloads.
	var (
		upstreamMu      sync.Mutex
		anthropicBodies []map[string]any
		chatBodies      []map[string]any
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/v1/messages" {
			var forbidden []string
			for _, k := range []string{"frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort"} {
				if _, ok := body[k]; ok {
					forbidden = append(forbidden, k)
				}
			}
			upstreamMu.Lock()
			anthropicBodies = append(anthropicBodies, body)
			upstreamMu.Unlock()
			if len(forbidden) > 0 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":  "error",
					"error": map[string]any{"type": "invalid_request_error", "message": fmt.Sprintf("Extra inputs are not permitted: %v", forbidden)},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "msg_p3_ok",
				"type":    "message",
				"role":    "assistant",
				"content": []any{map[string]any{"type": "text", "text": "月光洒在酒馆木桌上。"}},
			})
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			upstreamMu.Lock()
			chatBodies = append(chatBodies, body)
			upstreamMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl_p3_ok",
				"choices": []any{map[string]any{
					"index":   0,
					"message": map[string]any{"role": "assistant", "content": "第二轮酒馆风声渐歇。"},
				}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	// Real BridgeExtensionTS runner (Node) executing before_provider_request and
	// forwarding outbound packets to the strict loopback upstream.
	runBridgeInNode := func(t *testing.T, turnCtx pirpc.TurnContext, basePayload map[string]any, targetURL string) (map[string]any, int, []pirpc.ParamCompatNote) {
		t.Helper()
		var (
			notesMu   sync.Mutex
			bridgeOut []pirpc.ParamCompatNote
		)
		bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/turn-context":
				_ = json.NewEncoder(w).Encode(turnCtx)
			case "/compat-notes":
				var body struct {
					Notes []pirpc.ParamCompatNote `json:"notes"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
					notesMu.Lock()
					bridgeOut = append(bridgeOut, body.Notes...)
					notesMu.Unlock()
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case "/budget":
				_ = json.NewEncoder(w).Encode(map[string]any{"allow": true, "reply": 0})
			default:
				http.NotFound(w, r)
			}
		}))
		defer bridgeSrv.Close()

		workDir := t.TempDir()
		extPath := filepath.Join(workDir, "bridge_ext.ts")
		if err := os.WriteFile(extPath, []byte(pirpc.BridgeExtensionTS), 0o644); err != nil {
			t.Fatalf("write bridge_ext.ts: %v", err)
		}
		payloadJSON, _ := json.Marshal(basePayload)
		runnerJS := fmt.Sprintf(`
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(%q).href);
const handlers = new Map();
const pi = {
  registerTool() {},
  on(ev, fn) { handlers.set(ev, fn); },
  getActiveTools() { return []; },
  setActiveTools() {},
};
mod.default(pi);
const payload = %s;
let aborted = false;
const extCtx = { model: { api: %q }, abort() { aborted = true; } };
await handlers.get("before_agent_start")({ systemPromptOptions: { skills: [] } }, extCtx);
const out = await handlers.get("before_provider_request")({ payload }, extCtx);
if (aborted) {
  console.log(JSON.stringify({ aborted: true }));
  process.exit(0);
}
const resp = await fetch(%q, {
  method: "POST",
  headers: { "Content-Type": "application/json", "x-api-key": "sk-synthetic-p3" },
  body: JSON.stringify(out),
});
console.log(JSON.stringify({ aborted: false, status: resp.status, payload: out }));
`, extPath, string(payloadJSON), turnCtx.TurnAPI, targetURL)
		runnerPath := filepath.Join(workDir, "runner.mjs")
		if err := os.WriteFile(runnerPath, []byte(runnerJS), 0o644); err != nil {
			t.Fatalf("write runner.mjs: %v", err)
		}
		cmd := exec.Command(nodePath, "--experimental-strip-types", runnerPath)
		cmd.Env = append(os.Environ(),
			"PI_TAVERN_BRIDGE_URL="+bridgeSrv.URL,
			"PI_TAVERN_BRIDGE_TOKEN=test-token",
		)
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node runner failed: %v\noutput:\n%s", err, string(outBytes))
		}
		var result struct {
			Aborted bool           `json:"aborted"`
			Status  int            `json:"status"`
			Payload map[string]any `json:"payload"`
		}
		lines := strings.Split(strings.TrimSpace(string(outBytes)), "\n")
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &result); err != nil {
			t.Fatalf("parse runner output: %v\nraw:\n%s", err, string(outBytes))
		}
		if result.Aborted {
			t.Fatalf("bridge unexpectedly aborted")
		}
		notesMu.Lock()
		defer notesMu.Unlock()
		return result.Payload, result.Status, append([]pirpc.ParamCompatNote(nil), bridgeOut...)
	}

	// Synthetic Pi runtime backed by real ResolveProviderParamsForAPI + real BridgeExtensionTS
	// (Node) + strict loopback upstream (simulating initial + continuation packets on Messages).
	var (
		turnMetaMu sync.Mutex
		activeMeta = pirpc.TurnModelMeta{
			Provider:  "anthropic",
			ModelID:   "claude-sonnet-4-20250514",
			API:       pirpc.APIAnthropicMessages,
			MaxTokens: 4096,
		}
	)
	fakePi := &pirpc.FakeRuntime{
		Status: pirpc.Status{Available: true},
		RunTurnFn: func(_ context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			turnMetaMu.Lock()
			meta := activeMeta
			turnMetaMu.Unlock()

			resolvedParams, notes := pirpc.ResolveProviderParamsForAPI(meta.API, meta, req.ProviderParams)
			turnCtx := pirpc.TurnContext{
				Active:         true,
				TurnAPI:        meta.API,
				ModelMaxTokens: meta.MaxTokens,
				ModelCompat:    meta.Compat,
				ProviderParams: resolvedParams,
			}

			var prose string
			if meta.API == pirpc.APIAnthropicMessages {
				// Round 1 (initial) + Round 2 (tool continuation) against strict Anthropic upstream.
				for step := 1; step <= 2; step++ {
					basePayload := map[string]any{
						"model":      meta.ModelID,
						"max_tokens": 1024,
						"messages":   []any{map[string]any{"role": "user", "content": fmt.Sprintf("step %d", step)}},
					}
					_, status, runtimeNotes := runBridgeInNode(t, turnCtx, basePayload, upstream.URL+"/v1/messages")
					if status != http.StatusOK {
						return pirpc.TurnResult{}, fmt.Errorf("anthropic upstream step %d returned HTTP %d", step, status)
					}
					notes = append(notes, runtimeNotes...)
				}
				prose = "月光洒在酒馆木桌上。"
			} else {
				basePayload := map[string]any{
					"model":                 meta.ModelID,
					"max_completion_tokens": 2048,
					"messages":              []any{map[string]any{"role": "user", "content": "turn 2"}},
				}
				_, status, runtimeNotes := runBridgeInNode(t, turnCtx, basePayload, upstream.URL+"/v1/chat/completions")
				if status != http.StatusOK {
					return pirpc.TurnResult{}, fmt.Errorf("chat upstream returned HTTP %d", status)
				}
				notes = append(notes, runtimeNotes...)
				prose = "第二轮酒馆风声渐歇。"
			}

			if req.Callbacks.OnTextDelta != nil {
				req.Callbacks.OnTextDelta(prose)
			}
			if len(notes) > 0 && req.Callbacks.OnCompatNotes != nil {
				req.Callbacks.OnCompatNotes(notes)
			}
			return pirpc.TurnResult{
				FinalText:   prose,
				ActiveModel: req.Model,
				TurnAPI:     meta.API,
				CompatNotes: notes,
			}, nil
		},
	}

	h := NewHandlerWithOptions(st, Options{
		PiRuntime:             fakePi,
		AllowLoopbackUpstream: true,
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. Configure Pi RPC settings (synthetic loopback credentials, 0 real requests).
	settings := store.AppSettings{
		RuntimeMode:  "pi_rpc",
		ProviderType: "anthropic",
		BaseURL:      upstream.URL + "/v1",
		APIKey:       "sk-synthetic-p3",
		DefaultModel: "anthropic/claude-sonnet-4-20250514",
		UserName:     "旅人",
		Temperature:  0.7,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// 2. Import synthetic preset via official HTTP endpoint POST /api/presets/upload.
	presetJSON, _ := json.Marshal(map[string]any{
		"temperature":       0.75,
		"frequency_penalty": 0.2,
		"presence_penalty":  0.3,
		"seed":              123,
		"stop":              []string{"DONE_NOW"},
		"max_tokens":        99999,
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "保持简洁叙事。"},
		},
	})
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("files", "p3-anthropic-compat.json")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(presetJSON); err != nil {
		t.Fatalf("write preset multipart: %v", err)
	}
	_ = mw.Close()

	upResp, err := http.Post(srv.URL+"/api/presets/upload", mw.FormDataContentType(), &mpBuf)
	if err != nil {
		t.Fatalf("POST /api/presets/upload: %v", err)
	}
	upBody, _ := io.ReadAll(upResp.Body)
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/presets/upload status=%d body=%s", upResp.StatusCode, string(upBody))
	}

	// Create session via official HTTP endpoint POST /api/sessions.
	sessResp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(`{"cardId":"__scratch__","title":"P3 Compat Stream","ephemeral":false}`))
	if err != nil {
		t.Fatalf("POST /api/sessions: %v", err)
	}
	var sessOut struct {
		Session store.Session `json:"session"`
	}
	if err := json.NewDecoder(sessResp.Body).Decode(&sessOut); err != nil {
		sessResp.Body.Close()
		t.Fatalf("decode /api/sessions: %v", err)
	}
	sessResp.Body.Close()
	if sessOut.Session.ID == "" {
		t.Fatalf("empty session id")
	}

	streamChat := func(content string) []agent.StreamEvent {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"sessionId": sessOut.Session.ID,
			"content":   content,
		})
		resp, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatalf("POST /api/chat/stream: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST /api/chat/stream status=%d body=%s", resp.StatusCode, string(raw))
		}
		var events []agent.StreamEvent
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				break
			}
			var ev agent.StreamEvent
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				t.Fatalf("unmarshal SSE frame %q: %v", payload, err)
			}
			events = append(events, ev)
		}
		return events
	}

	// 3. Turn 1: Anthropic Messages with imported preset via POST /api/chat/stream.
	events1 := streamChat("第一轮：请描述酒馆夜色。")
	for _, ev := range events1 {
		if ev.Type == "error" {
			t.Fatalf("turn 1 unexpected SSE error: %+v", ev)
		}
	}

	// Verify outbound initial + continuation Anthropic Messages requests.
	upstreamMu.Lock()
	gotAnthropic := append([]map[string]any(nil), anthropicBodies...)
	upstreamMu.Unlock()
	if len(gotAnthropic) != 2 {
		t.Fatalf("expected 2 Anthropic requests (initial+continuation), got %d (events1=%+v)", len(gotAnthropic), events1)
	}
	for i, body := range gotAnthropic {
		for _, bad := range []string{"frequency_penalty", "presence_penalty", "seed", "stop"} {
			if _, exists := body[bad]; exists {
				t.Fatalf("Anthropic req#%d leaked raw Chat field %q: %v", i+1, bad, body)
			}
		}
		if stops, _ := json.Marshal(body["stop_sequences"]); string(stops) != `["DONE_NOW"]` {
			t.Fatalf("Anthropic req#%d stop_sequences=%s want [\"DONE_NOW\"]", i+1, string(stops))
		}
		if body["max_tokens"] != float64(4096) {
			t.Fatalf("Anthropic req#%d max_tokens=%v want clamped 4096", i+1, body["max_tokens"])
		}
	}

	// Verify official SSE stream received sanitized protocol_param_compat tool_trace (not in prose).
	var (
		compatEvents1 []agent.StreamEvent
		prose1        strings.Builder
		doneTurn1     *store.Turn
	)
	for _, ev := range events1 {
		if ev.Type == "error" {
			t.Fatalf("turn 1 unexpected SSE error: %+v", ev)
		}
		if ev.Type == "delta" {
			prose1.WriteString(ev.Delta)
		}
		if ev.Type == "tool_trace" && ev.ToolName == "protocol_param_compat" {
			compatEvents1 = append(compatEvents1, ev)
		}
		if ev.Type == "done" && ev.Turn != nil {
			doneTurn1 = ev.Turn
		}
	}
	if len(compatEvents1) != 1 {
		t.Fatalf("turn 1 expected exactly 1 protocol_param_compat SSE tool_trace, got %d (%+v)", len(compatEvents1), events1)
	}
	ce := compatEvents1[0]
	for _, want := range []string{"映射 1 项", "忽略 3 项", "截断 1 项"} {
		if !strings.Contains(ce.ToolTitle, want) {
			t.Fatalf("turn 1 compat title missing %q: %q", want, ce.ToolTitle)
		}
	}
	for _, want := range []string{
		"anthropic-messages：",
		"frequency_penalty（已忽略：协议不支持）",
		"presence_penalty（已忽略：协议不支持）",
		"seed（已忽略：协议不支持）",
		"stop -> stop_sequences（已映射）",
		"max_tokens -> max_tokens（已截断：超过模型上限）",
	} {
		if !strings.Contains(ce.ToolDetail, want) {
			t.Fatalf("turn 1 compat detail missing %q: %q", want, ce.ToolDetail)
		}
	}
	// Sanitization: raw stop string or synthetic API key must never appear in compat trace.
	for _, secret := range []string{"DONE_NOW", "sk-synthetic-p3", "99999"} {
		if strings.Contains(ce.ToolTitle+ce.ToolDetail, secret) {
			t.Fatalf("compat trace leaked raw value %q: title=%q detail=%q", secret, ce.ToolTitle, ce.ToolDetail)
		}
	}
	// Non-prose: story text must contain only prose, zero compat notes.
	if prose1.String() != "月光洒在酒馆木桌上。" {
		t.Fatalf("turn 1 prose contaminated: %q", prose1.String())
	}
	if doneTurn1 == nil || doneTurn1.Content != "月光洒在酒馆木桌上。" {
		t.Fatalf("turn 1 persisted content contaminated: %+v", doneTurn1)
	}
	if !strings.Contains(doneTurn1.StateJSON, `"toolName":"protocol_param_compat"`) {
		t.Fatalf("turn 1 done.turn.stateJson missing protocol_param_compat trace: %s", doneTurn1.StateJSON)
	}

	// 4. Turn 2: Clear preset and switch to openai-completions -> verify ZERO cross-turn residue.
	cfg2, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg2.ActivePresetName = ""
	cfg2.DefaultModel = "openai/qa-model"
	if _, err := st.SaveSettings(ctx, cfg2); err != nil {
		t.Fatalf("SaveSettings turn 2: %v", err)
	}
	turnMetaMu.Lock()
	activeMeta = pirpc.TurnModelMeta{
		Provider:  "openai",
		ModelID:   "qa-model",
		API:       pirpc.APIOpenAICompletions,
		MaxTokens: 4096,
	}
	turnMetaMu.Unlock()

	events2 := streamChat("第二轮：清空预设切回 Chat。")
	var doneTurn2 *store.Turn
	for _, ev := range events2 {
		if ev.Type == "error" {
			t.Fatalf("turn 2 unexpected SSE error: %+v", ev)
		}
		if ev.Type == "tool_trace" && ev.ToolName == "protocol_param_compat" {
			t.Fatalf("turn 2 leaked stale protocol_param_compat SSE event: %+v", ev)
		}
		if ev.Type == "done" && ev.Turn != nil {
			doneTurn2 = ev.Turn
		}
	}
	if doneTurn2 == nil || doneTurn2.Content != "第二轮酒馆风声渐歇。" {
		t.Fatalf("turn 2 persisted content mismatch: %+v", doneTurn2)
	}
	if strings.Contains(doneTurn2.StateJSON, "protocol_param_compat") {
		t.Fatalf("turn 2 stateJson leaked stale protocol_param_compat trace: %s", doneTurn2.StateJSON)
	}

	// 5. Verify via GET /api/sessions/detail that turn 1 keeps its compat trace and turn 2 has none.
	detResp, err := http.Get(srv.URL + "/api/sessions/detail?id=" + sessOut.Session.ID)
	if err != nil {
		t.Fatalf("GET /api/sessions/detail: %v", err)
	}
	defer detResp.Body.Close()
	var detail struct {
		Turns []store.Turn `json:"turns"`
	}
	if err := json.NewDecoder(detResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode /api/sessions/detail: %v", err)
	}
	var assistantTurns []store.Turn
	for _, tr := range detail.Turns {
		if tr.Role == "assistant" {
			assistantTurns = append(assistantTurns, tr)
		}
	}
	if len(assistantTurns) < 2 {
		t.Fatalf("expected at least 2 assistant turns, got %d", len(assistantTurns))
	}
	t1 := assistantTurns[len(assistantTurns)-2]
	t2 := assistantTurns[len(assistantTurns)-1]
	if !strings.Contains(t1.StateJSON, `"toolName":"protocol_param_compat"`) || strings.Contains(t1.Content, "protocol_param_compat") {
		t.Fatalf("persisted turn 1 mismatch: content=%q state=%s", t1.Content, t1.StateJSON)
	}
	if strings.Contains(t2.StateJSON, "protocol_param_compat") {
		t.Fatalf("persisted turn 2 leaked stale compat trace: %s", t2.StateJSON)
	}
}

// TestP3OfficialEntryAnthropicThinkingWindowBudgetMatrix verifies through official
// HTTP entry points (POST/GET /api/settings, POST /api/presets/upload,
// POST /api/sessions, POST /api/chat/stream, GET /api/sessions/detail) with a
// strict loopback Anthropic Messages receiver (rejecting max_tokens <= budget_tokens
// with HTTP 400 "fixture max_tokens must exceed thinking.budget_tokens") and real
// Node BridgeExtensionTS (initial + continuation packets):
//  1. Window 32768, no preset, thinking=medium (8192) -> local reject, 0 packets, 0 story commit, actionable error.
//  2. Window 32768, preset max_tokens=4096, thinking=medium (8192) -> local reject (not context_length_exceeded), 0 packets, 0 story commit.
//  3. Window 32768, preset max_tokens=12000, thinking=medium (8192) -> 2 packets (12000/8192), normal commit.
//  4. Window 32768, preset max_tokens=4096, thinking=off -> 2 packets (4096, no thinking), normal commit.
//  5. Window 131072, preset max_tokens=4096, thinking=medium (8192) -> local reject (never expanded to 64000/8192), 0 packets, 0 story commit.
//  6. Window 131072, no preset, thinking=medium (8192) -> 2 packets (64000/8192), normal commit.
func TestP3OfficialEntryAnthropicThinkingWindowBudgetMatrix(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p3_webui_thinking_matrix.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Strict loopback Anthropic Messages upstream enforcing max_tokens > thinking.budget_tokens.
	var (
		upstreamMu sync.Mutex
		received   []map[string]any
	)
	resetReceived := func() []map[string]any {
		upstreamMu.Lock()
		defer upstreamMu.Unlock()
		out := append([]map[string]any(nil), received...)
		received = nil
		return out
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		upstreamMu.Lock()
		received = append(received, body)
		upstreamMu.Unlock()

		for _, bad := range []string{"frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort"} {
			if _, exists := body[bad]; exists {
				http.Error(w, "Extra inputs are not permitted: "+bad, http.StatusBadRequest)
				return
			}
		}
		if th, ok := body["thinking"].(map[string]any); ok && th["type"] != "disabled" {
			budget, _ := th["budget_tokens"].(float64)
			maxTok, _ := body["max_tokens"].(float64)
			if budget > 0 && maxTok <= budget {
				http.Error(w, "fixture max_tokens must exceed thinking.budget_tokens", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "msg_strict_ok",
			"type":    "message",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "夜色沉静，炉火微明。"}},
		})
	}))
	defer upstream.Close()

	// Execute real BridgeExtensionTS in Node with real contextbudget.Measure + FormatPreSendConflictError.
	runStrictBridgeStep := func(t *testing.T, turnCtx pirpc.TurnContext, window int, basePayload map[string]any) (bool, int, error, []pirpc.ParamCompatNote) {
		t.Helper()
		var (
			mu         sync.Mutex
			preSendErr error
			overBudget bool
			notes      []pirpc.ParamCompatNote
		)
		bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/turn-context":
				_ = json.NewEncoder(w).Encode(turnCtx)
			case "/compat-notes":
				var body struct {
					Notes []pirpc.ParamCompatNote `json:"notes"`
				}
				if json.NewDecoder(r.Body).Decode(&body) == nil {
					mu.Lock()
					notes = append(notes, body.Notes...)
					mu.Unlock()
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case "/pre-send-reject":
				var body pirpc.PreSendConflict
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "invalid", http.StatusBadRequest)
					return
				}
				if window > 0 {
					body.Window = window
				}
				if turnCtx.ModelMaxTokens > 0 {
					body.ModelMaxTokens = turnCtx.ModelMaxTokens
				}
				if turnCtx.TurnAPI != "" {
					body.API = turnCtx.TurnAPI
				}
				mu.Lock()
				if preSendErr == nil {
					preSendErr = pirpc.FormatPreSendConflictError(body)
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case "/budget":
				var v struct {
					Turn  uint64
					Bytes int
					Reply int
					Tools bool
				}
				if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
					http.Error(w, "invalid", http.StatusBadRequest)
					return
				}
				est := contextbudget.Measure(window, v.Bytes, v.Reply, v.Tools)
				allow := !est.Exceeded()
				mu.Lock()
				if !allow {
					overBudget = true
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]bool{"allow": allow})
			default:
				http.NotFound(w, r)
			}
		}))
		defer bridgeSrv.Close()

		workDir := t.TempDir()
		extPath := filepath.Join(workDir, "bridge_ext.ts")
		if err := os.WriteFile(extPath, []byte(pirpc.BridgeExtensionTS), 0o644); err != nil {
			t.Fatalf("write bridge_ext.ts: %v", err)
		}
		payloadJSON, _ := json.Marshal(basePayload)
		runnerJS := fmt.Sprintf(`
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(%q).href);
const handlers = new Map();
const pi = {
  registerTool() {},
  on(ev, fn) { handlers.set(ev, fn); },
  getActiveTools() { return []; },
  setActiveTools() {},
};
mod.default(pi);
const payload = %s;
let aborted = false;
const extCtx = { model: { api: %q }, abort() { aborted = true; } };
await handlers.get("before_agent_start")({ systemPromptOptions: { skills: [] } }, extCtx);
const out = await handlers.get("before_provider_request")({ payload }, extCtx);
if (aborted) {
  console.log(JSON.stringify({ aborted: true, status: 0 }));
  process.exit(0);
}
const resp = await fetch(%q, {
  method: "POST",
  headers: { "Content-Type": "application/json", "x-api-key": "sk-synthetic-p3" },
  body: JSON.stringify(out),
});
console.log(JSON.stringify({ aborted: false, status: resp.status }));
`, extPath, string(payloadJSON), turnCtx.TurnAPI, upstream.URL+"/v1/messages")
		runnerPath := filepath.Join(workDir, "runner.mjs")
		if err := os.WriteFile(runnerPath, []byte(runnerJS), 0o644); err != nil {
			t.Fatalf("write runner.mjs: %v", err)
		}
		cmd := exec.Command(nodePath, "--experimental-strip-types", runnerPath)
		cmd.Env = append(os.Environ(),
			"PI_TAVERN_BRIDGE_URL="+bridgeSrv.URL,
			"PI_TAVERN_BRIDGE_TOKEN=test-token",
		)
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node runner failed: %v\noutput:\n%s", err, string(outBytes))
		}
		var res struct {
			Aborted bool `json:"aborted"`
			Status  int  `json:"status"`
		}
		lines := strings.Split(strings.TrimSpace(string(outBytes)), "\n")
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
			t.Fatalf("parse runner output: %v\nraw:\n%s", err, string(outBytes))
		}
		mu.Lock()
		defer mu.Unlock()
		if preSendErr != nil {
			return res.Aborted, res.Status, preSendErr, notes
		}
		if overBudget {
			return res.Aborted, res.Status, contextbudget.ErrLocal, notes
		}
		return res.Aborted, res.Status, nil, notes
	}

	var turnSeq uint64
	fakePi := &pirpc.FakeRuntime{
		Status: pirpc.Status{Available: true},
		RunTurnFn: func(_ context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			turnSeq++
			meta := pirpc.TurnModelMeta{
				Provider:      "anthropic",
				ModelID:       "claude-sonnet-4-5",
				API:           pirpc.APIAnthropicMessages,
				Reasoning:     true,
				MaxTokens:     64000,
				ContextWindow: 200000,
			}
			resolvedParams, notes := pirpc.ResolveProviderParamsForAPI(meta.API, meta, req.ProviderParams)
			turnCtx := pirpc.TurnContext{
				Active:         true,
				BudgetTurn:     turnSeq,
				TurnAPI:        meta.API,
				ModelMaxTokens: meta.MaxTokens,
				ProviderParams: resolvedParams,
			}
			if req.ContextWindow > 0 && (resolvedParams == nil || resolvedParams.MaxTokens == nil) {
				turnCtx.DefaultReplyLimit = req.ContextWindow
			}

			// Simulate initial packet (step 1) + tool continuation packet (step 2).
			for step := 1; step <= 2; step++ {
				basePayload := map[string]any{
					"model":      meta.ModelID,
					"max_tokens": 64000,
					"messages":   []any{map[string]any{"role": "user", "content": fmt.Sprintf("step %d", step)}},
				}
				if strings.EqualFold(req.ThinkingLevel, "medium") {
					basePayload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 8192}
				}
				aborted, status, stepErr, stepNotes := runStrictBridgeStep(t, turnCtx, req.ContextWindow, basePayload)
				notes = append(notes, stepNotes...)
				if stepErr != nil {
					return pirpc.TurnResult{}, stepErr
				}
				if aborted {
					return pirpc.TurnResult{}, fmt.Errorf("bridge aborted at step %d", step)
				}
				if status != http.StatusOK {
					return pirpc.TurnResult{}, fmt.Errorf("strict upstream step %d returned HTTP %d", step, status)
				}
			}

			prose := "夜色沉静，炉火微明。"
			if req.Callbacks.OnTextDelta != nil {
				req.Callbacks.OnTextDelta(prose)
			}
			if len(notes) > 0 && req.Callbacks.OnCompatNotes != nil {
				req.Callbacks.OnCompatNotes(notes)
			}
			return pirpc.TurnResult{
				FinalText:   prose,
				ActiveModel: req.Model,
				TurnAPI:     meta.API,
				CompatNotes: notes,
			}, nil
		},
	}

	h := NewHandlerWithOptions(st, Options{
		PiRuntime:             fakePi,
		AllowLoopbackUpstream: true,
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Configure settings via POST /api/settings and verify via GET /api/settings.
	saveAndVerifySettings := func(window int, thinkingLevel, activePresetName string) {
		t.Helper()
		payload, _ := json.Marshal(store.AppSettings{
			RuntimeMode:      "pi_rpc",
			ProviderType:     "anthropic",
			BaseURL:          upstream.URL + "/v1",
			APIKey:           "sk-synthetic-p3",
			DefaultModel:     "anthropic/claude-sonnet-4-5",
			UserName:         "旅人",
			Temperature:      0.7,
			ContextWindow:    window,
			ThinkingLevel:    thinkingLevel,
			ActivePresetName: activePresetName,
		})
		// Save twice when scope may have changed (SaveSettings resets ContextWindow on scope change).
		for i := 0; i < 2; i++ {
			resp, err := http.Post(srv.URL+"/api/settings", "application/json", bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("POST /api/settings: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST /api/settings status=%d body=%s", resp.StatusCode, string(body))
			}
		}
		getResp, err := http.Get(srv.URL + "/api/settings")
		if err != nil {
			t.Fatalf("GET /api/settings: %v", err)
		}
		defer getResp.Body.Close()
		var gotEnv struct {
			Settings store.AppSettings `json:"settings"`
		}
		if err := json.NewDecoder(getResp.Body).Decode(&gotEnv); err != nil {
			t.Fatalf("decode GET /api/settings: %v", err)
		}
		got := gotEnv.Settings
		if got.ContextWindow != window {
			t.Fatalf("GET /api/settings contextWindow=%d want %d", got.ContextWindow, window)
		}
		if got.ThinkingLevel != thinkingLevel {
			t.Fatalf("GET /api/settings thinkingLevel=%q want %q", got.ThinkingLevel, thinkingLevel)
		}
		if got.ActivePresetName != activePresetName {
			t.Fatalf("GET /api/settings activePresetName=%q want %q", got.ActivePresetName, activePresetName)
		}
	}

	uploadPreset := func(name string, maxTokens int) string {
		t.Helper()
		presetJSON, _ := json.Marshal(map[string]any{
			"temperature": 0.75,
			"max_tokens":  maxTokens,
			"prompts": []map[string]any{
				{"identifier": "chatHistory", "marker": true},
				{"identifier": "style", "role": "system", "content": "保持简洁。"},
			},
		})
		var mpBuf bytes.Buffer
		mw := multipart.NewWriter(&mpBuf)
		fw, err := mw.CreateFormFile("files", name)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(presetJSON)
		_ = mw.Close()
		resp, err := http.Post(srv.URL+"/api/presets/upload", mw.FormDataContentType(), &mpBuf)
		if err != nil {
			t.Fatalf("POST /api/presets/upload: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/presets/upload status=%d body=%s", resp.StatusCode, string(raw))
		}
		getResp, err := http.Get(srv.URL + "/api/settings")
		if err != nil {
			t.Fatalf("GET /api/settings after upload: %v", err)
		}
		defer getResp.Body.Close()
		var gotEnv struct {
			Settings store.AppSettings `json:"settings"`
		}
		if err := json.NewDecoder(getResp.Body).Decode(&gotEnv); err != nil || gotEnv.Settings.ActivePresetName == "" {
			t.Fatalf("GET /api/settings after upload: err=%v activePresetName=%q", err, gotEnv.Settings.ActivePresetName)
		}
		return gotEnv.Settings.ActivePresetName
	}

	newSession := func(title string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"cardId": "__scratch__", "title": title, "ephemeral": false})
		resp, err := http.Post(srv.URL+"/api/sessions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /api/sessions: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			Session store.Session `json:"session"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Session.ID == "" {
			t.Fatalf("decode /api/sessions: err=%v out=%+v", err, out)
		}
		return out.Session.ID
	}

	streamTurn := func(sessionID, content string) []agent.StreamEvent {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{"sessionId": sessionID, "content": content})
		resp, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatalf("POST /api/chat/stream: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST /api/chat/stream status=%d body=%s", resp.StatusCode, string(raw))
		}
		var events []agent.StreamEvent
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				break
			}
			var ev agent.StreamEvent
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				t.Fatalf("unmarshal SSE frame %q: %v", payload, err)
			}
			events = append(events, ev)
		}
		return events
	}

	countAssistantTurns := func(sessionID string) int {
		t.Helper()
		resp, err := http.Get(srv.URL + "/api/sessions/detail?id=" + sessionID)
		if err != nil {
			t.Fatalf("GET /api/sessions/detail: %v", err)
		}
		defer resp.Body.Close()
		var detail struct {
			Turns []store.Turn `json:"turns"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode /api/sessions/detail: %v", err)
		}
		n := 0
		for _, tr := range detail.Turns {
			if tr.Role == "assistant" {
				n++
			}
		}
		return n
	}

	preset4096 := uploadPreset("p3-4096.json", 4096)
	preset12000 := uploadPreset("p3-12000.json", 12000)

	cases := []struct {
		name            string
		window          int
		thinking        string
		presetID        string
		wantReject      bool
		wantErrContains []string
		wantPackets     int
		wantMaxTokens   float64
		wantThinking    bool
	}{
		{
			name:            "window_32768_no_preset_thinking_medium",
			window:          32768,
			thinking:        "medium",
			presetID:        "",
			wantReject:      true,
			wantErrContains: []string{"请求参数冲突", "32768", "8192"},
			wantPackets:     0,
		},
		{
			name:            "window_32768_preset_4096_thinking_medium",
			window:          32768,
			thinking:        "medium",
			presetID:        preset4096,
			wantReject:      true,
			wantErrContains: []string{"请求参数冲突", "4096", "8192"},
			wantPackets:     0,
		},
		{
			name:          "window_32768_preset_12000_thinking_medium",
			window:        32768,
			thinking:      "medium",
			presetID:      preset12000,
			wantReject:    false,
			wantPackets:   2,
			wantMaxTokens: 12000,
			wantThinking:  true,
		},
		{
			name:          "window_32768_preset_4096_thinking_off",
			window:        32768,
			thinking:      "off",
			presetID:      preset4096,
			wantReject:    false,
			wantPackets:   2,
			wantMaxTokens: 4096,
			wantThinking:  false,
		},
		{
			name:            "window_131072_preset_4096_thinking_medium",
			window:          131072,
			thinking:        "medium",
			presetID:        preset4096,
			wantReject:      true,
			wantErrContains: []string{"请求参数冲突", "4096", "8192"},
			wantPackets:     0,
		},
		{
			name:          "window_131072_no_preset_thinking_medium",
			window:        131072,
			thinking:      "medium",
			presetID:      "",
			wantReject:    false,
			wantPackets:   2,
			wantMaxTokens: 64000,
			wantThinking:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetReceived()
			saveAndVerifySettings(tc.window, tc.thinking, tc.presetID)
			sessID := newSession("P3 Matrix " + tc.name)
			events := streamTurn(sessID, "测试回合："+tc.name)
			pkts := resetReceived()

			var errText string
			var hasDone bool
			for _, ev := range events {
				if ev.Type == "error" {
					errText = ev.Error
				}
				if ev.Type == "done" {
					hasDone = true
				}
			}

			if len(pkts) != tc.wantPackets {
				t.Fatalf("upstream packets=%d want %d (err=%q pkts=%v)", len(pkts), tc.wantPackets, errText, pkts)
			}
			committed := countAssistantTurns(sessID)
			if tc.wantReject {
				if errText == "" {
					t.Fatalf("expected SSE error on local reject, got events=%+v", events)
				}
				if strings.Contains(errText, "context_length_exceeded") {
					t.Fatalf("parameter conflict must not be misreported as context_length_exceeded: %q", errText)
				}
				for _, sub := range tc.wantErrContains {
					if !strings.Contains(errText, sub) {
						t.Fatalf("SSE error %q missing expected substring %q", errText, sub)
					}
				}
				if hasDone {
					t.Fatalf("rejected turn must not emit done event")
				}
				if committed != 0 {
					t.Fatalf("rejected turn must commit 0 assistant turns, got %d", committed)
				}
				return
			}

			if errText != "" || !hasDone {
				t.Fatalf("expected clean turn commit, err=%q hasDone=%v", errText, hasDone)
			}
			if committed != 1 {
				t.Fatalf("expected 1 committed assistant turn, got %d", committed)
			}
			for i, pkt := range pkts {
				if pkt["max_tokens"] != tc.wantMaxTokens {
					t.Fatalf("packet #%d max_tokens=%v want %v", i+1, pkt["max_tokens"], tc.wantMaxTokens)
				}
				th, hasTh := pkt["thinking"].(map[string]any)
				if tc.wantThinking {
					if !hasTh || th["budget_tokens"] != float64(8192) {
						t.Fatalf("packet #%d expected thinking.budget_tokens=8192, got %v", i+1, pkt["thinking"])
					}
				} else if hasTh {
					t.Fatalf("packet #%d expected thinking off, got %v", i+1, th)
				}
			}
		})
	}
}
