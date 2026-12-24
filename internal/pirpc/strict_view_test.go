package pirpc

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func assertNoPiProcess(t *testing.T, cli *Client) {
	t.Helper()
	cli.procMu.Lock()
	defer cli.procMu.Unlock()
	if cli.cmd != nil || cli.stdin != nil {
		t.Fatalf("strict view rejection must not spawn Pi")
	}
}

func TestStrictViewRejectsNonIsolatedSource(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-pi")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvPiRuntimeDir, "")
	t.Setenv(EnvPiBin, bin)
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_, runErr := cli.RunTurn(context.Background(), TurnRequest{
		StrictView: true, ViewID: "view-1", UserMessage: "hi",
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "严格视角") {
		t.Fatalf("non-isolated strict view must fail closed, got %v", runErr)
	}
	assertNoPiProcess(t, cli)
}

func TestStrictViewRejectsEmptyViewID(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	t.Setenv(EnvPiRuntimeDir, rt.root)
	t.Setenv(EnvPiBin, "")
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	for _, id := range []string{"", "   "} {
		_, runErr := cli.RunTurn(context.Background(), TurnRequest{
			StrictView: true, ViewID: id, UserMessage: "hi",
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "严格视角") {
			t.Fatalf("empty view id %q must fail closed, got %v", id, runErr)
		}
	}
	assertNoPiProcess(t, cli)
}

func TestStrictViewRejectsExtensionsOrMCPResources(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		files    map[string]string
	}{
		{
			name:     "extension",
			manifest: `{"extensions":["ext.ts"]}`,
			files:    map[string]string{"ext.ts": "export default function () {}\n"},
		},
		{
			name:     "mcp",
			manifest: `{"mcpConfig":"mcp.json"}`,
			files:    map[string]string{"mcp.json": `{"mcpServers":{"calc":{"command":"node"}}}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := writeSyntheticRuntime(t)
			t.Setenv(EnvPiRuntimeDir, rt.root)
			t.Setenv(EnvPiBin, "")
			dataDir := t.TempDir()
			agentDir := filepath.Join(dataDir, "pi")
			if err := os.MkdirAll(agentDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for rel, content := range tc.files {
				if err := os.WriteFile(filepath.Join(agentDir, rel), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			cli, err := NewClient(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			_, runErr := cli.RunTurn(context.Background(), TurnRequest{
				StrictView: true, ViewID: "view-1", UserMessage: "hi",
			})
			if runErr == nil || !strings.Contains(runErr.Error(), "严格视角") {
				t.Fatalf("%s strict view must fail closed, got %v", tc.name, runErr)
			}
			assertNoPiProcess(t, cli)
		})
	}
}

func TestStrictViewActiveTurnForcesMinimalContext(t *testing.T) {
	req := TurnRequest{
		StrictView:       true,
		ViewID:           "view-7",
		SystemPrompt:     "SYS",
		HistoryMessages:  []HistoryMsg{{Role: "user", Content: "h"}},
		TailContext:      "TAIL",
		HasCardLore:      true,
		HasMVU:           true,
		HasRecall:        true,
		HasPresetTools:   true,
		SingleBatchInput: 0,
		ResourceApproval: &ResourceApproval{},
		Handlers:         ToolHandlers{OnCardLore: func(string) (string, error) { return "x", nil }},
	}
	tc, approval, tools := buildActiveTurn(req, true, nil, 9)
	if !tc.StrictView || tc.ViewID != "view-7" {
		t.Fatalf("strict view not recorded: %+v", tc)
	}
	if tc.HasCardLore || tc.HasMVU || tc.HasRecall || tc.HasPresetTools {
		t.Fatalf("strict view kept host flags: %+v", tc)
	}
	if approval != nil {
		t.Fatalf("strict view kept resource approval")
	}
	if tools.OnCardLore != nil || tools.OnUpdateVars != nil || tools.OnRecallHistory != nil || tools.OnPresetTool != nil || tools.OnMemoryStore != nil {
		t.Fatalf("strict view kept tool handlers")
	}
	plain, plainApproval, plainTools := buildActiveTurn(TurnRequest{
		HasCardLore: true, HasPresetTools: true,
		ResourceApproval: &ResourceApproval{},
		Handlers:         ToolHandlers{OnCardLore: func(string) (string, error) { return "x", nil }},
	}, true, nil, 9)
	if plain.StrictView || !plain.HasCardLore || !plain.HasPresetTools || plainApproval == nil || plainTools.OnCardLore == nil {
		t.Fatalf("non-strict turn changed: %+v", plain)
	}
}

func TestStrictViewToolApprovalRouteRejects(t *testing.T) {
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.turnMu.Lock()
	c.activeTurn = TurnContext{Active: true, StrictView: true, ViewID: "view-1"}
	c.turnMu.Unlock()
	req, err := http.NewRequest(http.MethodPost, c.bridgeURL+"/tool/approval", strings.NewReader(`{"toolName":"bash","toolCallId":"call-1","input":{}}`))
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
	var out struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reason"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Allowed || !strings.Contains(out.Reason, "严格视角") {
		t.Fatalf("strict view tool approval must reject: %+v", out)
	}
}

func requireNode(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not available: %v", err)
	}
	return p
}

func strictViewNodeHarnessA() string {
	return `import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";

const bridgePath = process.argv[2];
const state = { ctx: null, fail: false, calls: [] };

globalThis.fetch = async (url, opts) => {
  state.calls.push(String(url));
  if (state.fail) throw new Error("bridge unreachable");
  const body = String(url).endsWith("/turn-context") ? state.ctx : { allow: true, allowed: true };
  if (body === null) {
    return { ok: false, status: 500, text: async () => "down", json: async () => ({}) };
  }
  return { ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) };
};

const handlers = {};
let activeTools = ["bash", "skill_read", "card_lore", "preset_tool"];
const registered = [];
const pi = {
  registerTool(def) { registered.push(def); },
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

function chatPayload() {
  return { messages: [{ role: "user", content: "hi" }], tools: [{ type: "function", function: { name: "bash" } }] };
}
function responsesPayload() {
  return { input: [{ role: "user", content: "hi" }], tools: [{ type: "function", name: "bash" }] };
}
function geminiPayload() {
  return {
    contents: [{ role: "user", parts: [{ text: "hi" }] }],
    tools: [{ functionDeclarations: [{ name: "bash" }] }],
    toolConfig: { functionCallingConfig: { mode: "ANY" } },
    config: { tools: [{ functionDeclarations: [{ name: "bash" }] }] },
  };
}
const baseStrict = {
  active: true, strictView: true, viewId: "view-1", systemPrompt: "STRICT SYSTEM",
  historyMessages: [{ role: "user", content: "history-1" }], tailContext: "TAIL",
  hasCardLore: true, hasMVU: true, hasRecall: true, hasPresetTools: true,
};
const skillEvent = () => ({ systemPromptOptions: { skills: [{ name: "s", filePath: "/tmp/skill" }] } });

// 1. strictView: tools off, prompt overridden, tool_call blocked.
state.ctx = baseStrict;
const startResult = await on("before_agent_start")(skillEvent());
assert.deepEqual(activeTools, []);
assert.equal(startResult?.systemPrompt, "STRICT SYSTEM");
const blocked = await on("tool_call")({ toolName: "bash", toolCallId: "t1", input: {} });
assert.equal(blocked?.block, true);
assert.equal(blocked?.terminate, true);
assert.equal(blocked?.reason, "严格视角模式禁用所有工具");
`
}

func strictViewNodeHarnessB() string {
	return `
// 2. context keeps only the turn's user message + tail, prepends host history.
const ctxResult = await on("context")({
  messages: [
    { role: "system", content: "injected system" },
    { role: "user", content: "real prompt" },
    { role: "assistant", content: "injected assistant" },
    { role: "user", content: "injected user" },
  ],
});
assert.deepEqual(ctxResult, {
  messages: [
    { role: "user", content: "history-1" },
    { role: "user", content: "real prompt\n\nTAIL" },
  ],
});
const emptyResult = await on("context")({ messages: [{ role: "system", content: "only system" }] });
assert.deepEqual(emptyResult, { messages: [] });

// 3. before_provider_request clears payload.tools for all provider shapes.
for (const [label, makePayload] of [["chat", chatPayload], ["responses", responsesPayload], ["gemini", geminiPayload]]) {
  const payload = makePayload();
  const box = abortCtx();
  await on("before_provider_request")({ payload }, box.ctx);
  assert.equal(box.aborted, false, label + " aborted");
  assert.equal(payload.tools, undefined, label + " tools remain");
  assert.equal(payload.toolConfig, undefined, label + " toolConfig remains");
  if (payload.config) assert.equal(payload.config.tools, undefined, label + " config.tools remains");
}

// 4. strictView without viewId aborts before provider request.
state.ctx = { ...baseStrict, viewId: "  " };
await on("before_agent_start")(skillEvent());
{
  const payload = chatPayload();
  const box = abortCtx();
  await on("before_provider_request")({ payload }, box.ctx);
  assert.equal(box.aborted, true);
  assert.ok(payload.tools, "empty viewId payload should abort before clearing");
}

// 5. turn-context failure or inactive context must abort before provider request.
for (const mode of ["inactive", "reject", "http500"]) {
  state.fail = false;
  state.ctx = mode === "inactive" ? { active: false, systemPrompt: "" } : baseStrict;
  if (mode === "reject") state.fail = true;
  if (mode === "http500") state.ctx = null;
  await on("before_agent_start")(skillEvent());
  const box = abortCtx();
  const payload = chatPayload();
  await on("before_provider_request")({ payload }, box.ctx);
  assert.equal(box.aborted, true, mode + " must abort");
}
state.fail = false;

// 6. a later healthy turn resets turnContextFailed.
state.ctx = { active: true, strictView: false, systemPrompt: "NORMAL", hasPresetTools: true, historyMessages: [], tailContext: "" };
const normalStart = await on("before_agent_start")(skillEvent());
assert.equal(normalStart?.systemPrompt?.startsWith("NORMAL"), true);
{
  const box = abortCtx();
  const payload = chatPayload();
  await on("before_provider_request")({ payload }, box.ctx);
  assert.equal(box.aborted, false, "healthy turn must not stay failed");
}

console.log("STRICT_VIEW_NODE_OK");
`
}

func TestBridgeExtensionStrictViewAndFailClosed(t *testing.T) {
	node := requireNode(t)
	dir := t.TempDir()
	bridgePath := filepath.Join(dir, "bridge.ts")
	if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o644); err != nil {
		t.Fatal(err)
	}
	harnessPath := filepath.Join(dir, "harness.mjs")
	harness := strictViewNodeHarnessA() + strictViewNodeHarnessB()
	if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, harnessPath, bridgePath)
	cmd.Env = append(os.Environ(), "PI_TAVERN_BRIDGE_URL=http://127.0.0.1:9", "PI_TAVERN_BRIDGE_TOKEN=test")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "STRICT_VIEW_NODE_OK") {
		t.Fatalf("bridge harness failed: %v\n%s", err, out)
	}
}
