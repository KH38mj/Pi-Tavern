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
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

const cafeMatrixGreeting = "欢迎光临，今天想喝点什么？ <draft>开场草稿</draft>"
const cafeMatrixUserTurn = "我想喝拿铁，半糖"
const cafeMatrixPresetName = "合成咖啡店矩阵预设"

func cafeMatrixCardJSON() map[string]any {
	return map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name":                      "柚栎",
			"description":               "咖啡店长柚栎经营「{{outlet::HUD}}」咖啡店，招牌是{{char}}风味。",
			"scenario":                  "雨夜咖啡店，{{user}}常坐在窗边。",
			"first_mes":                 cafeMatrixGreeting,
			"post_history_instructions": "保持咖啡店氛围。",
			"character_book": map[string]any{
				"name": "咖啡店世界书",
				"entries": []map[string]any{
					{"id": 1, "comment": "店规常量", "constant": true, "enabled": true, "order": 10, "position": "before_char", "content": "【店规】只在晴天营业。"},
					{"id": 2, "comment": "常客常量", "constant": true, "enabled": true, "order": 20, "position": "after_char", "content": "【常客】{{user}} 是熟客。"},
					{"id": 3, "comment": "拿铁配方", "keys": []string{"拿铁"}, "enabled": true, "order": 30, "position": "after_char", "content": "拿铁使用来自家乡的咖啡豆。"},
					{"id": 4, "comment": "家乡详情", "keys": []string{"家乡"}, "enabled": true, "order": 35, "position": "after_char", "delayUntilRecursion": 1, "content": "{{user}}的家乡在雾港。"},
					{"id": 5, "comment": "吧台提示", "keys": []string{"拿铁"}, "enabled": true, "order": 40, "position": 4, "depth": 2, "role": 1, "content": "吧台提示：今日推荐拿铁。"},
					{"id": 6, "comment": "收银台插槽", "constant": true, "enabled": true, "order": 50, "position": 7, "outletName": "HUD", "content": "余额充足"},
					{"id": 7, "comment": "禁用词条", "keys": []string{"拿铁"}, "enabled": false, "order": 60, "position": "after_char", "content": "禁用词条不应出现在请求中。"},
				},
			},
			"extensions": map[string]any{
				"regex_scripts": []map[string]any{
					{"scriptName": "世界书烘焙替换", "findRegex": "咖啡豆", "replaceString": "烘焙咖啡豆", "placement": []int{5}, "promptOnly": true},
					{"scriptName": "历史草稿清理", "findRegex": "<draft>[\\s\\S]*?</draft>", "replaceString": "", "placement": []int{2}, "promptOnly": true, "minDepth": 1, "maxDepth": 1},
					{"scriptName": "用户半糖改写", "findRegex": "半糖", "replaceString": "少糖", "placement": []int{1}, "promptOnly": true},
					{"scriptName": "仅Markdown不生效", "findRegex": "欢迎光临", "replaceString": "WELCOME", "placement": []int{2}, "markdownOnly": true},
				},
			},
		},
	}
}

