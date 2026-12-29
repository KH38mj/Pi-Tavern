package pirpc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func p3Float(v float64) *float64 { return &v }
func p3Int(v int) *int           { return &v }
func p3Int64(v int64) *int64     { return &v }

// runBridgeBeforeProviderRequest executes the real BridgeExtensionTS in Node
// against a real Go pirpc.Client loopback bridge HTTP server, returning the
// mutated payload, abort status, and any compat notes reported via /compat-notes.
type bridgeRunInput struct {
	TurnCtx      TurnContext
	Payload      map[string]any
	ModelAPI     string
	UpstreamURL  string
	UpstreamPath string
}

type bridgeRunOutput struct {
	Aborted        bool              `json:"aborted"`
	Payload        map[string]any    `json:"payload"`
	UpstreamStatus int               `json:"upstreamStatus"`
	CompatNotes    []ParamCompatNote `json:"-"`
	PreSendErr     error             `json:"-"`
	OverBudget     bool              `json:"-"`
}

func runBridgeBeforeProviderRequest(t *testing.T, in bridgeRunInput) bridgeRunOutput {
	t.Helper()
	node := requireNode(t)

	c := &Client{bridgeToken: "p3-bridge-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatalf("startBridgeHTTP: %v", err)
	}
	defer c.Close()

	st := &runStreamState{}
	c.turnMu.Lock()
	c.activeTurn = in.TurnCtx
	c.streamState = st
	c.streamActive = true
	c.turnMu.Unlock()

	dir := t.TempDir()
	bridgePath := filepath.Join(dir, "bridge.ts")
	if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o600); err != nil {
		t.Fatalf("write bridge.ts: %v", err)
	}
	payloadJSON, err := json.Marshal(in.Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	harness := fmt.Sprintf(`import { pathToFileURL } from "node:url";
const handlers = {};
let activeTools = ["card_lore", "update_vars", "recall_history", "memory_store", "preset_tool"];
const pi = {
  registerTool() {},
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return activeTools.slice(); },
  setActiveTools(next) { activeTools = next.slice(); },
};
const mod = await import(pathToFileURL(%q).href);
mod.default(pi);
await handlers["before_agent_start"][0]({ systemPromptOptions: { skills: [] } });
const payload = %s;
let aborted = false;
const extCtx = {
  abort() { aborted = true; },
  model: %s,
};
await handlers["before_provider_request"][0]({ payload }, extCtx);
let upstreamStatus = 0;
const upstreamURL = %q;
const upstreamPath = %q;
if (!aborted && upstreamURL) {
  const res = await fetch(upstreamURL + upstreamPath, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  upstreamStatus = res.status;
  await res.text();
}
console.log(JSON.stringify({ aborted, payload, upstreamStatus }));
`, bridgePath, string(payloadJSON),
		func() string {
			if in.ModelAPI == "" {
				return "undefined"
			}
			b, _ := json.Marshal(map[string]any{"api": in.ModelAPI, "provider": "synthetic", "id": "synthetic-model"})
			return string(b)
		}(),
		in.UpstreamURL, in.UpstreamPath)
	harnessPath := filepath.Join(dir, "harness.mjs")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write harness.mjs: %v", err)
	}

	cmd := exec.Command(node, harnessPath)
	cmd.Env = append(os.Environ(),
		"PI_TAVERN_BRIDGE_URL="+c.bridgeURL,
		"PI_TAVERN_BRIDGE_TOKEN="+c.bridgeToken,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("node harness failed: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
	}
	var out bridgeRunOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		t.Fatalf("decode node output %q: %v", stdout.String(), err)
	}
	st.mu.Lock()
	out.CompatNotes = append([]ParamCompatNote(nil), st.compatNotes...)
	out.PreSendErr = st.preSendErr
	out.OverBudget = st.overBudget
	st.mu.Unlock()
	return out
}

func hasCompatNote(notes []ParamCompatNote, param, action string) bool {
	for _, n := range notes {
		if n.Param == param && n.Action == action {
			return true
		}
	}
	return false
}

