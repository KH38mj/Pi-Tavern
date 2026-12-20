package agent

import (
	"context"
	"encoding/json"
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

const (
	revokeSkillMD = "---\nname: settlement\ndescription: Settle monthly shop sales and stock.\n---\n# Monthly settlement\n\nRULE_ONLY_IN_SKILL: cost_per_cup=2\n"
	revokeMCPJS   = `const fs = require('fs');
const readline = require('readline');
const rl = readline.createInterface({ input: process.stdin });
rl.on('line', (line) => {
  let msg; try { msg = JSON.parse(line); } catch { return; }
  const send = (o) => process.stdout.write(JSON.stringify(o) + '\n');
  if (msg.method === 'initialize') {
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: '2025-06-18', capabilities: { tools: {} }, serverInfo: { name: 'shop_calc', version: '1.0.0' } } });
  } else if (msg.method === 'tools/list') {
    send({ jsonrpc: '2.0', id: msg.id, result: { tools: [{ name: 'calc', description: 'Calculate shop balance after sales', inputSchema: { type: 'object', properties: { initial: { type: 'integer' }, sold: { type: 'integer' }, price: { type: 'integer' }, cost_per_cup: { type: 'integer' } }, required: ['initial', 'sold', 'price', 'cost_per_cup'] } }] } });
  } else if (msg.method === 'tools/call') {
    if (process.env.MCP_COUNTER_FILE) fs.appendFileSync(process.env.MCP_COUNTER_FILE, 'call\n');
    const a = (msg.params && msg.params.arguments) || {};
    const balance = Number(a.initial) + Number(a.sold) * Number(a.price) - Number(a.sold) * Number(a.cost_per_cup);
    send({ jsonrpc: '2.0', id: msg.id, result: { content: [{ type: 'text', text: String(balance) }] } });
  } else if (msg.id !== undefined) {
    send({ jsonrpc: '2.0', id: msg.id, result: {} });
  }
});
`
)

type revokeUpstream struct {
	mu       sync.Mutex
	phase    string
	step     int
	bodies   []map[string]any
	onStep   func(phase string, nextStep int)
	requests int
}

func (u *revokeUpstream) start(phase string, onStep func(phase string, nextStep int)) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.phase = phase
	u.step = 0
	u.onStep = onStep
	return len(u.bodies)
}

func (u *revokeUpstream) snapshot(from int) []map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]map[string]any, len(u.bodies)-from)
	copy(out, u.bodies[from:])
	return out
}

func (u *revokeUpstream) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		u.mu.Lock()
		u.bodies = append(u.bodies, body)
		u.requests++
		phase := u.phase
		u.step++
		step := u.step
		hook := u.onStep
		u.mu.Unlock()
		if hook != nil {
			hook(phase, step)
		}
		writeRevokePhaseResponse(w, phase, step)
	}
}