func cafeMatrixPresetJSON() map[string]any {
	return map[string]any{
		"temperature": 0.65,
		"top_p":       0.9,
		"stop":        []string{"</END>"},
		"prompts": []map[string]any{
			{"identifier": "pre_cafe", "name": "咖啡文风", "role": "system", "content": "【咖啡文风】为{{user}}写雨夜咖啡店，价格 {{roll:1d1+9}}。", "enabled": true},
			{"identifier": "chatHistory", "name": "Chat History", "marker": true, "enabled": true},
		},
		"prompt_order": []map[string]any{
			{"character_id": 100001, "order": []map[string]any{
				{"identifier": "pre_cafe", "enabled": true},
				{"identifier": "chatHistory", "enabled": true},
			}},
		},
		"extensions": map[string]any{
			"regex_scripts": []map[string]any{
				{"scriptName": "预设历史清洗", "findRegex": "今天想喝点什么？", "replaceString": "今天想喝点什么？（已清洗）", "placement": []int{2}, "promptOnly": true, "minDepth": 1, "maxDepth": 1},
			},
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  "({ request }) => { const last = request.messages[request.messages.length - 1]; last.content = String(last.content).replace('少糖', '少糖[FRP]'); return request; }",
				},
				"ToolBindings": map[string]any{
					"menu_binding": map[string]any{
						"enabled": true,
						"code":    "return { name: 'menu_lookup', description: '查询咖啡菜单', parameters: { type: 'object', properties: { item: { type: 'string' } }, required: ['item'] }, action: (args) => '美式 18 元' };",
						"form":    map[string]any{"name": "menu_lookup", "displayName": "菜单查询", "description": "合成菜单工具"},
					},
				},
				"MessageInjections": map[string]any{
					"inj1": map[string]any{
						"enabled":     true,
						"toolCalls":   []map[string]any{{"id": "inj_call_1", "name": "menu_lookup", "arguments": map[string]any{"item": "拿铁"}}},
						"toolResults": []map[string]any{{"toolCallId": "inj_call_1", "name": "menu_lookup", "content": "美式 18 元"}},
					},
				},
				"ChatSquash":          map[string]any{"enabled": false},
				"OutputPreprocessing": map[string]any{"enabled": false},
			},
			"tavern_helper": map[string]any{
				"scripts": []map[string]any{
					{
						"id": "th_on", "name": "停止词钩子", "enabled": true,
						"content": "$(() => { eventMakeLast(tavern_events.CHAT_COMPLETION_SETTINGS_READY, gd => { gd.stop = [...(gd.stop || []), '<CAFE_STOP>']; }); });",
					},
					{"id": "th_off", "name": "禁用钩子", "enabled": false, "content": "throw new Error('DISABLED_TH');"},
				},
			},
			"LittleWhiteBox": map[string]any{
				"enabled": true,
				"script":  "window.__lwb = 'LWB_RAN'; throw new Error('LWB_EXECUTED');",
				"padding": strings.Repeat("p", 320),
			},
		},
	}
}