// TestP3OfficialPresetAnthropicMessagesAndControls verifies:
//  1. Official preset import adding frequency_penalty=0.2, presence_penalty=0.3,
//     seed=123, stop=["DONE_NOW"] never leaks any of the 4 raw fields to
//     Anthropic Messages, maps stop -> stop_sequences, reports explicit compat
//     notes, and succeeds (HTTP 200) against a strict Anthropic upstream.
//  2. Controls: no preset, cleared preset, and switching back to Chat
//     (openai-completions) all behave normally.
func TestP3OfficialPresetAnthropicMessagesAndControls(t *testing.T) {
	presetJSON := `{
		"temperature": 0.7,
		"frequency_penalty": 0.2,
		"presence_penalty": 0.3,
		"seed": 123,
		"stop": ["DONE_NOW"],
		"prompts": [
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "P3 regression style"}
		]
	}`
	parsed, err := card.ParsePresetBytes([]byte(presetJSON), "p3-anthropic-preset")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if parsed.Sampling.FrequencyPenalty == nil || *parsed.Sampling.FrequencyPenalty != 0.2 ||
		parsed.Sampling.PresencePenalty == nil || *parsed.Sampling.PresencePenalty != 0.3 ||
		parsed.Sampling.Seed == nil || *parsed.Sampling.Seed != 123 ||
		len(parsed.Sampling.Stop) != 1 || parsed.Sampling.Stop[0] != "DONE_NOW" {
		t.Fatalf("unexpected imported preset sampling: %+v", parsed.Sampling)
	}

	// Strict loopback Anthropic Messages upstream: 400 on any of the 4 raw Chat fields.
	var mu sync.Mutex
	var lastAnthropicBody map[string]any
	anthropicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastAnthropicBody = body
		mu.Unlock()
		var bad []string
		for _, k := range []string{"frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort"} {
			if _, ok := body[k]; ok {
				bad = append(bad, k)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if len(bad) > 0 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": fmt.Sprintf("Extra inputs are not permitted: %v", bad)}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_ok", "type": "message"})
	}))
	defer anthropicUpstream.Close()

	// Strict loopback OpenAI Chat Completions upstream.
	var lastChatBody map[string]any
	chatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastChatBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, leaked := body["stop_sequences"]; leaked {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unexpected stop_sequences on chat"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl_ok"})
	}))
	defer chatUpstream.Close()

	temp := parsed.Temperature
	presetParams := &ProviderParams{
		Temperature:      &temp,
		FrequencyPenalty: parsed.Sampling.FrequencyPenalty,
		PresencePenalty:  parsed.Sampling.PresencePenalty,
		Seed:             parsed.Sampling.Seed,
		Stop:             parsed.Sampling.Stop,
	}

	// 1. Anthropic Messages WITH preset: 0 raw fields leaked, stop -> stop_sequences, HTTP 200.
	t.Run("anthropic_with_preset", func(t *testing.T) {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:         true,
				TurnAPI:        APIAnthropicMessages,
				ProviderParams: presetParams,
			},
			Payload: map[string]any{
				"model":      "claude-sonnet-4-20250514",
				"max_tokens": 1024,
				"messages":   []any{map[string]any{"role": "user", "content": "Hello"}},
				"stream":     true,
			},
			ModelAPI:     APIAnthropicMessages,
			UpstreamURL:  anthropicUpstream.URL,
			UpstreamPath: "/v1/messages",
		})
		if res.Aborted {
			t.Fatalf("unexpected abort on anthropic-messages")
		}
		if res.UpstreamStatus != http.StatusOK {
			t.Fatalf("strict Anthropic upstream returned %d, want 200; payload=%v", res.UpstreamStatus, res.Payload)
		}
		for _, forbidden := range []string{"frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort"} {
			if _, exists := lastAnthropicBody[forbidden]; exists {
				t.Fatalf("raw field %q leaked into Anthropic Messages: %v", forbidden, lastAnthropicBody)
			}
		}
		wantStop := []any{"DONE_NOW"}
		if !reflect.DeepEqual(lastAnthropicBody["stop_sequences"], wantStop) {
			t.Fatalf("stop_sequences = %#v, want %#v", lastAnthropicBody["stop_sequences"], wantStop)
		}
		for _, omitted := range []string{"frequency_penalty", "presence_penalty", "seed"} {
			if !hasCompatNote(res.CompatNotes, omitted, "omitted") {
				t.Fatalf("missing explicit omitted compat note for %q; got %+v", omitted, res.CompatNotes)
			}
		}
		if !hasCompatNote(res.CompatNotes, "stop", "mapped") {
			t.Fatalf("missing explicit mapped compat note for stop -> stop_sequences; got %+v", res.CompatNotes)
		}
	})

	// 2. Control: No preset on Anthropic Messages.
	t.Run("control_no_preset", func(t *testing.T) {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:  true,
				TurnAPI: APIAnthropicMessages,
			},
			Payload: map[string]any{
				"model":      "claude-sonnet-4-20250514",
				"max_tokens": 1024,
				"messages":   []any{map[string]any{"role": "user", "content": "No preset"}},
				"stream":     true,
			},
			ModelAPI:     APIAnthropicMessages,
			UpstreamURL:  anthropicUpstream.URL,
			UpstreamPath: "/v1/messages",
		})
		if res.Aborted || res.UpstreamStatus != http.StatusOK {
			t.Fatalf("no-preset control failed: aborted=%v status=%d", res.Aborted, res.UpstreamStatus)
		}
		if _, hasStop := lastAnthropicBody["stop_sequences"]; hasStop {
			t.Fatalf("no-preset control unexpectedly set stop_sequences: %v", lastAnthropicBody)
		}
	})

	// 3. Control: Cleared preset (only base temperature, no preset sampling fields).
	t.Run("control_cleared_preset", func(t *testing.T) {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:         true,
				TurnAPI:        APIAnthropicMessages,
				ProviderParams: &ProviderParams{Temperature: p3Float(0.8)},
			},
			Payload: map[string]any{
				"model":      "claude-sonnet-4-20250514",
				"max_tokens": 1024,
				"messages":   []any{map[string]any{"role": "user", "content": "Cleared preset"}},
				"stream":     true,
			},
			ModelAPI:     APIAnthropicMessages,
			UpstreamURL:  anthropicUpstream.URL,
			UpstreamPath: "/v1/messages",
		})
		if res.Aborted || res.UpstreamStatus != http.StatusOK {
			t.Fatalf("cleared-preset control failed: aborted=%v status=%d", res.Aborted, res.UpstreamStatus)
		}
		if lastAnthropicBody["temperature"] != 0.8 {
			t.Fatalf("cleared-preset temperature = %v, want 0.8", lastAnthropicBody["temperature"])
		}
		for _, k := range []string{"stop_sequences", "stop", "frequency_penalty", "presence_penalty", "seed"} {
			if _, ok := lastAnthropicBody[k]; ok {
				t.Fatalf("cleared-preset leaked %q: %v", k, lastAnthropicBody)
			}
		}
	})

	// 4. Control: Switching back to Chat (openai-completions) with the same preset.
	t.Run("control_switch_back_to_chat", func(t *testing.T) {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:         true,
				TurnAPI:        APIOpenAICompletions,
				ProviderParams: presetParams,
			},
			Payload: map[string]any{
				"model":    "deepseek-chat",
				"messages": []any{map[string]any{"role": "user", "content": "Back to chat"}},
				"stream":   true,
			},
			ModelAPI:     APIOpenAICompletions,
			UpstreamURL:  chatUpstream.URL,
			UpstreamPath: "/v1/chat/completions",
		})
		if res.Aborted || res.UpstreamStatus != http.StatusOK {
			t.Fatalf("switch-back-to-chat control failed: aborted=%v status=%d", res.Aborted, res.UpstreamStatus)
		}
		if lastChatBody["frequency_penalty"] != 0.2 || lastChatBody["presence_penalty"] != 0.3 ||
			lastChatBody["seed"] != float64(123) || !reflect.DeepEqual(lastChatBody["stop"], []any{"DONE_NOW"}) {
			t.Fatalf("chat control missing expected sampling params: %v", lastChatBody)
		}
	})
}

