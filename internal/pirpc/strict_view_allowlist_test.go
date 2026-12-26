package pirpc

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

func TestStrictViewBuildActiveTurnAllowlistFiltersHandlers(t *testing.T) {
	req := TurnRequest{
		StrictView:         true,
		ViewID:             "view-allow-1",
		StrictAllowedTools: []string{"card_lore", "update_vars", "memory_store", "preset_tool", "recall_history", "bash"},
		HasCardLore:        true,
		HasMVU:             true,
		HasRecall:          true,
		HasPresetTools:     true,
		ResourceApproval:   &ResourceApproval{},
		Handlers: ToolHandlers{
			OnCardLore:      func(string) (string, error) { return "lore", nil },
			OnUpdateVars:    func(map[string]any) (string, error) { return "vars", nil },
			OnRecallHistory: func(int, int, string) (string, error) { return "recall", nil },
			OnMemoryStore:   func(string, string, string, string, int64) (string, error) { return "mem", nil },
			OnPresetTool:    func(string, map[string]any) (string, error) { return "preset", nil },
		},
	}
	tc, approval, tools := buildActiveTurn(req, true, nil, 1)
	if !tc.StrictView || tc.ViewID != "view-allow-1" {
		t.Fatalf("strict turn metadata lost: %+v", tc)
	}
	if approval == nil {
		t.Fatal("opt-in strict retrieval must preserve ResourceApproval for revocation checks")
	}
	if len(tc.StrictAllowedTools) != 3 {
		t.Fatalf("expected 3 eligible tools, got %v", tc.StrictAllowedTools)
	}
	if tools.OnCardLore == nil || tools.OnRecallHistory == nil || tools.OnMemoryStore == nil {
		t.Fatal("expected allowlisted read-only handlers to remain bound")
	}
	if tools.OnUpdateVars != nil || tools.OnUpdateVarsCall != nil || tools.OnPresetTool != nil || tools.OnPresetToolCall != nil {
		t.Fatal("mutating/preset handlers must be stripped in strict view")
	}
	// Default strict view (no StrictAllowedTools) must keep tools and approval disabled.
	defaultReq := req
	defaultReq.StrictAllowedTools = nil
	defaultTC, defaultApproval, defaultTools := buildActiveTurn(defaultReq, true, nil, 2)
	if len(defaultTC.StrictAllowedTools) != 0 || defaultApproval != nil || defaultTools.OnCardLore != nil {
		t.Fatalf("default strict view must keep tools disabled: tc=%+v approval=%v tools=%+v", defaultTC, defaultApproval, defaultTools)
	}
}

