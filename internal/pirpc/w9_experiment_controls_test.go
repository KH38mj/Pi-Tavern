package pirpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

func TestW9DisabledToolsBuildActiveTurnAndBridge(t *testing.T) {
	req := TurnRequest{
		SystemPrompt:   "SYS",
		HasCardLore:    true,
		HasMVU:         true,
		HasRecall:      true,
		HasPresetTools: true,
		DisabledTools:  toolcontract.RetrievalToolNames(),
		Handlers: ToolHandlers{
			OnCardLore:      func(string) (string, error) { return "lore", nil },
			OnUpdateVars:    func(map[string]any) (string, error) { return "vars", nil },
			OnRecallHistory: func(int, int, string) (string, error) { return "hist", nil },
			OnMemoryStore:   func(string, string, string, string, int64) (string, error) { return "mem", nil },
		},
	}
	tc, _, tools := buildActiveTurn(req, true, nil, 1)
	if tc.HasCardLore || tc.HasRecall {
		t.Fatalf("disabled retrieval tools must clear HasCardLore/HasRecall: %+v", tc)
	}
	if !tc.HasMVU {
		t.Fatalf("non-retrieval HasMVU must stay enabled")
	}
	if tools.OnCardLore != nil || tools.OnRecallHistory != nil || tools.OnMemoryStore != nil {
		t.Fatalf("disabled retrieval tool handlers must be stripped")
	}
	if tools.OnUpdateVars == nil {
		t.Fatalf("non-retrieval OnUpdateVars handler must remain intact")
	}

	// Verify real Node bridge extension filters disabledTools in before_agent_start,
	// tool_call, and before_provider_request without affecting normal turns.
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	tmpDir := t.TempDir()
	bridgePath := filepath.Join(tmpDir, "tavern-bridge.ts")
	if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0600); err != nil {
		t.Fatalf("write bridge: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/turn-context":
			_ = json.NewEncoder(w).Encode(tc)
		case "/budget":
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
		case "/tool/approval":
			_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	harness := `
import { pathToFileURL } from "node:url";
const bridgePath = process.env.BRIDGE_PATH;
const handlers = {};
let activeTools = ["card_lore", "update_vars", "memory_store", "recall_history", "workspace_list", "workspace_read", "workspace_search"];
const pi = {
  registerTool() {},
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return activeTools.slice(); },
  setActiveTools(next) { activeTools = next.slice(); },
};
const mod = await import(pathToFileURL(bridgePath).href);
mod.default(pi);
const on = (name) => handlers[name][0];

await on("before_agent_start")({ systemPromptOptions: { skills: [] } });
if (!activeTools.includes("update_vars") || activeTools.includes("card_lore") || activeTools.includes("recall_history") || activeTools.includes("workspace_read")) {
  throw new Error("unexpected activeTools after before_agent_start: " + JSON.stringify(activeTools));
}

const blocked = await on("tool_call")({ toolName: "card_lore", toolCallId: "c1", input: { query: "x" } });
if (!blocked || blocked.block !== true) {
  throw new Error("expected card_lore to be blocked in tool_call");
}
const allowed = await on("tool_call")({ toolName: "update_vars", toolCallId: "c2", input: { patch: {} } });
if (allowed && allowed.block) {
  throw new Error("expected update_vars to remain allowed: " + JSON.stringify(allowed));
}

let aborted = false;
const payload = {
  messages: [{ role: "user", content: "hi" }],
  tools: [
    { type: "function", function: { name: "card_lore" } },
    { type: "function", function: { name: "recall_history" } },
    { type: "function", function: { name: "update_vars" } },
  ],
};
await on("before_provider_request")({ payload }, { abort() { aborted = true; } });
if (aborted) throw new Error("before_provider_request unexpectedly aborted");
const names = (payload.tools || []).map((t) => t.function.name);
if (JSON.stringify(names) !== JSON.stringify(["update_vars"])) {
  throw new Error("unexpected remaining tools in payload: " + JSON.stringify(names));
}
console.log("BRIDGE_W9_OK");
`
	harnessPath := filepath.Join(tmpDir, "harness.mjs")
	if err := os.WriteFile(harnessPath, []byte(harness), 0600); err != nil {
		t.Fatalf("write harness: %v", err)
	}
	cmd := exec.Command(nodePath, harnessPath)
	cmd.Env = append(os.Environ(),
		"BRIDGE_PATH="+bridgePath,
		"PI_TAVERN_BRIDGE_URL="+srv.URL,
		"PI_TAVERN_BRIDGE_TOKEN=test-token",
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BRIDGE_W9_OK") {
		t.Fatalf("node bridge w9 test failed: err=%v out=%s", err, string(out))
	}
}