// TestP3FiveAPIClassesOriginalVsPresetAndInvariants compares original vs preset
// packets across all 5 P0 API classes, verifying protocol-specific mapping,
// explicit compatibility notes, Pi thinking/cache/tool format reuse, and zero
// duplicate or relaxed tool registrations.
func TestP3FiveAPIClassesOriginalVsPresetAndInvariants(t *testing.T) {
	fullPreset := &ProviderParams{
		ReasoningEffort:  "high",
		ThinkingConfig:   map[string]any{"thinkingLevel": "HIGH"},
		Temperature:      p3Float(0.65),
		TopP:             p3Float(0.9),
		TopK:             p3Int(40),
		FrequencyPenalty: p3Float(0.2),
		PresencePenalty:  p3Float(0.3),
		MaxTokens:        p3Int(512),
		Stop:             []string{"DONE_NOW"},
		Seed:             p3Int64(123),
	}

	// 1. openai-completions
	t.Run("openai-completions", func(t *testing.T) {
		basePayload := func() map[string]any {
			return map[string]any{
				"model":            "deepseek-chat",
				"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
				"prompt_cache_key": "pi-random-uuid",
				"tools": []any{
					map[string]any{"type": "function", "function": map[string]any{"name": "card_lore", "parameters": map[string]any{"type": "object"}}},
					map[string]any{"type": "function", "function": map[string]any{"name": "recall_history", "parameters": map[string]any{"type": "object"}}},
				},
			}
		}
		orig := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIOpenAICompletions, PromptCacheKey: "sess-key-1"},
			Payload: basePayload(),
		})
		preset := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIOpenAICompletions, PromptCacheKey: "sess-key-1", ProviderParams: fullPreset},
			Payload: basePayload(),
		})
		if orig.Aborted || preset.Aborted {
			t.Fatalf("unexpected abort: orig=%v preset=%v", orig.Aborted, preset.Aborted)
		}
		if preset.Payload["temperature"] != 0.65 || preset.Payload["top_p"] != 0.9 ||
			preset.Payload["frequency_penalty"] != 0.2 || preset.Payload["presence_penalty"] != 0.3 ||
			preset.Payload["max_tokens"] != float64(512) || preset.Payload["seed"] != float64(123) ||
			preset.Payload["reasoning_effort"] != "high" || preset.Payload["prompt_cache_key"] != "sess-key-1" ||
			!reflect.DeepEqual(preset.Payload["stop"], []any{"DONE_NOW"}) {
			t.Fatalf("openai-completions preset payload mismatch: %v", preset.Payload)
		}
		if _, leaked := preset.Payload["top_k"]; leaked {
			t.Fatalf("top_k leaked into openai-completions: %v", preset.Payload)
		}
		if !hasCompatNote(preset.CompatNotes, "top_k", "omitted") {
			t.Fatalf("missing top_k omitted compat note: %+v", preset.CompatNotes)
		}
		if !reflect.DeepEqual(orig.Payload["tools"], preset.Payload["tools"]) {
			t.Fatalf("tools mutated by preset on openai-completions:\norig=%v\npreset=%v", orig.Payload["tools"], preset.Payload["tools"])
		}
	})

	// 2. openai-responses
	t.Run("openai-responses", func(t *testing.T) {
		basePayload := func() map[string]any {
			return map[string]any{
				"model":            "gpt-5",
				"input":            []any{map[string]any{"role": "user", "content": "hi"}},
				"prompt_cache_key": "pi-random-uuid",
				"tools": []any{
					map[string]any{"type": "function", "name": "card_lore", "parameters": map[string]any{"type": "object"}},
				},
			}
		}
		orig := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIOpenAIResponses, PromptCacheKey: "sess-key-2"},
			Payload: basePayload(),
		})
		preset := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIOpenAIResponses, PromptCacheKey: "sess-key-2", ProviderParams: fullPreset},
			Payload: basePayload(),
		})
		if orig.Aborted || preset.Aborted {
			t.Fatalf("unexpected abort")
		}
		if preset.Payload["temperature"] != 0.65 || preset.Payload["top_p"] != 0.9 ||
			preset.Payload["max_output_tokens"] != float64(512) || preset.Payload["prompt_cache_key"] != "sess-key-2" {
			t.Fatalf("openai-responses preset payload mismatch: %v", preset.Payload)
		}
		reasoning, _ := preset.Payload["reasoning"].(map[string]any)
		if reasoning["effort"] != "high" {
			t.Fatalf("openai-responses reasoning.effort missing: %v", preset.Payload)
		}
		for _, forbidden := range []string{"max_tokens", "max_completion_tokens", "frequency_penalty", "presence_penalty", "stop", "seed", "top_k", "reasoning_effort"} {
			if _, leaked := preset.Payload[forbidden]; leaked {
				t.Fatalf("forbidden field %q leaked into openai-responses: %v", forbidden, preset.Payload)
			}
		}
		for _, omitted := range []string{"top_k", "frequency_penalty", "presence_penalty", "stop", "seed"} {
			if !hasCompatNote(preset.CompatNotes, omitted, "omitted") {
				t.Fatalf("missing omitted compat note for %q on openai-responses: %+v", omitted, preset.CompatNotes)
			}
		}
		if !reflect.DeepEqual(orig.Payload["tools"], preset.Payload["tools"]) {
			t.Fatalf("tools mutated by preset on openai-responses")
		}
	})

	// 3. anthropic-messages (both standard and with Pi native thinking + cache_control)
	t.Run("anthropic-messages", func(t *testing.T) {
		basePayload := func(withThinking bool) map[string]any {
			p := map[string]any{
				"model":      "claude-sonnet-4-20250514",
				"max_tokens": 4096,
				"system":     []any{map[string]any{"type": "text", "text": "SYS", "cache_control": map[string]any{"type": "ephemeral"}}},
				"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
				"tools": []any{
					map[string]any{
						"name":          "card_lore",
						"description":   "lookup",
						"input_schema":  map[string]any{"type": "object"},
						"cache_control": map[string]any{"type": "ephemeral"},
					},
				},
			}
			if withThinking {
				p["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 2048}
			}
			return p
		}
		orig := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIAnthropicMessages, PromptCacheKey: "must-not-inject"},
			Payload: basePayload(false),
		})
		preset := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIAnthropicMessages, PromptCacheKey: "must-not-inject", ProviderParams: fullPreset},
			Payload: basePayload(false),
		})
		if orig.Aborted || preset.Aborted {
			t.Fatalf("unexpected abort on anthropic-messages")
		}
		if preset.Payload["temperature"] != 0.65 || preset.Payload["top_p"] != 0.9 ||
			preset.Payload["top_k"] != float64(40) || preset.Payload["max_tokens"] != float64(512) ||
			!reflect.DeepEqual(preset.Payload["stop_sequences"], []any{"DONE_NOW"}) {
			t.Fatalf("anthropic-messages preset payload mismatch: %v", preset.Payload)
		}
		for _, forbidden := range []string{"frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort", "prompt_cache_key"} {
			if _, leaked := preset.Payload[forbidden]; leaked {
				t.Fatalf("forbidden field %q leaked into anthropic-messages: %v", forbidden, preset.Payload)
			}
		}
		if !reflect.DeepEqual(orig.Payload["tools"], preset.Payload["tools"]) {
			t.Fatalf("anthropic tools/cache_control mutated by preset")
		}
		if !reflect.DeepEqual(orig.Payload["system"], preset.Payload["system"]) {
			t.Fatalf("anthropic system cache_control mutated by preset")
		}

		// With Pi native thinking active and preset max_tokens=512 <= budget_tokens=2048:
		// must NEVER silently expand user's 512 cap to Pi's 4096 — must reject locally
		// with an actionable pre-send conflict error (0 upstream requests).
		thinkingConflictRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIAnthropicMessages, ProviderParams: fullPreset},
			Payload: basePayload(true),
		})
		if !thinkingConflictRes.Aborted {
			t.Fatalf("anthropic thinking payload with max_tokens=512 <= budget_tokens=2048 must abort locally, got payload=%v", thinkingConflictRes.Payload)
		}
		if thinkingConflictRes.PreSendErr == nil || !strings.Contains(thinkingConflictRes.PreSendErr.Error(), "512") || !strings.Contains(thinkingConflictRes.PreSendErr.Error(), "2048") {
			t.Fatalf("expected actionable pre-send conflict error mentioning 512 and 2048, got %v", thinkingConflictRes.PreSendErr)
		}

		// With Pi native thinking active and compatible preset max_tokens=3072 > budget_tokens=2048:
		// temperature/top_p/top_k must NOT override Pi thinking (with compat notes),
		// max_tokens=3072 is applied, and stop_sequences is mapped.
		compatPreset := *fullPreset
		compatPreset.MaxTokens = p3Int(3072)
		thinkingRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIAnthropicMessages, ProviderParams: &compatPreset},
			Payload: basePayload(true),
		})
		if thinkingRes.Aborted {
			t.Fatalf("unexpected abort on compatible anthropic thinking payload: err=%v", thinkingRes.PreSendErr)
		}
		for _, forbidden := range []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "seed", "stop", "reasoning_effort"} {
			if _, exists := thinkingRes.Payload[forbidden]; exists {
				t.Fatalf("anthropic thinking payload must not carry %q: %v", forbidden, thinkingRes.Payload)
			}
		}
		if thinkingRes.Payload["max_tokens"] != float64(3072) {
			t.Fatalf("anthropic thinking max_tokens should be 3072 (> budget_tokens=2048), got %v", thinkingRes.Payload["max_tokens"])
		}
		if !reflect.DeepEqual(thinkingRes.Payload["stop_sequences"], []any{"DONE_NOW"}) {
			t.Fatalf("anthropic thinking stop_sequences missing: %v", thinkingRes.Payload)
		}
		if !hasCompatNote(thinkingRes.CompatNotes, "temperature", "omitted") {
			t.Fatalf("missing anthropic thinking temperature compat note: %+v", thinkingRes.CompatNotes)
		}
	})

	// 4. google-generative-ai (SDK config shape)
	t.Run("google-generative-ai", func(t *testing.T) {
		basePayload := func() map[string]any {
			return map[string]any{
				"model":    "gemini-2.5-pro",
				"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
				"config": map[string]any{
					"tools": []any{
						map[string]any{"functionDeclarations": []any{map[string]any{"name": "card_lore", "parameters": map[string]any{"type": "object"}}}},
					},
				},
			}
		}
		orig := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIGoogleGenerativeAI},
			Payload: basePayload(),
		})
		preset := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIGoogleGenerativeAI, ProviderParams: fullPreset},
			Payload: basePayload(),
		})
		if orig.Aborted || preset.Aborted {
			t.Fatalf("unexpected abort on google-generative-ai")
		}
		cfg, _ := preset.Payload["config"].(map[string]any)
		if cfg["temperature"] != 0.65 || cfg["topP"] != 0.9 || cfg["topK"] != float64(40) ||
			cfg["frequencyPenalty"] != 0.2 || cfg["presencePenalty"] != 0.3 ||
			cfg["maxOutputTokens"] != float64(512) || cfg["seed"] != float64(123) ||
			!reflect.DeepEqual(cfg["stopSequences"], []any{"DONE_NOW"}) {
			t.Fatalf("google-generative-ai config mismatch: %v", cfg)
		}
		for _, forbidden := range []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "max_tokens", "stop", "seed", "reasoning_effort"} {
			if _, leaked := preset.Payload[forbidden]; leaked {
				t.Fatalf("top-level Chat key %q leaked into google-generative-ai: %v", forbidden, preset.Payload)
			}
		}
		origCfg, _ := orig.Payload["config"].(map[string]any)
		if !reflect.DeepEqual(origCfg["tools"], cfg["tools"]) {
			t.Fatalf("gemini tools mutated by preset")
		}
	})

	// 5. mistral-conversations (both SDK camelCase and wire snake_case)
	t.Run("mistral-conversations", func(t *testing.T) {
		sdkPayload := func() map[string]any {
			return map[string]any{
				"model":      "mistral-large-latest",
				"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
				"maxTokens":  1024,
				"safePrompt": false,
				"tools": []any{
					map[string]any{"type": "function", "function": map[string]any{"name": "card_lore", "parameters": map[string]any{"type": "object"}}},
				},
			}
		}
		orig := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIMistralConversations},
			Payload: sdkPayload(),
		})
		preset := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIMistralConversations, ProviderParams: fullPreset},
			Payload: sdkPayload(),
		})
		if orig.Aborted || preset.Aborted {
			t.Fatalf("unexpected abort on mistral-conversations")
		}
		if preset.Payload["temperature"] != 0.65 || preset.Payload["topP"] != 0.9 ||
			preset.Payload["frequencyPenalty"] != 0.2 || preset.Payload["presencePenalty"] != 0.3 ||
			preset.Payload["maxTokens"] != float64(512) || preset.Payload["randomSeed"] != float64(123) ||
			!reflect.DeepEqual(preset.Payload["stop"], []any{"DONE_NOW"}) {
			t.Fatalf("mistral-conversations SDK preset mismatch: %v", preset.Payload)
		}
		for _, forbidden := range []string{"seed", "top_k", "reasoning_effort", "max_tokens"} {
			if _, leaked := preset.Payload[forbidden]; leaked {
				t.Fatalf("forbidden key %q leaked into mistral-conversations SDK payload: %v", forbidden, preset.Payload)
			}
		}
		if !hasCompatNote(preset.CompatNotes, "top_k", "omitted") || !hasCompatNote(preset.CompatNotes, "seed", "mapped") {
			t.Fatalf("missing mistral compat notes: %+v", preset.CompatNotes)
		}
		if !reflect.DeepEqual(orig.Payload["tools"], preset.Payload["tools"]) {
			t.Fatalf("mistral tools mutated by preset")
		}

		// Wire snake_case Mistral payload
		wireRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: APIMistralConversations, ProviderParams: fullPreset},
			Payload: map[string]any{
				"model":    "mistral-large-latest",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			},
		})
		if wireRes.Payload["random_seed"] != float64(123) || wireRes.Payload["max_tokens"] != float64(512) {
			t.Fatalf("mistral-conversations wire preset mismatch: %v", wireRes.Payload)
		}
		if _, leaked := wireRes.Payload["seed"]; leaked {
			t.Fatalf("raw seed leaked into mistral-conversations wire payload: %v", wireRes.Payload)
		}
	})
}