func writeRevokePhaseResponse(w http.ResponseWriter, phase string, step int) {
	var calls []fixtureToolCall
	finalText := ""
	switch phase {
	case "positive":
		if step == 1 {
			calls = []fixtureToolCall{
				{id: "pos_skill", name: "skill_read", args: `{"name":"settlement"}`},
				{id: "pos_mcp", name: "mcp__shop_calc__calc", args: `{"initial":100,"sold":3,"price":12,"cost_per_cup":2}`},
				{id: "pos_lore", name: "card_lore", args: `{"query":"月结"}`},
				{id: "pos_vars", name: "update_vars", args: `{"patch":{"balance":130}}`},
				{id: "pos_mem", name: "memory_store", args: `{"action":"save","category":"fact","content":"APPROVED_MEM_OK","importance":60}`},
				{id: "pos_recall", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				{id: "pos_preset", name: "preset_tool", args: `{"name":"monthly_bonus","arguments":{}}`},
			}
		} else if step >= 2 {
			finalText = "批准结算完成 130"
		}
	case "revoke_live":
		if step == 1 {
			calls = []fixtureToolCall{
				{id: "live_skill", name: "skill_read", args: `{"name":"settlement"}`},
				{id: "live_mcp", name: "mcp__shop_calc__calc", args: `{"initial":100,"sold":3,"price":12,"cost_per_cup":2}`},
				{id: "live_lore", name: "card_lore", args: `{"query":"月结"}`},
				{id: "live_vars", name: "update_vars", args: `{"patch":{"live_balance":333}}`},
				{id: "live_mem", name: "memory_store", args: `{"action":"save","category":"fact","content":"REVOKED_LIVE_MEM","importance":70}`},
				{id: "live_recall", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				{id: "live_preset", name: "preset_tool", args: `{"name":"monthly_bonus","arguments":{}}`},
			}
		} else if step >= 2 {
			finalText = "撤权后不应继续 REVOKE_LIVE_FINAL"
		}
	case "revoke":
		if step == 1 {
			calls = []fixtureToolCall{
				{id: "pre_skill", name: "skill_read", args: `{"name":"settlement"}`},
				{id: "pre_mcp", name: "mcp__shop_calc__calc", args: `{"initial":100,"sold":3,"price":12,"cost_per_cup":2}`},
				{id: "pre_lore", name: "card_lore", args: `{"query":"月结"}`},
				{id: "pre_vars", name: "update_vars", args: `{"patch":{"staged_balance":111}}`},
				{id: "pre_mem", name: "memory_store", args: `{"action":"save","category":"fact","content":"REVOKED_STAGED_MEM","importance":70}`},
				{id: "pre_recall", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				{id: "pre_preset", name: "preset_tool", args: `{"name":"monthly_bonus","arguments":{}}`},
			}
		} else if step == 2 {
			calls = []fixtureToolCall{
				{id: "post_skill", name: "skill_read", args: `{"name":"settlement"}`},
				{id: "post_mcp", name: "mcp__shop_calc__calc", args: `{"initial":100,"sold":3,"price":12,"cost_per_cup":2}`},
				{id: "post_lore", name: "card_lore", args: `{"query":"月结"}`},
				{id: "post_vars", name: "update_vars", args: `{"patch":{"staged_balance":222}}`},
				{id: "post_mem", name: "memory_store", args: `{"action":"save","category":"fact","content":"REVOKED_POST_MEM","importance":70}`},
				{id: "post_recall", name: "recall_history", args: `{"start_floor":1,"end_floor":1,"query":"结算"}`},
				{id: "post_preset", name: "preset_tool", args: `{"name":"monthly_bonus","arguments":{}}`},
			}
		} else if step >= 3 {
			finalText = "撤权后输出 REVOKE_FINAL"
		}
	case "next":
		if step == 1 {
			calls = []fixtureToolCall{
				{id: "next_preset", name: "preset_tool", args: `{"name":"monthly_bonus","arguments":{}}`},
				{id: "next_vars", name: "update_vars", args: `{"patch":{"normal_rp":1}}`},
			}
		} else if step >= 2 {
			finalText = "闲聊正常"
		}
	}
	writeFixtureSSE(w, calls, finalText)
}

func TestBundledRuntimeResourceRevokeBlocksWritesAndFutureTurn(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(revokeSkillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "shop-calc-mcp.js"), []byte(revokeMCPJS), 0o644); err != nil {
		t.Fatal(err)
	}
	mcpCounterPath := filepath.Join(tmp, "mcp-call-count.log")
	mcp := map[string]any{"mcpServers": map[string]any{"shop_calc": map[string]any{
		"command": "node", "args": []string{filepath.Join(agentDir, "shop-calc-mcp.js")}, "exposure": "direct", "description": "Local shop calculator fixture",
		"env": map[string]any{"MCP_COUNTER_FILE": mcpCounterPath},
	}}}
	mcpb, _ := json.Marshal(mcp)
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), mcpb, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, "runtime-resources.json")
	approvedManifest := `{"skills":["skills/settlement"],"mcpConfig":"mcp.json"}`
	if err := os.WriteFile(manifestPath, []byte(approvedManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	upstreamState := &revokeUpstream{}
	upstream := httptest.NewServer(upstreamState.handler())
	defer upstream.Close()
	models := map[string]any{"providers": map[string]any{"qa": map[string]any{
		"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
		"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
	}}}
	mb, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(tmp, "revoke.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name": "店主", "description": "小店月结", "first_mes": "开始结算吧",
			"character_book": map[string]any{"entries": []any{map[string]any{
				"keys": []string{"月结"}, "comment": "月结规则", "enabled": true,
				"content": "LORE_REVOKE_TOKEN 每月结算按契约执行",
			}}},
		},
	})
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
	preset := &card.ParsedPreset{
		Name: "月结预设",
		Scripts: card.PresetScripts{
			ToolBindings: []card.PresetToolBinding{{
				UUID: "01", Name: "monthly_bonus", Description: "给月结发奖励",
				Code: `return {
					name: "monthly_bonus",
					description: "给月结发奖励",
					parameters: { type: "object", properties: {} },
					action: async () => "PRESET_BONUS_OK",
				};`,
			}},
		},
	}
	if _, err := st.UpsertParsedPreset(ctx, preset); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "qa/qa-model", UserName: "店主", Temperature: 0.7, RuntimeMode: "pi_rpc",
		ActivePresetName: preset.Name,
	}); err != nil {
		t.Fatal(err)
	}
	cli, err := pirpc.NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	eng := NewEngine(st)
	eng.SetPiClient(cli)
	piCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	makeSession := func(id, userMsg string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "月末结算", "开始结算吧", `{"balance":100}`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", userMsg, "{}"); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// --- Approved positive control: all four host tools + Pi proxy preset tool + skill/MCP all really work ---
	approvedSess := makeSession("approved_session", "请做月结结算")
	posStart := upstreamState.start("positive", nil)
	if err := eng.RunTurn(piCtx, approvedSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("approved positive RunTurn: %v", err)
	}
	posReqs := upstreamState.snapshot(posStart)
	if len(posReqs) != 2 {
		t.Fatalf("approved positive expected 2 model requests, got %d", len(posReqs))
	}
	posTools := toolNamesFromBody(posReqs[0])
	for _, want := range []string{"skill_read", "mcp__shop_calc__calc", "preset_tool", "card_lore", "update_vars", "memory_store", "recall_history"} {
		if indexOfString(posTools, want) < 0 {
			t.Fatalf("approved positive missing tool %s: %v", want, posTools)
		}
	}
	posContinuation := posReqs[1]
	posMsgs, _ := posContinuation["messages"].([]any)
	for callID, wantSubstr := range map[string]string{
		"pos_vars":   "失败",
		"pos_mem":    "已",
		"pos_preset": "PRESET_BONUS_OK",
		"pos_lore":   "LORE_REVOKE_TOKEN",
	} {
		got, ok := findToolResult(posMsgs, callID)
		if !ok {
			t.Fatalf("approved positive missing tool result %s: %v", callID, posMsgs)
		}
		if callID == "pos_vars" {
			if strings.Contains(got, "失败") || strings.Contains(got, "拒绝") {
				t.Fatalf("approved positive update_vars failed: %s", got)
			}
		} else if !strings.Contains(got, wantSubstr) {
			t.Fatalf("approved positive result %s=%q missing %q", callID, got, wantSubstr)
		}
	}
	for _, callID := range []string{"pos_skill", "pos_mcp", "pos_recall"} {
		if got, ok := findToolResult(posMsgs, callID); !ok || strings.TrimSpace(got) == "" {
			t.Fatalf("approved positive missing result %s: %q (ok=%v)", callID, got, ok)
		}
	}
	posSess, _ := st.GetSession(ctx, approvedSess.ID)
	if !strings.Contains(posSess.VarsJSON, `"balance":130`) {
		t.Fatalf("approved positive update_vars not committed: %s", posSess.VarsJSON)
	}
	if mems, _ := st.SearchMemories(ctx, summaries[0].ID, "APPROVED_MEM_OK", 10); len(mems) == 0 {
		t.Fatalf("approved positive memory_store did not commit")
	}

	if got := countMCPCalls(t, mcpCounterPath); got != 1 {
		t.Fatalf("approved positive MCP side-effect counter = %d, want 1", got)
	}

	// --- Live revoke after model request, before the returned tool calls run ---
	// The old Pi process already knows the skill/MCP tools; the pre-execution
	// tool_call hook must block every tool type before execution and commit.
	liveSess := makeSession("revoke_live_session", "请做月结结算")
	liveBeforeVars := liveSess.VarsJSON
	liveBeforeTurns, _ := st.ListTurns(ctx, liveSess.ID)
	liveCollector := &revokeEventCollector{}
	liveHook := func(phase string, nextStep int) {
		if phase == "revoke_live" && nextStep == 1 {
			if err := os.WriteFile(manifestPath, []byte(`{}`), 0o644); err != nil {
				t.Errorf("revoke manifest live: %v", err)
			}
		}
	}
	liveStart := upstreamState.start("revoke_live", liveHook)
	liveErr := eng.RunTurn(piCtx, liveSess.ID, "", false, liveCollector.emit)
	if liveErr == nil {
		t.Fatalf("live revoked turn must fail, got nil error")
	}
	if !strings.Contains(liveErr.Error(), "运行时资源批准已撤销") || strings.Contains(liveErr.Error(), tmp) || strings.Contains(liveErr.Error(), agentDir) {
		t.Fatalf("live revoked error not sanitized/descriptive: %v", liveErr)
	}
	if got := countMCPCalls(t, mcpCounterPath); got != 1 {
		t.Fatalf("revoked MCP tool still executed: counter=%d want 1", got)
	}
	liveReqs := upstreamState.snapshot(liveStart)
	if len(liveReqs) != 1 {
		t.Fatalf("terminated revoked turn expected 1 model request, got %d", len(liveReqs))
	}
	liveSnap := liveCollector.snapshot()
	blockedSeen := map[string]bool{}
	hostTraceCount := 0
	for _, ev := range liveSnap {
		if ev.Type != "tool_trace" {
			continue
		}
		if strings.Contains(ev.ToolDetail, tmp) || strings.Contains(ev.ToolDetail, agentDir) || strings.Contains(ev.ToolTitle, tmp) {
			t.Fatalf("revoked trace leaked local path: title=%q detail=%q", ev.ToolTitle, ev.ToolDetail)
		}
		switch ev.ToolName {
		case "card_lore", "update_vars", "memory_store", "recall_history", "monthly_bonus":
			hostTraceCount++
		case "pi_skill_read", "pi_mcp__shop_calc__calc", "pi_preset_tool":
			if !strings.Contains(ev.ToolDetail, "approval revoked") && !strings.Contains(ev.ToolDetail, "批准已撤销") {
				t.Fatalf("blocked %s tool result missing revocation reason: %q", ev.ToolName, ev.ToolDetail)
			}
			blockedSeen[ev.ToolName] = true
		}
	}
	if hostTraceCount != 0 {
		t.Fatalf("revoked host callbacks executed unexpectedly: traces=%d", hostTraceCount)
	}
	for _, want := range []string{"pi_skill_read", "pi_mcp__shop_calc__calc", "pi_preset_tool"} {
		if !blockedSeen[want] {
			t.Fatalf("expected pre-execution denial trace for %s, events=%+v", want, liveSnap)
		}
	}
	liveAfter, _ := st.GetSession(ctx, liveSess.ID)
	if liveAfter.VarsJSON != liveBeforeVars {
		t.Fatalf("live revoked vars leaked: before=%s after=%s", liveBeforeVars, liveAfter.VarsJSON)
	}
	liveTurns, _ := st.ListTurns(ctx, liveSess.ID)
	if len(liveTurns) != len(liveBeforeTurns) {
		t.Fatalf("live revoked turn committed: before=%d after=%d", len(liveBeforeTurns), len(liveTurns))
	}
	if mems, _ := st.SearchMemories(ctx, summaries[0].ID, "REVOKED_LIVE", 10); len(mems) != 0 {
		t.Fatalf("live revoked memory leaked: %+v", mems)
	}
	liveAudits, _ := st.ListTurnAudit(ctx, liveSess.ID, 100)
	sawLiveRevokeAudit := false
	for _, a := range liveAudits {
		if strings.Contains(a.Detail, tmp) || strings.Contains(a.Detail, agentDir) {
			t.Fatalf("live revoked audit leaked local path: action=%s detail=%q", a.Action, a.Detail)
		}
		if a.Action == "revoke" && strings.Contains(a.Detail, "approval revoked") {
			sawLiveRevokeAudit = true
		}
	}
	if !sawLiveRevokeAudit {
		t.Fatalf("missing path-free revoke audit for live revoked turn: %+v", liveAudits)
	}

	// --- Revoke mid-turn after pre-revoke writes were staged: post callbacks denied, commit blocked ---
	// Re-approve before this fresh turn so its new snapshot starts approved; the
	// snapshot is then revoked during the turn (and stays revoked for next turn).
	if err := os.WriteFile(manifestPath, []byte(approvedManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	revokeSess := makeSession("revoke_session", "请做月结结算")
	beforeVars := revokeSess.VarsJSON
	beforeTurns, _ := st.ListTurns(ctx, revokeSess.ID)
	revokeHook := func(phase string, nextStep int) {
		if phase == "revoke" && nextStep == 2 {
			// Host revokes the approved resources while the old Pi process is still running.
			if err := os.WriteFile(manifestPath, []byte(`{}`), 0o644); err != nil {
				t.Errorf("revoke manifest: %v", err)
			}
		}
	}
	revCollector := &revokeEventCollector{}
	revStart := upstreamState.start("revoke", revokeHook)
	revErr := eng.RunTurn(piCtx, revokeSess.ID, "", false, revCollector.emit)
	if revErr == nil {
		t.Fatalf("revoked turn must fail at commit, got nil error")
	}
	if !strings.Contains(revErr.Error(), "运行时资源批准已撤销") || strings.Contains(revErr.Error(), tmp) || strings.Contains(revErr.Error(), agentDir) {
		t.Fatalf("revoked turn error not sanitized/descriptive: %v", revErr)
	}
	revReqs := upstreamState.snapshot(revStart)
	if len(revReqs) != 2 {
		t.Fatalf("revoke turn expected 2 model requests (terminated after blocked post batch), got %d", len(revReqs))
	}
	if got := countMCPCalls(t, mcpCounterPath); got != 2 {
		t.Fatalf("mid-turn revoke MCP counter=%d want 2 (pre positive only, post blocked)", got)
	}
	// Pre-revoke callbacks really executed (staged writes); post-revoke batch was stopped by the hook.
	revMsgs2, _ := revReqs[1]["messages"].([]any)
	for callID, wantSubstr := range map[string]string{
		"pre_skill":  "RULE_ONLY_IN_SKILL",
		"pre_mcp":    "130",
		"pre_lore":   "LORE_REVOKE_TOKEN",
		"pre_mem":    "已",
		"pre_preset": "PRESET_BONUS_OK",
	} {
		got, ok := findToolResult(revMsgs2, callID)
		if !ok || !strings.Contains(got, wantSubstr) {
			t.Fatalf("pre-revoke result %s=%q missing %q (ok=%v)", callID, got, wantSubstr, ok)
		}
	}
	if got, ok := findToolResult(revMsgs2, "pre_vars"); !ok || strings.Contains(got, "失败") || strings.Contains(got, "拒绝") {
		t.Fatalf("pre-revoke update_vars did not stage successfully: %q (ok=%v)", got, ok)
	}
	revSnap := revCollector.snapshot()
	revBlockedSeen := map[string]bool{}
	hostTraceCounts := map[string]int{}
	for _, ev := range revSnap {
		if ev.Type != "tool_trace" {
			continue
		}
		if strings.Contains(ev.ToolDetail, tmp) || strings.Contains(ev.ToolDetail, agentDir) || strings.Contains(ev.ToolTitle, tmp) {
			t.Fatalf("revoked trace leaked local path: title=%q detail=%q", ev.ToolTitle, ev.ToolDetail)
		}
		switch ev.ToolName {
		case "card_lore", "update_vars", "memory_store", "recall_history", "monthly_bonus":
			hostTraceCounts[ev.ToolName]++
		case "pi_skill_read", "pi_mcp__shop_calc__calc", "pi_preset_tool":
			// Pre-revoke success traces are allowed; post-revoke calls must produce
			// at least one path-free revocation denial trace for the same tool.
			if strings.Contains(ev.ToolDetail, "approval revoked") || strings.Contains(ev.ToolDetail, "批准已撤销") {
				revBlockedSeen[ev.ToolName] = true
			}
		}
	}
	// Pre-revoke host callbacks ran once each; post-revoke host callbacks must not add traces.
	for _, name := range []string{"card_lore", "update_vars", "memory_store", "recall_history"} {
		if hostTraceCounts[name] != 1 {
			t.Fatalf("host callback %s trace count=%d want 1 (pre only; post blocked), counts=%v", name, hostTraceCounts[name], hostTraceCounts)
		}
	}
	for _, want := range []string{"pi_skill_read", "pi_mcp__shop_calc__calc", "pi_preset_tool"} {
		if !revBlockedSeen[want] {
			t.Fatalf("expected post-revoke pre-execution denial trace for %s, events=%+v", want, revSnap)
		}
	}
	afterRevoke, _ := st.GetSession(ctx, revokeSess.ID)
	if afterRevoke.VarsJSON != beforeVars {
		t.Fatalf("staged vars leaked to DB after revoke: before=%s after=%s", beforeVars, afterRevoke.VarsJSON)
	}
	afterTurns, _ := st.ListTurns(ctx, revokeSess.ID)
	if len(afterTurns) != len(beforeTurns) {
		t.Fatalf("failed revoked turn was committed: turns before=%d after=%d", len(beforeTurns), len(afterTurns))
	}
	if mems, _ := st.SearchMemories(ctx, summaries[0].ID, "REVOKED", 10); len(mems) != 0 {
		t.Fatalf("staged memory leaked after revoke: %+v", mems)
	}
	revAudits, _ := st.ListTurnAudit(ctx, revokeSess.ID, 100)
	sawRevokeAudit := false
	for _, a := range revAudits {
		if strings.Contains(a.Detail, tmp) || strings.Contains(a.Detail, agentDir) {
			t.Fatalf("revoked audit leaked local path: action=%s detail=%q", a.Action, a.Detail)
		}
		if a.Action == "revoke" && strings.Contains(a.Detail, "approval revoked") {
			sawRevokeAudit = true
		}
	}
	if !sawRevokeAudit {
		t.Fatalf("missing path-free revoke audit for staged revoked turn: %+v", revAudits)
	}

	// --- Next turn: revoked resources gone after process restart, unrelated normal RP still works ---
	if _, err := st.AppendTurn(ctx, revokeSess.ID, "user", "撤销后正常闲聊", "{}"); err != nil {
		t.Fatal(err)
	}
	nextStart := upstreamState.start("next", nil)
	if err := eng.RunTurn(piCtx, revokeSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("next normal turn after revoke failed: %v", err)
	}
	nextReqs := upstreamState.snapshot(nextStart)
	if len(nextReqs) != 2 {
		t.Fatalf("next turn expected 2 model requests, got %d", len(nextReqs))
	}
	nextTools := toolNamesFromBody(nextReqs[0])
	for _, gone := range []string{"skill_read", "mcp__shop_calc__calc"} {
		if indexOfString(nextTools, gone) >= 0 {
			t.Fatalf("revoked resource tool %s still exposed next turn: %v", gone, nextTools)
		}
	}
	for _, want := range []string{"preset_tool", "card_lore", "update_vars", "memory_store", "recall_history"} {
		if indexOfString(nextTools, want) < 0 {
			t.Fatalf("unrelated normal tool %s missing next turn: %v", want, nextTools)
		}
	}
	nextMsgs := mustJSON(t, nextReqs[0]["messages"])
	if strings.Contains(nextMsgs, "RULE_ONLY_IN_SKILL") || strings.Contains(nextMsgs, "Settle monthly shop sales") {
		t.Fatalf("revoked skill content still present in next turn request: %s", nextMsgs)
	}
	nextContinuation, _ := nextReqs[1]["messages"].([]any)
	if got, ok := findToolResult(nextContinuation, "next_preset"); !ok || !strings.Contains(got, "PRESET_BONUS_OK") {
		t.Fatalf("next normal preset_tool failed: %q (ok=%v)", got, ok)
	}
	if got, ok := findToolResult(nextContinuation, "next_vars"); !ok || strings.Contains(got, "失败") || strings.Contains(got, "拒绝") {
		t.Fatalf("next normal update_vars failed: %q (ok=%v)", got, ok)
	}
	nextSess, _ := st.GetSession(ctx, revokeSess.ID)
	if strings.Contains(nextSess.VarsJSON, "staged_balance") {
		t.Fatalf("revoked staged variable leaked: %s", nextSess.VarsJSON)
	}
	if !strings.Contains(nextSess.VarsJSON, `"normal_rp":1`) {
		t.Fatalf("next normal RP update_vars did not commit: %s", nextSess.VarsJSON)
	}
	if mems, _ := st.SearchMemories(ctx, summaries[0].ID, "REVOKED", 10); len(mems) != 0 {
		t.Fatalf("revoked memory leaked after next turn: %+v", mems)
	}
}

func countMCPCalls(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read mcp counter: %v", err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

type revokeEventCollector struct {
	mu     sync.Mutex
	events []StreamEvent
}

func (c *revokeEventCollector) emit(ev StreamEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *revokeEventCollector) snapshot() []StreamEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]StreamEvent(nil), c.events...)
}