func cafeMatrixSetup(t *testing.T) (*store.Store, *store.Session, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0755); err != nil {
		t.Fatalf("mkdir cards: %v", err)
	}
	st, err := store.Open(filepath.Join(tmp, "matrix.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cardBytes, _ := json.Marshal(cafeMatrixCardJSON())
	if err := os.WriteFile(filepath.Join(cardsDir, "cafe.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	presetBytes, _ := json.Marshal(cafeMatrixPresetJSON())
	parsedPreset, err := card.ParsePresetBytes(presetBytes, cafeMatrixPresetName)
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsedPreset); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}

	sess, err := st.CreateSession(ctx, "s_cafe_matrix", summaries[0].ID, "咖啡店矩阵", cafeMatrixGreeting, `{"affinity":5}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", cafeMatrixUserTurn, `{}`); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	return st, sess, summaries[0].ID
}

func cafeMatrixSaveSettings(t *testing.T, st *store.Store, mode, baseURL string) {
	t.Helper()
	settings := store.AppSettings{
		RuntimeMode: mode, ProviderType: "openai", BaseURL: baseURL, APIKey: "sk-fixture",
		DefaultModel: "mock-model", UserName: "旅人", ActivePresetName: cafeMatrixPresetName,
		Temperature: 0.85,
	}
	if _, err := st.SaveSettings(context.Background(), settings); err != nil {
		t.Fatalf("SaveSettings(%s): %v", mode, err)
	}
}

func TestPromptMatrixDirectRequestStagesAndOrder(t *testing.T) {
	ctx := context.Background()
	st, sess, _ := cafeMatrixSetup(t)

	var capturedBodies []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"matrix reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()
	cafeMatrixSaveSettings(t, st, "direct", upstream.URL+"/v1")

	eng := newLoopbackTestEngine(st)
	var events []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}
	if len(capturedBodies) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(capturedBodies))
	}
	body := capturedBodies[0]
	rawBody, _ := json.Marshal(body)
	payload := string(rawBody)

	// Sampling + stop merging (preset stop + TavernHelper hook stop).
	if temp, ok := body["temperature"].(float64); !ok || temp != 0.65 {
		t.Fatalf("temperature = %v", body["temperature"])
	}
	if topP, ok := body["top_p"].(float64); !ok || topP != 0.9 {
		t.Fatalf("top_p = %v", body["top_p"])
	}
	stops := map[string]bool{}
	for _, s := range body["stop"].([]any) {
		stops[s.(string)] = true
	}
	if !stops["</END>"] || !stops["<CAFE_STOP>"] || stops["<DISABLED_STOP>"] {
		t.Fatalf("stop array = %v", body["stop"])
	}

	// Tool definitions: builtin ledger tools + executed preset tool binding; disabled/unexecuted scripts absent.
	if !strings.Contains(payload, `"menu_lookup"`) || !strings.Contains(payload, `"update_vars"`) {
		t.Fatalf("tools missing menu_lookup/update_vars")
	}
	for _, forbidden := range []string{"DISABLED_TH", "LWB_RAN", "LWB_EXECUTED", "<DISABLED_STOP>", "禁用词条不应出现在请求中"} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("forbidden marker leaked into request: %s", forbidden)
		}
	}

	rawMsgs, _ := body["messages"].([]any)
	msgs := make([]map[string]any, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		msgs = append(msgs, m.(map[string]any))
	}
	if len(msgs) != 7 {
		t.Fatalf("expected 7 messages (sys/injCall/injResult/history/depth/tail/user), got %d: %s", len(msgs), payload)
	}
	content := func(i int) string {
		c, _ := msgs[i]["content"].(string)
		return c
	}
	wantRoles := []string{"system", "assistant", "tool", "assistant", "user", "system", "user"}
	for i, want := range wantRoles {
		if got, _ := msgs[i]["role"].(string); got != want {
			t.Fatalf("msgs[%d].role = %q, want %q", i, got, want)
		}
	}

	// 0: byte-stable system prefix with pinned constants, macros, outlet, preset style, author note.
	sys := content(0)
	for _, want := range []string{
		"[PI_TAVERN_CARD_MODE]",
		"咖啡店长柚栎经营「余额充足」咖啡店，招牌是柚栎风味。",
		"雨夜咖啡店，旅人常坐在窗边。",
		"【咖啡文风】为旅人写雨夜咖啡店，价格 10。",
		"### 店规常量\n【店规】只在晴天营业。",
		"### 常客常量\n【常客】旅人 是熟客。",
		"保持咖啡店氛围。",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prefix missing %q; got:\n%s", want, sys)
		}
	}
	if strings.Index(sys, "<worldbook_constant_before>") > strings.Index(sys, "<character_description") ||
		strings.Index(sys, "<character_description") > strings.Index(sys, "<worldbook_constant>") {
		t.Fatalf("constant block order wrong:\n%s", sys)
	}
	for _, banned := range []string{"{{", "拿铁使用来自", "吧台提示：今日推荐拿铁", "禁用词条", "开场草稿"} {
		if strings.Contains(sys, banned) {
			t.Fatalf("system prefix leaked %q:\n%s", banned, sys)
		}
	}

	// 1/2: preset message injection precedes history and preserves tool_call id pairing.
	if _, ok := msgs[1]["tool_calls"]; !ok {
		t.Fatalf("msgs[1] should carry tool_calls: %v", msgs[1])
	}
	if !strings.Contains(string(mustMatrixJSON(t, msgs[1])), `"inj_call_1"`) || !strings.Contains(string(mustMatrixJSON(t, msgs[1])), `"menu_lookup"`) {
		t.Fatalf("injected tool call mismatch: %v", msgs[1])
	}
	if id, _ := msgs[2]["tool_call_id"].(string); id != "inj_call_1" || content(2) != "美式 18 元" {
		t.Fatalf("injected tool result mismatch: %v", msgs[2])
	}

	// 3: history assistant clean: card+preset PromptOnly regexes fire, MarkdownOnly does not.
	hist := content(3)
	if !strings.Contains(hist, "欢迎光临") || !strings.Contains(hist, "今天想喝点什么？（已清洗）") {
		t.Fatalf("history assistant regex stages wrong: %q", hist)
	}
	if strings.Contains(hist, "开场草稿") || strings.Contains(hist, "WELCOME") {
		t.Fatalf("history assistant depth/MarkdownOnly controls failed: %q", hist)
	}

	// 4: depth injection (worldinfo depth=2 role=user) precedes the dynamic tail and latest user message.
	depth := content(4)
	if !strings.Contains(depth, "### 吧台提示") || !strings.Contains(depth, "吧台提示：今日推荐拿铁。") {
		t.Fatalf("depth injection content wrong: %q", depth)
	}

	// 5: dynamic tail with recursive entry + world-info placement regex; static constants stay out.
	tail := content(5)
	for _, want := range []string{"<worldinfo_active_context>", "拿铁使用来自家乡的烘焙咖啡豆。", "旅人的家乡在雾港。"} {
		if !strings.Contains(tail, want) {
			t.Fatalf("dynamic tail missing %q; got %q", want, tail)
		}
	}
	for _, banned := range []string{"【店规】", "余额充足", "咖啡豆。"} {
		if banned == "咖啡豆。" {
			if strings.Contains(tail, "来自家乡的咖啡豆。") {
				t.Fatalf("world info placement regex did not run in tail: %q", tail)
			}
			continue
		}
		if strings.Contains(tail, banned) {
			t.Fatalf("dynamic tail leaked static content %q: %q", banned, tail)
		}
	}

	// 6: latest user message: user-placement regex then FinalRequestProcessing rewrite.
	if got := content(6); got != "我想喝拿铁，少糖[FRP]" {
		t.Fatalf("latest user message = %q", got)
	}

	// Executed hooks are audited; browser-only LittleWhiteBox is never executed.
	traceText := ""
	foundTH, foundFRP := false, false
	for _, ev := range events {
		if ev.Type == "tool_trace" {
			traceText += ev.ToolName + "|" + ev.ToolTitle + "|" + ev.ToolDetail + "\n"
			if ev.ToolName == "preset_tavern_helper" && strings.Contains(ev.ToolTitle, "1 个脚本") {
				foundTH = true
			}
			if ev.ToolName == "preset_request_script" && strings.Contains(ev.ToolTitle, "已更新本次请求") {
				foundFRP = true
			}
		}
	}
	if !foundTH || !foundFRP {
		t.Fatalf("expected TavernHelper + FinalRequestProcessing traces, got:\n%s", traceText)
	}
	if strings.Contains(traceText, "LWB") || strings.Contains(traceText, "失败") {
		t.Fatalf("unexpected script failure/LWB trace:\n%s", traceText)
	}
}

func TestPromptMatrixPiRpcRequestBoundary(t *testing.T) {
	ctx := context.Background()
	st, sess, _ := cafeMatrixSetup(t)
	cafeMatrixSaveSettings(t, st, "pi_rpc", "http://127.0.0.1:1/v1")

	fake := pirpc.NewFakeRuntime()
	fake.QueueTurn(pirpc.TurnResult{FinalText: "pi matrix reply"}, nil, "pi matrix reply")
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)

	var events []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("pi RunTurn: %v", err)
	}
	reqs := append([]pirpc.TurnRequest(nil), fake.Requests...)
	if len(reqs) != 1 {
		t.Fatalf("expected 1 captured Pi TurnRequest, got %d", len(reqs))
	}
	req := reqs[0]
	if !req.HasPresetTools {
		t.Fatalf("HasPresetTools = false, expected true for menu_lookup binding")
	}
	if req.UserMessage != "我想喝拿铁，少糖[FRP]" {
		t.Fatalf("Pi UserMessage = %q", req.UserMessage)
	}
	rawReq := req.SystemPrompt + "\n" + req.TailContext + "\n" + req.UserMessage + "\n" + string(mustMatrixJSON(t, req.HistoryMessages))
	if strings.Contains(rawReq, "LWB_") || strings.Contains(rawReq, "DISABLED_TH") || strings.Contains(rawReq, "禁用词条") {
		t.Fatalf("forbidden marker leaked into Pi request: %s", rawReq)
	}

	// SystemPrompt must stay byte-stable prefix; preset tool catalog is appended, dynamic/depth tail excluded.
	sys := req.SystemPrompt
	for _, want := range []string{
		"[PI_TAVERN_CARD_MODE]",
		"咖啡店长柚栎经营「余额充足」咖啡店，招牌是柚栎风味。",
		"【咖啡文风】为旅人写雨夜咖啡店，价格 10。",
		"### 店规常量\n【店规】只在晴天营业。",
		"### 常客常量\n【常客】旅人 是熟客。",
		"<available_preset_tools>",
		"menu_lookup",
		"preset_tool",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("Pi SystemPrompt missing %q; got:\n%s", want, sys)
		}
	}
	for _, banned := range []string{"{{", "拿铁使用来自", "吧台提示：今日推荐拿铁", "开场草稿"} {
		if strings.Contains(sys, banned) {
			t.Fatalf("Pi SystemPrompt leaked %q:\n%s", banned, sys)
		}
	}

	// Dynamic worldbook tail is carried separately (appended to the user message by the Pi bridge).
	for _, want := range []string{"<worldinfo_active_context>", "拿铁使用来自家乡的烘焙咖啡豆。", "旅人的家乡在雾港。"} {
		if !strings.Contains(req.TailContext, want) {
			t.Fatalf("Pi TailContext missing %q; got %q", want, req.TailContext)
		}
	}
	if strings.Contains(req.TailContext, "【店规】") {
		t.Fatalf("Pi TailContext leaked static constant: %q", req.TailContext)
	}

	// History replay: injected tool call/result pair + cleaned greeting + depth entry as user history.
	if len(req.HistoryMessages) != 4 {
		t.Fatalf("Pi HistoryMessages len = %d, want 4: %s", len(req.HistoryMessages), string(mustMatrixJSON(t, req.HistoryMessages)))
	}
	histJSON := string(mustMatrixJSON(t, req.HistoryMessages))
	for _, want := range []string{`"inj_call_1"`, `"menu_lookup"`, "美式 18 元", "欢迎光临", "今天想喝点什么？（已清洗）", "### 吧台提示"} {
		if !strings.Contains(histJSON, want) {
			t.Fatalf("Pi history missing %q: %s", want, histJSON)
		}
	}
	if strings.Contains(histJSON, "开场草稿") || strings.Contains(histJSON, "WELCOME") {
		t.Fatalf("Pi history regex controls failed: %s", histJSON)
	}
	depthRole, _ := req.HistoryMessages[3].Role, req.HistoryMessages[3].Content
	if depthRole != "user" {
		t.Fatalf("depth injection history role = %q, want user: %s", depthRole, histJSON)
	}

	// Pi branch currently does NOT run TavernHelper CHAT_COMPLETION_SETTINGS_READY hooks;
	// direct branch does. Traces must reflect that boundary truthfully.
	foundTH := false
	for _, ev := range events {
		if ev.Type == "tool_trace" && ev.ToolName == "preset_tavern_helper" {
			foundTH = true
		}
		if ev.Type == "tool_trace" && (strings.Contains(ev.ToolDetail, "LWB") || strings.Contains(ev.ToolDetail, "DISABLED_TH")) {
			t.Fatalf("unexpected LWB/disabled script trace: %+v", ev)
		}
	}
	if foundTH {
		t.Fatalf("Pi branch unexpectedly ran TavernHelper hook trace")
	}
	// Pi branch does run FinalRequestProcessing (before runtime dispatch) and injection trace.
	sawFRP := false
	for _, ev := range events {
		if ev.Type == "tool_trace" && ev.ToolName == "preset_request_script" && strings.Contains(ev.ToolTitle, "已更新本次请求") {
			sawFRP = true
		}
	}
	if !sawFRP {
		t.Fatalf("Pi branch should still apply FinalRequestProcessing before dispatch")
	}
}

func mustMatrixJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