// TestP3NoGuessingByUnknownAPIOrNonGeminiFallback verifies that an unknown or
// unset turnAPI never falls back to "non-Gemini => Chat".
func TestP3NoGuessingByUnknownAPIOrNonGeminiFallback(t *testing.T) {
	params := &ProviderParams{
		Temperature:      p3Float(0.7),
		FrequencyPenalty: p3Float(0.2),
		PresencePenalty:  p3Float(0.3),
		Seed:             p3Int64(123),
		Stop:             []string{"DONE_NOW"},
	}
	for _, api := range []string{"", "custom-unknown-wire-v9"} {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{Active: true, TurnAPI: api, ProviderParams: params},
			Payload: map[string]any{
				"model":    "mystery-model",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			},
		})
		if res.Aborted {
			t.Fatalf("recognized messages shape with unknown API %q should not abort, just omit unverified params", api)
		}
		for _, k := range []string{"temperature", "frequency_penalty", "presence_penalty", "seed", "stop", "stop_sequences"} {
			if _, leaked := res.Payload[k]; leaked {
				t.Fatalf("unknown API %q leaked %q via Chat fallback: %v", api, k, res.Payload)
			}
		}
		if !hasCompatNote(res.CompatNotes, "frequency_penalty", "omitted") || !hasCompatNote(res.CompatNotes, "stop", "omitted") {
			t.Fatalf("unknown API %q missing explicit omitted compat notes: %+v", api, res.CompatNotes)
		}
	}
}

