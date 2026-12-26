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
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestBundledShopMonthlySettlementWithApprovedSkillAndMCP(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	for _, tc := range []struct {
		name, ruleCost string
		wantBalance    int
	}{
		{name: "rule-2", ruleCost: "2", wantBalance: 130},
		{name: "rule-3", ruleCost: "3", wantBalance: 127},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runShopSettlementSample(t, tc.ruleCost, tc.wantBalance)
		})
	}
}

func runShopSettlementSample(t *testing.T, ruleCost string, wantBalance int) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: settlement\ndescription: Settle monthly shop sales and stock.\n---\n# Monthly settlement\n\nRULE_ONLY_IN_SKILL: cost_per_cup=" + ruleCost + "\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(raw))
		n := len(requests)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		toolCall := func(name, args string) {
			fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-shop\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]},\"finish_reason\":null}]}\n\n", n, name, args)
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-shop\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		}
		switch n {
		case 1:
			toolCall("skill_read", `{"name":"settlement"}`)
		case 2:
			toolCall("mcp__shop_calc__calc", fmt.Sprintf(`{"initial":100,"sold":3,"price":12,"cost_per_cup":%s}`, ruleCost))
		case 3:
			toolCall("update_vars", fmt.Sprintf(`{"patch":{"balance":%d}}`, wantBalance))
		default:
			fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-shop\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"结算完成，余额 %d。\"},\"finish_reason\":null}]}\n\n", wantBalance)
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-shop\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	models := map[string]any{"providers": map[string]any{"qa": map[string]any{
		"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
		"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
	}}}
	mb, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
	serverJS := filepath.Join(agentDir, "shop-calc-mcp.js")
	script := `const readline = require('readline');
const rl = readline.createInterface({ input: process.stdin });
rl.on('line', (line) => {
  let msg; try { msg = JSON.parse(line); } catch { return; }
  const send = (o) => process.stdout.write(JSON.stringify(o) + '\n');
  if (msg.method === 'initialize') {
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: '2025-06-18', capabilities: { tools: {} }, serverInfo: { name: 'shop_calc', version: '1.0.0' } } });
  } else if (msg.method === 'tools/list') {
    send({ jsonrpc: '2.0', id: msg.id, result: { tools: [{ name: 'calc', description: 'Calculate shop balance after sales', inputSchema: { type: 'object', properties: { initial: { type: 'integer' }, sold: { type: 'integer' }, price: { type: 'integer' }, cost_per_cup: { type: 'integer' } }, required: ['initial', 'sold', 'price', 'cost_per_cup'] } }] } });
  } else if (msg.method === 'tools/call') {
    const a = (msg.params && msg.params.arguments) || {};
    const balance = Number(a.initial) + Number(a.sold) * Number(a.price) - Number(a.sold) * Number(a.cost_per_cup);
    send({ jsonrpc: '2.0', id: msg.id, result: { content: [{ type: 'text', text: String(balance) }] } });
  } else if (msg.id !== undefined) {
    send({ jsonrpc: '2.0', id: msg.id, result: {} });
  }
});
`
	if err := os.WriteFile(serverJS, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	mcp := map[string]any{"mcpServers": map[string]any{"shop_calc": map[string]any{
		"command": "node", "args": []string{serverJS}, "exposure": "direct", "description": "Local shop calculator fixture",
	}}}
	mcpb, _ := json.Marshal(mcp)
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), mcpb, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "runtime-resources.json"), []byte(`{"skills":["skills/settlement"],"mcpConfig":"mcp.json"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(tmp, "shop.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "店主", "description": "小店月结", "first_mes": "开始结算吧"},
	})
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardsDir, "shopcard.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v %d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "qa/qa-model", UserName: "店主", Temperature: 0.7, RuntimeMode: "pi_rpc",
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "shop_session", summaries[0].ID, "月末结算", "开始结算吧", `{"balance":100}`)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := pirpc.NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	eng := newLoopbackTestEngine(st)
	eng.SetPiClient(cli)
	var finalText string
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			finalText += ev.Delta
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(finalText, fmt.Sprintf("%d", wantBalance)) {
		t.Fatalf("final text missing balance %d: %q", wantBalance, finalText)
	}
	updated, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var vars map[string]any
	if err := json.Unmarshal([]byte(updated.VarsJSON), &vars); err != nil {
		t.Fatal(err)
	}
	if got, _ := vars["balance"].(float64); int(got) != wantBalance {
		t.Fatalf("balance=%v want %d vars=%s", vars["balance"], wantBalance, updated.VarsJSON)
	}
	runs, err := st.ListRunActivity(ctx, sess.ID)
	if err != nil || len(runs) != 1 || runs[0].ExternalReturned != 1 || runs[0].ExternalUnknown != 0 || runs[0].ExternalPending != 0 {
		t.Fatalf("expected one confirmed MCP dispatch: %+v %v", runs, err)
	}
	events, err := st.ListVariableEvents(ctx, sess.ID, 10)
	if err != nil || len(events) == 0 {
		t.Fatalf("variable ledger missing: %v %v", events, err)
	}
	if !strings.Contains(events[0].AfterJSON, fmt.Sprintf("%d", wantBalance)) {
		t.Fatalf("ledger after snapshot does not match HUD: %+v", events[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 4 {
		t.Fatalf("expected 4 model requests, got %d", len(requests))
	}
	if strings.Contains(requests[0], "RULE_ONLY_IN_SKILL") || !strings.Contains(requests[0], "Settle monthly shop sales") {
		t.Fatalf("first request should include catalog only, not skill body: %s", requests[0])
	}
	if !strings.Contains(requests[1], "RULE_ONLY_IN_SKILL") {
		t.Fatalf("skill body was not loaded through skill_read: %s", requests[1])
	}
	if !strings.Contains(requests[2], fmt.Sprintf("%d", wantBalance)) {
		t.Fatalf("MCP result missing from model request: %s", requests[2])
	}
	if !strings.Contains(requests[3], "update_vars") {
		t.Fatalf("update_vars trace missing: %s", requests[3])
	}
}