func TestStrictViewApprovalAndVerifyRoutes(t *testing.T) {
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	anchorErr := error(nil)
	c.turnMu.Lock()
	c.activeTurn = TurnContext{
		Active:             true,
		StrictView:         true,
		ViewID:             "view-99",
		StrictAllowedTools: toolcontract.StrictViewToolNames(),
	}
	c.streamCB = StreamCallbacks{
		OnBeforeRequest: func() error { return anchorErr },
		OnBeforeTool: func(callID, name string, args map[string]any) error {
			return anchorErr
		},
	}
	c.turnMu.Unlock()

	post := func(path, body string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, c.bridgeURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Allowlisted read-only tools pass.
	if out := post("/tool/approval", `{"toolName":"card_lore","toolCallId":"c1","viewId":"view-99","input":{"query":"规则"}}`); out["allowed"] != true {
		t.Fatalf("expected card_lore allowed, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"memory_store","toolCallId":"c2","viewId":"view-99","input":{"action":"search","query":"规则"}}`); out["allowed"] != true {
		t.Fatalf("expected memory_store search allowed, got %+v", out)
	}
	// Mutating memory_store, update_vars, and mismatched viewId are rejected.
	if out := post("/tool/approval", `{"toolName":"memory_store","toolCallId":"c3","viewId":"view-99","input":{"action":"save","content":"x"}}`); out["allowed"] == true {
		t.Fatalf("expected memory_store save rejected, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"update_vars","toolCallId":"c4","viewId":"view-99","input":{"patch":{}}}`); out["allowed"] == true {
		t.Fatalf("expected update_vars rejected, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"card_lore","toolCallId":"c5","viewId":"stale-view","input":{"query":"规则"}}`); out["allowed"] == true {
		t.Fatalf("expected stale viewId rejected, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"card_lore","toolCallId":"c5b","viewId":"","input":{"query":"规则"}}`); out["allowed"] == true {
		t.Fatalf("expected empty viewId rejected, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"workspace_read","toolCallId":"c5c","viewId":"view-99","input":{"path":"a.md"}}`); out["allowed"] == true {
		t.Fatalf("expected workspace_read rejected, got %+v", out)
	}
	// /strict-verify passes when anchor matches, fails on stale viewId or anchor change.
	if out := post("/strict-verify", `{"viewId":"view-99"}`); out["allow"] != true {
		t.Fatalf("expected strict-verify allow=true, got %+v", out)
	}
	if out := post("/strict-verify", `{"viewId":"wrong"}`); out["allow"] == true {
		t.Fatalf("expected strict-verify reject mismatched viewId, got %+v", out)
	}
	anchorErr = errors.New("anchor changed")
	if out := post("/strict-verify", `{"viewId":"view-99"}`); out["allow"] == true {
		t.Fatalf("expected strict-verify reject when anchor changed, got %+v", out)
	}
	if out := post("/tool/approval", `{"toolName":"card_lore","toolCallId":"c6","viewId":"view-99","input":{"query":"规则"}}`); out["allowed"] == true {
		t.Fatalf("expected tool approval reject when anchor changed, got %+v", out)
	}
	// When StrictAllowedTools is empty (default strict view), direct tool routes also fail closed.
	anchorErr = nil
	c.turnMu.Lock()
	c.activeTurn.StrictAllowedTools = nil
	c.turnMu.Unlock()
	if out := post("/tool/card_lore", `{"callId":"c7","query":"规则"}`); out["isError"] != true {
		t.Fatalf("expected direct /tool/card_lore to fail closed when strict tools disabled, got %+v", out)
	}
	if out := post("/tool/recall_history", `{"callId":"c8","query":""}`); out["isError"] != true {
		t.Fatalf("expected direct /tool/recall_history to fail closed when strict tools disabled, got %+v", out)
	}
	if out := post("/tool/memory_store", `{"callId":"c9","action":"search","query":"规则"}`); out["isError"] != true {
		t.Fatalf("expected direct /tool/memory_store to fail closed when strict tools disabled, got %+v", out)
	}
}

func TestBridgeExtensionStrictViewAllowlistAndMultiStepContext(t *testing.T) {
	node := requireNode(t)
	dir := t.TempDir()
	bridgePath := filepath.Join(dir, "bridge.ts")
	if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o644); err != nil {
		t.Fatal(err)
	}
	harnessPath := filepath.Join(dir, "harness_allowlist.mjs")
	harness := `import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";

const bridgePath = process.argv[2];
const state = {
  ctx: {
    active: true,
    strictView: true,
    viewId: "view-42",
    systemPrompt: "STRICT SYSTEM",
    historyMessages: [{ role: "user", content: "pre-turn-secret" }],
    tailContext: "WORLD_VIEW_BLOCK",
    strictAllowedTools: ["card_lore", "recall_history", "memory_store"],
  },
  verifyAllow: true,
  approvalCalls: [],
};

globalThis.fetch = async (url, opts) => {
  const u = String(url);
  if (u.endsWith("/turn-context")) {
    return { ok: true, status: 200, json: async () => state.ctx, text: async () => JSON.stringify(state.ctx) };
  }
  if (u.endsWith("/strict-verify")) {
    const body = { allow: state.verifyAllow };
    return { ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) };
  }
  if (u.endsWith("/tool/approval")) {
    const req = JSON.parse(opts?.body || "{}");
    state.approvalCalls.push(req);
    const body = { allowed: req.toolName === "card_lore" && req.viewId === "view-42" };
    return { ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) };
  }
  return { ok: true, status: 200, json: async () => ({}), text: async () => "{}" };
};

const handlers = {};
let activeTools = ["bash", "skill_read", "card_lore", "update_vars", "preset_tool"];
const pi = {
  registerTool() {},
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return activeTools.slice(); },
  setActiveTools(next) { activeTools = next.slice(); },
};

const mod = await import(pathToFileURL(bridgePath).href);
mod.default(pi);
const on = (name) => handlers[name][0];
const abortCtx = () => {
  const box = { aborted: false };
  box.ctx = { abort() { box.aborted = true; } };
  return box;
};

// 1. before_agent_start activates only strictAllowedTools and clears skills.
await on("before_agent_start")({ systemPromptOptions: { skills: [{ name: "s", filePath: "/tmp/s" }] } });
assert.deepEqual(activeTools, ["card_lore", "recall_history", "memory_store"]);

// 2. tool_call blocks disallowed tools and routes allowed tools to /tool/approval with viewId.
const blocked = await on("tool_call")({ toolName: "update_vars", toolCallId: "t1", input: {} });
assert.equal(blocked?.block, true);
assert.equal(blocked?.terminate, true);
const allowedRes = await on("tool_call")({ toolName: "card_lore", toolCallId: "t2", input: { query: "规则" } });
assert.equal(allowedRes, undefined);
assert.equal(state.approvalCalls.length, 1);
assert.equal(state.approvalCalls[0].viewId, "view-42");

// 3. before_provider_request filters tools across Chat, Responses, and Gemini shapes and restricts memory_store to search.
const chatPayload = {
  messages: [{ role: "user", content: "hi" }],
  tools: [
    { type: "function", function: { name: "card_lore", parameters: {} } },
    { type: "function", function: { name: "update_vars", parameters: {} } },
    { type: "function", function: { name: "memory_store", parameters: { properties: { action: { enum: ["save", "search", "forget"] } } } } },
  ],
};
{
  const box = abortCtx();
  await on("before_provider_request")({ payload: chatPayload }, box.ctx);
  assert.equal(box.aborted, false);
  assert.deepEqual(chatPayload.tools.map((t) => t.function.name), ["card_lore", "memory_store"]);
  assert.deepEqual(chatPayload.tools[1].function.parameters.properties.action.enum, ["search"]);
}

const responsesPayload = {
  input: [{ role: "user", content: "hi" }],
  tools: [
    { type: "function", name: "recall_history", parameters: {} },
    { type: "function", name: "bash", parameters: {} },
  ],
};
{
  const box = abortCtx();
  await on("before_provider_request")({ payload: responsesPayload }, box.ctx);
  assert.equal(box.aborted, false);
  assert.deepEqual(responsesPayload.tools.map((t) => t.name), ["recall_history"]);
}

const geminiPayload = {
  contents: [{ role: "user", parts: [{ text: "hi" }] }],
  tools: [{ functionDeclarations: [{ name: "card_lore" }, { name: "update_vars" }, { name: "memory_store" }] }],
  config: { tools: [{ functionDeclarations: [{ name: "bash" }, { name: "recall_history" }] }] },
};
{
  const box = abortCtx();
  await on("before_provider_request")({ payload: geminiPayload }, box.ctx);
  assert.equal(box.aborted, false);
  assert.deepEqual(geminiPayload.tools[0].functionDeclarations.map((d) => d.name), ["card_lore", "memory_store"]);
  assert.deepEqual(geminiPayload.tools[0].functionDeclarations[1].parameters.properties.action.enum, ["search"]);
  assert.deepEqual(geminiPayload.config.tools[0].functionDeclarations.map((d) => d.name), ["recall_history"]);
}

// 4. /strict-verify failure aborts before provider request.
state.verifyAllow = false;
{
  const box = abortCtx();
  await on("before_provider_request")({ payload: chatPayload }, box.ctx);
  assert.equal(box.aborted, true);
}
state.verifyAllow = true;

// 5. context hook keeps turnUser + in-turn assistant tool calls + allowlisted toolResult, while excluding pre-turn history and nameless/disallowed toolResults.
const ctxRes = await on("context")({
  messages: [
    { role: "system", content: "pre-turn-system" },
    { role: "user", content: "current turn prompt" },
    { role: "assistant", content: [
      { type: "toolCall", id: "c1", name: "card_lore", arguments: { query: "规则" } },
      { type: "toolCall", id: "c2", name: "update_vars", arguments: { patch: {} } },
    ] },
    { role: "toolResult", toolCallId: "c1", toolName: "card_lore", content: [{ type: "text", text: "PUBLIC LORE" }] },
    { role: "toolResult", toolCallId: "c2", toolName: "update_vars", content: [{ type: "text", text: "SHOULD_DROP" }] },
    { role: "toolResult", toolCallId: "c3", content: [{ type: "text", text: "NAMELESS_SHOULD_DROP" }] },
    { role: "user", content: "injected extra user" },
  ],
});
assert.equal(ctxRes.messages.length, 3);
assert.equal(ctxRes.messages[0].content, "current turn prompt\n\nWORLD_VIEW_BLOCK");
assert.equal(ctxRes.messages[1].role, "assistant");
assert.equal(ctxRes.messages[1].content.length, 1);
assert.equal(ctxRes.messages[1].content[0].name, "card_lore");
assert.equal(ctxRes.messages[2].role, "toolResult");
assert.equal(ctxRes.messages[2].toolName, "card_lore");

// 6. Default strict view (empty strictAllowedTools) disables all tools across all hooks.
state.ctx.strictAllowedTools = [];
await on("before_agent_start")({ systemPromptOptions: { skills: [{ name: "s", filePath: "/tmp/s" }] } });
assert.deepEqual(activeTools, []);
const blockedDefault = await on("tool_call")({ toolName: "card_lore", toolCallId: "t_def", input: { query: "规则" } });
assert.equal(blockedDefault?.block, true);
assert.equal(blockedDefault?.terminate, true);
const defaultChatPayload = {
  messages: [{ role: "user", content: "hi" }],
  tools: [{ type: "function", function: { name: "card_lore", parameters: {} } }],
};
{
  const box = abortCtx();
  await on("before_provider_request")({ payload: defaultChatPayload }, box.ctx);
  assert.equal(box.aborted, false);
  assert.equal(defaultChatPayload.tools, undefined);
}
const defaultCtxRes = await on("context")({
  messages: [
    { role: "user", content: "current turn prompt" },
    { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "card_lore", arguments: {} }] },
    { role: "toolResult", toolCallId: "c1", toolName: "card_lore", content: [{ type: "text", text: "DROP" }] },
  ],
});
assert.equal(defaultCtxRes.messages.length, 1);

console.log("STRICT_VIEW_ALLOWLIST_NODE_OK");
`
	if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, harnessPath, bridgePath)
	cmd.Env = append(os.Environ(), "PI_TAVERN_BRIDGE_URL=http://127.0.0.1:9", "PI_TAVERN_BRIDGE_TOKEN=test")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "STRICT_VIEW_ALLOWLIST_NODE_OK") {
		t.Fatalf("allowlist bridge harness failed: %v\n%s", err, out)
	}
}