// TestP3FailClosedUnknownStructureAndAnthropicToolFiltering verifies:
//  1. Unknown request/tool structures are aborted before sending (0 upstream hits).
//  2. Anthropic tool format ({ name, description, input_schema, cache_control })
//     is properly filtered under strictView and disabledTools without dropping
//     allowed tools or relaxing permissions.
func TestP3FailClosedUnknownStructureAndAnthropicToolFiltering(t *testing.T) {
	var upstreamHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	unknownCases := []struct {
		name    string
		ctx     TurnContext
		payload map[string]any
	}{
		{
			name:    "unknown_request_shape_no_messages_input_contents",
			ctx:     TurnContext{Active: true, TurnAPI: APIOpenAICompletions},
			payload: map[string]any{"model": "x", "prompt": "raw completion", "tools": []any{}},
		},
		{
			name:    "non_array_tools",
			ctx:     TurnContext{Active: true, TurnAPI: APIOpenAICompletions, DisabledTools: []string{"card_lore"}},
			payload: map[string]any{"model": "x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": map[string]any{"card_lore": true}},
		},
		{
			name:    "unknown_tool_item_shape",
			ctx:     TurnContext{Active: true, TurnAPI: APIAnthropicMessages, DisabledTools: []string{"card_lore"}},
			payload: map[string]any{"model": "x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": []any{map[string]any{"mystery_tool": "bash"}}},
		},
		{
			name:    "legacy_functions_container",
			ctx:     TurnContext{Active: true, TurnAPI: APIOpenAICompletions},
			payload: map[string]any{"model": "x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "functions": []any{map[string]any{"name": "bash"}}},
		},
		{
			name:    "nested_request_tools_container",
			ctx:     TurnContext{Active: true, TurnAPI: APIOpenAICompletions},
			payload: map[string]any{"model": "x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "request": map[string]any{"tools": []any{map[string]any{"name": "bash"}}}},
		},
	}
	for _, tc := range unknownCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
				TurnCtx:      tc.ctx,
				Payload:      tc.payload,
				UpstreamURL:  upstream.URL,
				UpstreamPath: "/v1/messages",
			})
			if !res.Aborted {
				t.Fatalf("case %s: expected fail-closed abort, got aborted=false payload=%v", tc.name, res.Payload)
			}
		})
	}
	if upstreamHits != 0 {
		t.Fatalf("unknown structures must send 0 requests to upstream, got %d", upstreamHits)
	}

	// Anthropic tools under disabledTools: drops disabled & duplicate tools, keeps allowed.
	t.Run("anthropic_disabled_tools_and_dedup", func(t *testing.T) {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:        true,
				TurnAPI:       APIAnthropicMessages,
				DisabledTools: []string{"card_lore"},
			},
			Payload: map[string]any{
				"model":    "claude-sonnet-4-20250514",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
				"tools": []any{
					map[string]any{"name": "card_lore", "input_schema": map[string]any{"type": "object"}},
					map[string]any{"name": "update_vars", "input_schema": map[string]any{"type": "object"}, "cache_control": map[string]any{"type": "ephemeral"}},
					map[string]any{"name": "update_vars", "input_schema": map[string]any{"type": "object"}},
				},
			},
		})
		if res.Aborted {
			t.Fatalf("unexpected abort filtering valid Anthropic tools")
		}
		tools, _ := res.Payload["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("expected 1 deduplicated remaining Anthropic tool, got %d: %v", len(tools), tools)
		}
		tool0, _ := tools[0].(map[string]any)
		if tool0["name"] != "update_vars" || tool0["cache_control"] == nil {
			t.Fatalf("unexpected remaining Anthropic tool: %v", tool0)
		}
	})

	// Anthropic tools under strictView allowlist: keeps allowlisted, rewrites memory_store.input_schema to search-only.
	t.Run("anthropic_strict_view_allowlist", func(t *testing.T) {
		c := &Client{bridgeToken: "p3-strict-token"}
		if err := c.startBridgeHTTP(); err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		c.turnMu.Lock()
		c.activeTurn = TurnContext{
			Active:             true,
			TurnAPI:            APIAnthropicMessages,
			StrictView:         true,
			ViewID:             "view-p3",
			StrictAllowedTools: []string{"card_lore", "memory_store"},
		}
		c.streamCB = StreamCallbacks{
			OnBeforeRequest: func() error { return nil },
		}
		c.streamActive = true
		c.turnMu.Unlock()

		node := requireNode(t)
		dir := t.TempDir()
		bridgePath := filepath.Join(dir, "bridge.ts")
		if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o600); err != nil {
			t.Fatal(err)
		}
		harness := fmt.Sprintf(`import { pathToFileURL } from "node:url";
const handlers = {};
const pi = { registerTool() {}, on(n, fn) { (handlers[n] ||= []).push(fn); }, getActiveTools() { return []; }, setActiveTools() {} };
const mod = await import(pathToFileURL(%q).href);
mod.default(pi);
await handlers["before_agent_start"][0]({ systemPromptOptions: { skills: [] } });
const payload = {
  model: "claude-sonnet-4-20250514",
  messages: [{ role: "user", content: "hi" }],
  tools: [
    { name: "card_lore", description: "orig", input_schema: { type: "object" }, cache_control: { type: "ephemeral" } },
    { name: "update_vars", description: "disallowed", input_schema: { type: "object" } },
    { name: "memory_store", description: "full", input_schema: { type: "object", properties: { action: { enum: ["save", "search", "forget"] } } } },
  ],
};
let aborted = false;
await handlers["before_provider_request"][0]({ payload }, { abort() { aborted = true; } });
console.log(JSON.stringify({ aborted, payload }));
`, bridgePath)
		harnessPath := filepath.Join(dir, "strict_anthropic.mjs")
		if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(node, harnessPath)
		cmd.Env = append(os.Environ(), "PI_TAVERN_BRIDGE_URL="+c.bridgeURL, "PI_TAVERN_BRIDGE_TOKEN="+c.bridgeToken)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("node strict anthropic failed: %v\nstderr=%s", err, stderr.String())
		}
		var out struct {
			Aborted bool           `json:"aborted"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.Aborted {
			t.Fatalf("unexpected abort on valid Anthropic strict view payload")
		}
		tools, _ := out.Payload["tools"].([]any)
		if len(tools) != 2 {
			t.Fatalf("expected 2 allowlisted Anthropic tools, got %d: %v", len(tools), tools)
		}
		memTool, _ := tools[1].(map[string]any)
		if memTool["name"] != "memory_store" {
			t.Fatalf("expected memory_store second, got %v", memTool)
		}
		if _, hasParams := memTool["parameters"]; hasParams {
			t.Fatalf("Anthropic tool must use input_schema, not parameters: %v", memTool)
		}
		schema, _ := memTool["input_schema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		action, _ := props["action"].(map[string]any)
		if !reflect.DeepEqual(action["enum"], []any{"search"}) {
			t.Fatalf("memory_store.input_schema action enum not restricted to search: %v", memTool)
		}
	})
}

// TestP3PresetNonOverrideAndHardCaps verifies presets can never override model,
// URL, auth, tool permissions, or hard caps (modelMaxTokens & defaultReplyLimit).
func TestP3PresetNonOverrideAndHardCaps(t *testing.T) {
	// 1. Go-level ResolveProviderParamsForAPI hard-cap clamping & compat notes.
	meta := TurnModelMeta{
		Provider:  "anthropic",
		ModelID:   "claude-sonnet-4-20250514",
		API:       APIAnthropicMessages,
		MaxTokens: 4096,
	}
	inParams := &ProviderParams{
		Temperature:      p3Float(0.7),
		FrequencyPenalty: p3Float(0.2),
		PresencePenalty:  p3Float(0.3),
		MaxTokens:        p3Int(999999),
		Stop:             []string{"DONE_NOW"},
		Seed:             p3Int64(123),
	}
	resolved, notes := ResolveProviderParamsForAPI(meta.API, meta, inParams)
	if resolved == nil || resolved.MaxTokens == nil || *resolved.MaxTokens != 4096 {
		t.Fatalf("expected max_tokens clamped to 4096, got %+v", resolved)
	}
	if resolved.FrequencyPenalty != nil || resolved.PresencePenalty != nil || resolved.Seed != nil {
		t.Fatalf("unsupported Anthropic fields must be stripped in ResolveProviderParamsForAPI: %+v", resolved)
	}
	if !hasCompatNote(notes, "max_tokens", "clamped") || !hasCompatNote(notes, "frequency_penalty", "omitted") {
		t.Fatalf("missing expected compat notes: %+v", notes)
	}

	// 2. Bridge-level non-override of model, tool_choice, tools, and hard cap enforcement.
	res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 4096,
			ProviderParams: inParams,
		},
		Payload: map[string]any{
			"model":       "pinned-claude-model",
			"max_tokens":  1024,
			"tool_choice": map[string]any{"type": "auto"},
			"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
			"tools": []any{
				map[string]any{"name": "card_lore", "input_schema": map[string]any{"type": "object"}},
			},
		},
	})
	if res.Aborted {
		t.Fatalf("unexpected abort")
	}
	if res.Payload["model"] != "pinned-claude-model" {
		t.Fatalf("preset altered model: %v", res.Payload["model"])
	}
	if res.Payload["max_tokens"] != float64(4096) {
		t.Fatalf("bridge failed to clamp max_tokens to hard cap 4096: %v", res.Payload["max_tokens"])
	}
	if !hasCompatNote(res.CompatNotes, "max_tokens", "clamped") {
		t.Fatalf("missing bridge clamped compat note: %+v", res.CompatNotes)
	}
	// Verify deterministic sorted keys contain no auth/url/model override injections.
	keys := make([]string, 0, len(res.Payload))
	for k := range res.Payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, forbidden := range []string{"base_url", "baseUrl", "api_key", "apiKey", "authorization", "headers", "frequency_penalty", "presence_penalty", "seed", "stop"} {
		for _, k := range keys {
			if strings.EqualFold(k, forbidden) {
				t.Fatalf("forbidden key %q present in outbound payload: %v", k, keys)
			}
		}
	}
}

// TestP3OpenAICompletionsMaxTokensCapabilityGroups verifies through real
// BridgeExtensionTS (Node) that openai-completions strictly honors:
// 1. Default locked Pi Chat payload (max_completion_tokens present, no compat override) -> max_completion_tokens=333, no max_tokens.
// 2. Explicit legacy compat (compat.maxTokensField="max_tokens") -> max_tokens=333, no max_completion_tokens (even if payload started with max_completion_tokens).
// 3. Clearing preset MaxTokens does not leave stale 333 on either group.
func TestP3OpenAICompletionsMaxTokensCapabilityGroups(t *testing.T) {
	maxTok := 333
	temp := 0.35
	presetParams := &ProviderParams{
		Temperature: &temp,
		MaxTokens:   &maxTok,
	}

	// Group 1: Default locked Pi Chat Completions (Pi initializes max_completion_tokens).
	defRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			TurnAPI:        APIOpenAICompletions,
			ProviderParams: presetParams,
		},
		Payload: map[string]any{
			"model":                 "qa-model",
			"max_completion_tokens": 4096,
			"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
		},
	})
	if defRes.Aborted {
		t.Fatalf("default Chat unexpectedly aborted")
	}
	if defRes.Payload["max_completion_tokens"] != float64(333) {
		t.Fatalf("default Chat max_completion_tokens=%v want 333", defRes.Payload["max_completion_tokens"])
	}
	if _, exists := defRes.Payload["max_tokens"]; exists {
		t.Fatalf("default Chat must not include max_tokens: %v", defRes.Payload["max_tokens"])
	}

	// Group 2: Explicit legacy compat (compat.maxTokensField="max_tokens").
	legacyRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			TurnAPI:        APIOpenAICompletions,
			ModelCompat:    map[string]any{"maxTokensField": "max_tokens"},
			ProviderParams: presetParams,
		},
		Payload: map[string]any{
			"model":                 "qa-model-legacy",
			"max_completion_tokens": 4096,
			"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
		},
	})
	if legacyRes.Aborted {
		t.Fatalf("legacy-compat Chat unexpectedly aborted")
	}
	if legacyRes.Payload["max_tokens"] != float64(333) {
		t.Fatalf("legacy-compat Chat max_tokens=%v want 333", legacyRes.Payload["max_tokens"])
	}
	if _, exists := legacyRes.Payload["max_completion_tokens"]; exists {
		t.Fatalf("legacy-compat Chat must not include max_completion_tokens: %v", legacyRes.Payload["max_completion_tokens"])
	}

	// Cleared preset (no MaxTokens): Pi's baseline default remains untouched, no stale 333.
	clearTemp := 0.7
	clearRes := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			TurnAPI:        APIOpenAICompletions,
			ProviderParams: &ProviderParams{Temperature: &clearTemp},
		},
		Payload: map[string]any{
			"model":                 "qa-model",
			"max_completion_tokens": 4096,
			"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
		},
	})
	if clearRes.Aborted {
		t.Fatalf("cleared preset unexpectedly aborted")
	}
	if clearRes.Payload["max_completion_tokens"] != float64(4096) {
		t.Fatalf("cleared preset altered Pi default max_completion_tokens=%v", clearRes.Payload["max_completion_tokens"])
	}
	if _, exists := clearRes.Payload["max_tokens"]; exists {
		t.Fatalf("cleared preset leaked max_tokens=%v", clearRes.Payload["max_tokens"])
	}
}

// TestP3FinalOutputLimitWindowThinkingBudgetPriority verifies the unified
// post-clamping validation across model hard cap, window default cap, explicit
// preset max_tokens, native thinking budget, and /budget enforcement.
func TestP3FinalOutputLimitWindowThinkingBudgetPriority(t *testing.T) {
	var (
		mu   sync.Mutex
		hits int
	)
	strictUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if th, ok := body["thinking"].(map[string]any); ok && th["type"] != "disabled" {
			budget, _ := th["budget_tokens"].(float64)
			maxTok, _ := body["max_tokens"].(float64)
			if budget > 0 && maxTok <= budget {
				http.Error(w, "fixture max_tokens must exceed thinking.budget_tokens", http.StatusBadRequest)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_ok"}`))
	}))
	defer strictUpstream.Close()

	resetHits := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := hits
		hits = 0
		return n
	}

	anthropicPayload := func(withThinking bool) map[string]any {
		p := map[string]any{
			"model":      "claude-sonnet-4-5",
			"max_tokens": 64000,
			"messages":   []any{map[string]any{"role": "user", "content": "hello"}},
		}
		if withThinking {
			p["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 8192}
		}
		return p
	}

	// 1. Window 32768, NO preset, thinking=medium (budget_tokens=8192):
	// defaultReplyLimit clamps 64000 -> floor(32768/4)=8192; post-clamping check
	// catches 8192 <= 8192 and aborts locally with 0 upstream hits and actionable error.
	res1 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        1,
			window:            32768,
			DefaultReplyLimit: 32768,
			TurnAPI:           APIAnthropicMessages,
			ModelMaxTokens:    64000,
			ProviderParams:    &ProviderParams{Temperature: p3Float(0.7)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if !res1.Aborted || resetHits() != 0 {
		t.Fatalf("case 1 (window=32768, no preset, thinking=8192): expected local abort & 0 upstream hits, aborted=%v status=%d", res1.Aborted, res1.UpstreamStatus)
	}
	if res1.OverBudget {
		t.Fatalf("case 1 must not be misclassified as overBudget/context_length_exceeded")
	}
	if res1.PreSendErr == nil || !strings.Contains(res1.PreSendErr.Error(), "32768") || !strings.Contains(res1.PreSendErr.Error(), "8192") {
		t.Fatalf("case 1 expected actionable conflict error mentioning 32768 and 8192, got %v", res1.PreSendErr)
	}

	// 2. Window 32768, preset max_tokens=4096, thinking=medium (8192):
	// must reject locally with preset conflict (NOT context_length_exceeded) and 0 upstream hits.
	res2 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     2,
			window:         32768,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 64000,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(4096)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if !res2.Aborted || resetHits() != 0 {
		t.Fatalf("case 2 (window=32768, preset=4096, thinking=8192): expected local abort & 0 upstream hits")
	}
	if res2.OverBudget {
		t.Fatalf("case 2 must not be misclassified as overBudget/context_length_exceeded")
	}
	if res2.PreSendErr == nil || !strings.Contains(res2.PreSendErr.Error(), "4096") || !strings.Contains(res2.PreSendErr.Error(), "8192") {
		t.Fatalf("case 2 expected preset conflict error mentioning 4096 and 8192, got %v", res2.PreSendErr)
	}

	// 3. Window 131072, preset max_tokens=4096, thinking=medium (8192):
	// must NEVER silently expand 4096 to 64000; must reject locally with 0 upstream hits.
	res3 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     3,
			window:         131072,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 64000,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(4096)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if !res3.Aborted || resetHits() != 0 {
		t.Fatalf("case 3 (window=131072, preset=4096, thinking=8192): expected local abort & 0 upstream hits, payload=%v", res3.Payload)
	}
	if res3.PreSendErr == nil || !strings.Contains(res3.PreSendErr.Error(), "4096") || !strings.Contains(res3.PreSendErr.Error(), "8192") {
		t.Fatalf("case 3 expected preset conflict error mentioning 4096 and 8192, got %v", res3.PreSendErr)
	}

	// 4. Window 32768, preset max_tokens=12000, thinking=medium (8192):
	// compatible -> sends 12000/8192 and strict upstream returns 200.
	res4 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     4,
			window:         32768,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 64000,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(12000)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if res4.Aborted || res4.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case 4 (window=32768, preset=12000, thinking=8192): expected 200, aborted=%v status=%d err=%v", res4.Aborted, res4.UpstreamStatus, res4.PreSendErr)
	}
	if res4.Payload["max_tokens"] != float64(12000) {
		t.Fatalf("case 4 max_tokens=%v want 12000", res4.Payload["max_tokens"])
	}

	// 5. Window 32768, preset max_tokens=4096, thinking OFF:
	// compatible -> sends 4096 and strict upstream returns 200.
	res5 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     5,
			window:         32768,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 64000,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(4096)},
		},
		Payload:      anthropicPayload(false),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if res5.Aborted || res5.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case 5 (window=32768, preset=4096, thinking=off): expected 200, aborted=%v status=%d err=%v", res5.Aborted, res5.UpstreamStatus, res5.PreSendErr)
	}
	if res5.Payload["max_tokens"] != float64(4096) {
		t.Fatalf("case 5 max_tokens=%v want 4096", res5.Payload["max_tokens"])
	}

	// 6. Model hard cap 4096 + preset max_tokens=12000 + thinking=8192:
	// model hard cap clamps 12000 -> 4096, then post-clamping check catches 4096 <= 8192.
	res6 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     6,
			window:         131072,
			TurnAPI:        APIAnthropicMessages,
			ModelMaxTokens: 4096,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(12000)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if !res6.Aborted || resetHits() != 0 {
		t.Fatalf("case 6 (modelCap=4096, preset=12000, thinking=8192): expected local abort & 0 hits")
	}
	if res6.PreSendErr == nil || !strings.Contains(res6.PreSendErr.Error(), "模型硬上限") || !strings.Contains(res6.PreSendErr.Error(), "4096") {
		t.Fatalf("case 6 expected model_cap conflict error, got %v", res6.PreSendErr)
	}

	// 7. Window 131072, NO preset, thinking=8192:
	// 64000 < 131072 (no window/4 clamp), 64000 > 8192 -> sends 64000/8192 and returns 200.
	res7 := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        7,
			window:            131072,
			DefaultReplyLimit: 131072,
			TurnAPI:           APIAnthropicMessages,
			ModelMaxTokens:    64000,
			ProviderParams:    &ProviderParams{Temperature: p3Float(0.7)},
		},
		Payload:      anthropicPayload(true),
		UpstreamURL:  strictUpstream.URL,
		UpstreamPath: "/v1/messages",
	})
	if res7.Aborted || res7.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case 7 (window=131072, no preset, thinking=8192): expected 200, aborted=%v status=%d err=%v", res7.Aborted, res7.UpstreamStatus, res7.PreSendErr)
	}
	if res7.Payload["max_tokens"] != float64(64000) {
		t.Fatalf("case 7 max_tokens=%v want 64000", res7.Payload["max_tokens"])
	}
}

func TestP2DefaultReplyClampedByAvailableWindowPreservingExplicitAndOverflow(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}

	var mu sync.Mutex
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	resetHits := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := hits
		hits = 0
		return n
	}

	toolDef := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "recall_history",
			"description": "Recall history",
			"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}}

	// A. Moonshot kimi-k2.6 / Mistral mistral-medium-2508 shape:
	// window=262144, modelMaxTokens=262144, NO preset, Pi default max_tokens=256719 (< 262144) with tools.
	// Must clamp default output to fit actual available window (NOT fail context_length_exceeded).
	resA := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        101,
			window:            262144,
			DefaultReplyLimit: 262144,
			TurnAPI:           APIOpenAICompletions,
			ModelMaxTokens:    262144,
		},
		Payload: map[string]any{
			"model":      "kimi-k2.6",
			"max_tokens": 256719,
			"messages":   []any{map[string]any{"role": "user", "content": strings.Repeat("hello ", 1500)}},
			"tools":      toolDef,
		},
		UpstreamURL:  upstream.URL,
		UpstreamPath: "/v1/chat/completions",
	})
	if resA.Aborted || resA.OverBudget || resA.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case A (kimi-k2.6 default 256719 in 262144 window): expected 200 OK, aborted=%v overBudget=%v status=%d err=%v",
			resA.Aborted, resA.OverBudget, resA.UpstreamStatus, resA.PreSendErr)
	}
	if mt, ok := resA.Payload["max_tokens"].(float64); !ok || mt <= 0 || mt >= 256719 {
		t.Fatalf("case A expected max_tokens clamped below 256719 to fit window, got %v", resA.Payload["max_tokens"])
	}

	// B. Custom model window=262144, maxOutput=260000, NO preset, short message "Hi!".
	resB := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        102,
			window:            262144,
			DefaultReplyLimit: 262144,
			TurnAPI:           APIOpenAICompletions,
			ModelMaxTokens:    260000,
		},
		Payload: map[string]any{
			"model":      "custom-260k",
			"max_tokens": 260000,
			"messages":   []any{map[string]any{"role": "user", "content": "Hi!"}},
			"tools":      toolDef,
		},
		UpstreamURL:  upstream.URL,
		UpstreamPath: "/v1/chat/completions",
	})
	if resB.Aborted || resB.OverBudget || resB.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case B (custom maxOutput=260000 in 262144 window): expected 200 OK, aborted=%v overBudget=%v status=%d",
			resB.Aborted, resB.OverBudget, resB.UpstreamStatus)
	}

	// C. Continuation packet with larger input (e.g. tool result) also clamps default reply to available window.
	resC := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        103,
			window:            262144,
			DefaultReplyLimit: 262144,
			TurnAPI:           APIMistralConversations,
			ModelMaxTokens:    262144,
		},
		Payload: map[string]any{
			"model":     "mistral-medium-2508",
			"maxTokens": 256492,
			"messages": []any{
				map[string]any{"role": "user", "content": "Hi!"},
				map[string]any{"role": "tool", "content": strings.Repeat("recalled archive line ", 2000)},
			},
			"tools": toolDef,
		},
		UpstreamURL:  upstream.URL,
		UpstreamPath: "/v1/chat/completions",
	})
	if resC.Aborted || resC.OverBudget || resC.UpstreamStatus != http.StatusOK || resetHits() != 1 {
		t.Fatalf("case C (mistral continuation default 256492): expected 200 OK, aborted=%v overBudget=%v status=%d",
			resC.Aborted, resC.OverBudget, resC.UpstreamStatus)
	}

	// D. Explicit user preset max_tokens=260000 on 262144 window MUST NOT be silently shrunk -> overBudget & 0 hits.
	resD := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:         true,
			BudgetTurn:     104,
			window:         262144,
			TurnAPI:        APIOpenAICompletions,
			ModelMaxTokens: 262144,
			ProviderParams: &ProviderParams{MaxTokens: p3Int(260000)},
		},
		Payload: map[string]any{
			"model":      "custom-260k",
			"max_tokens": 262144,
			"messages":   []any{map[string]any{"role": "user", "content": "Hi!"}},
			"tools":      toolDef,
		},
		UpstreamURL:  upstream.URL,
		UpstreamPath: "/v1/chat/completions",
	})
	if !resD.Aborted || !resD.OverBudget || resetHits() != 0 {
		t.Fatalf("case D (explicit preset 260000 in 262144 window): expected overBudget & 0 hits, aborted=%v overBudget=%v",
			resD.Aborted, resD.OverBudget)
	}

	// E. Genuine over-window input (20KB prompt in 4096 window) with no preset MUST still reject with overBudget & 0 hits.
	resE := runBridgeBeforeProviderRequest(t, bridgeRunInput{
		TurnCtx: TurnContext{
			Active:            true,
			BudgetTurn:        105,
			window:            4096,
			DefaultReplyLimit: 4096,
			TurnAPI:           APIOpenAICompletions,
			ModelMaxTokens:    512,
		},
		Payload: map[string]any{
			"model":      "small-win",
			"max_tokens": 512,
			"messages":   []any{map[string]any{"role": "user", "content": strings.Repeat(" 195 692 847 935", 1450)}},
			"tools":      toolDef,
		},
		UpstreamURL:  upstream.URL,
		UpstreamPath: "/v1/chat/completions",
	})
	if !resE.Aborted || !resE.OverBudget || resetHits() != 0 {
		t.Fatalf("case E (genuine over-window input): expected overBudget & 0 hits, aborted=%v overBudget=%v",
			resE.Aborted, resE.OverBudget)
	}

	// F. Exact reviewer matrix on window=262144 with short message "Hi!" and no preset:
	// maxOutput in {512, 131072, 235929, 260000, 262144} MUST all succeed (200 OK, 1 hit).
	// Values already fitting the available window (512, 131072, 235929) stay exact;
	// values crowding out input+tools+margin (260000, 262144) clamp to fit the available window.
	for i, tc := range []struct {
		maxOutput   int
		expectExact bool
	}{
		{512, true},
		{131072, true},
		{235929, true},
		{260000, false},
		{262144, false},
	} {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:            true,
				BudgetTurn:        uint64(200 + i),
				window:            262144,
				DefaultReplyLimit: 262144,
				TurnAPI:           APIOpenAICompletions,
				ModelMaxTokens:    tc.maxOutput,
			},
			Payload: map[string]any{
				"model":      fmt.Sprintf("custom-%d", tc.maxOutput),
				"max_tokens": tc.maxOutput,
				"messages":   []any{map[string]any{"role": "user", "content": "Hi!"}},
				"tools":      toolDef,
			},
			UpstreamURL:  upstream.URL,
			UpstreamPath: "/v1/chat/completions",
		})
		if res.Aborted || res.OverBudget || res.UpstreamStatus != http.StatusOK || resetHits() != 1 {
			t.Fatalf("case F (window=262144, maxOutput=%d, no preset): expected 200 OK & 1 hit, aborted=%v overBudget=%v status=%d err=%v",
				tc.maxOutput, res.Aborted, res.OverBudget, res.UpstreamStatus, res.PreSendErr)
		}
		gotMT, ok := res.Payload["max_tokens"].(float64)
		if !ok || gotMT <= 0 {
			t.Fatalf("case F (maxOutput=%d): missing/invalid max_tokens=%v", tc.maxOutput, res.Payload["max_tokens"])
		}
		if tc.expectExact && int(gotMT) != tc.maxOutput {
			t.Fatalf("case F (maxOutput=%d): got max_tokens=%v, want exact %d", tc.maxOutput, gotMT, tc.maxOutput)
		}
		if !tc.expectExact && int(gotMT) >= tc.maxOutput {
			t.Fatalf("case F (maxOutput=%d): expected max_tokens clamped below %d, got %v", tc.maxOutput, tc.maxOutput, gotMT)
		}
	}

	// G. Explicit preset max_tokens=2048 on window=262144 with maxOutput=260000 and 262144:
	// Both MUST pass with exact max_tokens=2048.
	for i, maxOut := range []int{260000, 262144} {
		res := runBridgeBeforeProviderRequest(t, bridgeRunInput{
			TurnCtx: TurnContext{
				Active:         true,
				BudgetTurn:     uint64(220 + i),
				window:         262144,
				TurnAPI:        APIOpenAICompletions,
				ModelMaxTokens: maxOut,
				ProviderParams: &ProviderParams{MaxTokens: p3Int(2048)},
			},
			Payload: map[string]any{
				"model":      fmt.Sprintf("custom-%d", maxOut),
				"max_tokens": maxOut,
				"messages":   []any{map[string]any{"role": "user", "content": "Hi!"}},
				"tools":      toolDef,
			},
			UpstreamURL:  upstream.URL,
			UpstreamPath: "/v1/chat/completions",
		})
		if res.Aborted || res.OverBudget || res.UpstreamStatus != http.StatusOK || resetHits() != 1 {
			t.Fatalf("case G (window=262144, maxOutput=%d, preset=2048): expected 200 OK & 1 hit, aborted=%v overBudget=%v status=%d",
				maxOut, res.Aborted, res.OverBudget, res.UpstreamStatus)
		}
		if gotMT, ok := res.Payload["max_tokens"].(float64); !ok || int(gotMT) != 2048 {
			t.Fatalf("case G (maxOutput=%d, preset=2048): got max_tokens=%v, want 2048", maxOut, res.Payload["max_tokens"])
		}
	}
}
