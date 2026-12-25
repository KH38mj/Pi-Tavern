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
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestEngineStreamingWithToolLoop(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Create a card + external worldbook in tmp dir
	wbBytes, _ := json.Marshal(map[string]any{
		"entries": map[string]any{
			"0": map[string]any{
				"uid":     1,
				"comment": "黑市行情",
				"keys":    []string{"黑市", "行情"},
				"content": "奥德赛星港黑市今日反物质燃料单价为 320 信用点。",
				"enabled": true,
			},
		},
	})
	_ = os.WriteFile(filepath.Join(tmp, "ext_world.json"), wbBytes, 0644)

	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "老杰克",
			"description": "{{char}}是星港情报贩子，称呼{{user}}为船长。",
			"first_mes":   "欢迎来到星港，船长。",
			"extensions": map[string]any{
				"world": "ext_world",
			},
		},
	})
	cardPath := filepath.Join(tmp, "jack.json")
	_ = os.WriteFile(cardPath, cardBytes, 0644)

	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	_ = st.UpsertCardSummaries(context.Background(), summaries)

	// Mock SSE OpenAI server: Round 1 calls card_lore + update_vars; Round 2 streams final prose + cache usage
	var reqCount atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gemini-4-carbon"},{"id":"gpt-6.2-sol"}]}`))
			return
		}
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			chunks := []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"card_lore","arguments":"{\"query\":\"黑市\"}"}},{"index":1,"id":"c2","function":{"name":"update_vars","arguments":"{\"patch\":{\"credits\":880}}"}}]}}]}`,
				`data: [DONE]`,
			}
			for _, c := range chunks {
				fmt.Fprintln(w, c)
				fmt.Fprintln(w)
				flusher.Flush()
			}
			return
		}
		chunks := []string{
			`data: {"choices":[{"delta":{"content":"船长，今日反物质燃料"}}]}`,
			`data: {"choices":[{"delta":{"content":"单价 320 信用点，已替您记账。"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":10000,"prompt_tokens_details":{"cached_tokens":9800}}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintln(w, c)
			fmt.Fprintln(w)
			flusher.Flush()
		}
	}))
	defer mockUpstream.Close()

	_, _ = st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "gemini-4-carbon",
		UserName:     "艾琳",
		Temperature:  0.7,
	})

	sess, err := st.CreateSession(context.Background(), "s1", summaries[0].ID, "测试分支", "欢迎来到星港。", `{"credits":1200}`)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, _ = st.AppendTurn(context.Background(), sess.ID, "user", "帮我查查黑市燃料价格并扣款", "")

	eng := newLoopbackTestEngine(st)
	models, err := eng.FetchModels(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
	})
	if err != nil || len(models) != 2 {
		t.Fatalf("FetchModels failed: %v %v", err, models)
	}

	var (
		gotText   strings.Builder
		gotTraces []string
		gotVars   string
		gotCache  float64
	)
	err = eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		switch ev.Type {
		case "delta":
			gotText.WriteString(ev.Delta)
		case "tool_trace":
			gotTraces = append(gotTraces, ev.ToolName)
			if strings.Contains(ev.ToolTitle+ev.ToolDetail, "黑市") || strings.Contains(ev.ToolTitle+ev.ToolDetail, "credits") || strings.Contains(ev.ToolDetail, "880") {
				t.Errorf("private content in %s trace", ev.ToolName)
			}
		case "vars_updated":
			gotVars = ev.VarsJSON
		case "usage":
			gotCache = ev.CacheRatio
		}
	})
	if err != nil {
		t.Fatalf("RunTurn err: %v", err)
	}
	if !strings.Contains(gotText.String(), "320 信用点") {
		t.Fatalf("unexpected streamed text: %q", gotText.String())
	}
	// Expect: worldinfo_auto (keyword "黑市" auto-activated!) + card_lore + update_vars
	if len(gotTraces) != 3 || gotTraces[0] != "worldinfo_auto" || gotTraces[1] != "card_lore" || gotTraces[2] != "update_vars" {
		t.Fatalf("expected [worldinfo_auto card_lore update_vars], got %v", gotTraces)
	}
	if !strings.Contains(gotVars, "880") {
		t.Fatalf("expected updated vars with 880, got %s", gotVars)
	}
	if gotCache < 97.9 {
		t.Fatalf("expected ~98%% cache ratio, got %.2f", gotCache)
	}
	events, err := st.ListVariableEvents(context.Background(), sess.ID, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one variable ledger event after update_vars, got %+v err=%v", events, err)
	}
	if events[0].Source != "agent_tool" || !strings.Contains(events[0].BeforeJSON, "1200") || !strings.Contains(events[0].AfterJSON, "880") || !strings.Contains(events[0].PatchJSON, "880") {
		t.Fatalf("unexpected variable ledger event: %+v", events[0])
	}

	savedTurns, err := st.ListTurns(context.Background(), sess.ID)
	if err != nil || len(savedTurns) == 0 {
		t.Fatalf("turns: %v", err)
	}
	var state store.TurnState
	if json.Unmarshal([]byte(savedTurns[len(savedTurns)-1].StateJSON), &state) != nil || len(state.Traces) == 0 || strings.Contains(string(state.Traces), "黑市") || strings.Contains(string(state.Traces), "credits") || strings.Contains(string(state.Traces), "880") {
		t.Fatal("unsafe or missing persisted trace")
	}

	// Verify sidecar GenerateRaw works without mutating session turns
	rawOut, err := eng.GenerateRaw(context.Background(), GenerateRawRequest{
		SystemPrompt: "你是副脑",
		UserInput:    "汇报黑市价格",
	})
	if err != nil {
		t.Fatalf("GenerateRaw err: %v", err)
	}
	if !strings.Contains(rawOut, "320 信用点") {
		t.Fatalf("unexpected GenerateRaw output: %q", rawOut)
	}
}

func TestApplyDepthInjectionsPreservesSlotsAndRoles(t *testing.T) {
	msgs := []chatMsg{
		{Role: "system", Content: "ROOT"},
		{Role: "user", Content: "U1"},
		{Role: "assistant", Content: "A1"},
		{Role: "user", Content: "U2"},
	}
	injects := []depthInjection{
		{Depth: 0, Role: "system", Content: "D0_SYS"},
		{Depth: 2, Role: "assistant", Content: "D2_ASST"},
		{Depth: 99, Role: "user", Content: "CLAMP_AFTER_ROOT"},
	}
	got := applyDepthInjections(msgs, injects, false)
	if got[0].Content != "ROOT" {
		t.Fatalf("root system prompt shifted: %+v", got)
	}
	if got[1].Content != "CLAMP_AFTER_ROOT" || got[1].Role != "user" {
		t.Fatalf("expected depth=99 clamped after root at idx 1, got %+v", got[1])
	}
	if got[len(got)-1].Content != "D0_SYS" || got[len(got)-1].Role != "system" {
		t.Fatalf("expected depth=0 appended at tail, got %+v", got[len(got)-1])
	}
	foundD2 := false
	for _, m := range got {
		if m.Content == "D2_ASST" && m.Role == "assistant" {
			foundD2 = true
		}
	}
	if !foundD2 {
		t.Fatalf("expected D2_ASST preserved with role=assistant, got %+v", got)
	}
}

func TestScratchModeAndEphemeralMemoryIsolation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "scratch.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var capturedSys string
	var callStep atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if msgs, ok := req["messages"].([]any); ok && len(msgs) > 0 {
			if m0, ok := msgs[0].(map[string]any); ok {
				capturedSys, _ = m0["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		step := callStep.Add(1)
		if step == 2 {
			// Card trial round 1: attempt to call memory_store save (must be isolated!)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"m1","function":{"name":"memory_store","arguments":"{\"action\":\"save\",\"category\":\"secret\",\"content\":\"无痕局崩坏剧情不该污染正式库\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"灵感测试回复通过！"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer mockUpstream.Close()

	_, _ = st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "gemini-4-carbon",
		UserName:     "信徒",
	})

	eng := newLoopbackTestEngine(st)

	// Part A: Cardless __scratch__ ephemeral inspiration chat
	scratchSess, err := st.CreateEphemeralSession(context.Background(), "tmp_scratch_1", store.ScratchCardID, store.ScratchActiveName, "灵感随手聊", "", "{}", "你是一只毒舌小猫导演")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	_, _ = st.AppendTurn(context.Background(), scratchSess.ID, "user", "给我起个蒸汽波标题", "")
	var out strings.Builder
	if err := eng.RunTurn(context.Background(), scratchSess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			out.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("RunTurn scratch: %v", err)
	}
	if !strings.Contains(capturedSys, "毒舌小猫导演") || !strings.Contains(out.String(), "灵感测试回复通过") {
		t.Fatalf("unexpected scratch sys=%q out=%q", capturedSys, out.String())
	}

	// Part B: Ephemeral card trial must NOT write into persisted memories table
	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "测试少女",
			"description": "安静的图书管理员",
			"first_mes":   "你好。",
		},
	})
	_ = os.WriteFile(filepath.Join(tmp, "trial.json"), cardBytes, 0644)
	summaries, _, _ := card.ScanDirectory(context.Background(), tmp, 2)
	_ = st.UpsertCardSummaries(context.Background(), summaries)

	trialSess, err := st.CreateEphemeralSession(context.Background(), "tmp_trial_1", summaries[0].ID, summaries[0].Name, "无痕试玩", "你好。", "{}", "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession card trial: %v", err)
	}
	_, _ = st.AppendTurn(context.Background(), trialSess.ID, "user", "测试无痕记忆隔离", "")
	if err := eng.RunTurn(context.Background(), trialSess.ID, "", false, func(ev StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn card trial: %v", err)
	}
	mems, err := st.SearchMemories(context.Background(), summaries[0].ID, "", 10)
	if err != nil || len(mems) != 0 {
		t.Fatalf("expected 0 persisted memories during ephemeral card trial, got %d (%v)", len(mems), err)
	}
}

func TestLoreOverridesEndToEndInEngine(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var capturedMsgs string
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedMsgs = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"世界书覆盖测试通过"}}]}`)
		_, _ = fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer mockUpstream.Close()

	_, _ = st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "openai",
		BaseURL:      mockUpstream.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "gemini-4-neon",
		UserName:     "信徒",
	})

	cardFile := filepath.Join(tmp, "lore_card.json")
	origCardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "星野凛",
			"description": "银发少女",
			"first_mes":   "欢迎。",
			"character_book": map[string]any{
				"entries": []any{
					map[string]any{
						"id":       10,
						"comment":  "敏感原档",
						"keys":     []string{"凛"},
						"constant": true,
						"enabled":  true,
						"content":  "原始世界书：星野凛14岁初中生设定",
					},
					map[string]any{
						"id":       20,
						"comment":  "噪音规则",
						"keys":     []string{"噪音"},
						"constant": true,
						"enabled":  true,
						"content":  "这条常驻词条应当被本局开关禁用掉",
					},
				},
			},
		},
	})
	_ = os.WriteFile(cardFile, origCardBytes, 0644)
	summaries, _, _ := card.ScanDirectory(context.Background(), tmp, 2)
	_ = st.UpsertCardSummaries(context.Background(), summaries)

	sess, err := st.CreateSession(context.Background(), "sess_lore_1", summaries[0].ID, "测试局", "欢迎。", "{}")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Override entry 0:10 content ("数删") and disable entry 1:20 ("off")
	overrides := `{"0:10":{"mode":"const","content":"覆盖后世界书：星野凛学院研修生设定"},"1:20":{"mode":"off"}}`
	if _, err := st.UpdateSessionLoreOverrides(context.Background(), sess.ID, overrides); err != nil {
		t.Fatalf("UpdateSessionLoreOverrides: %v", err)
	}
	_, _ = st.AppendTurn(context.Background(), sess.ID, "user", "你好呀凛", "")

	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if !strings.Contains(capturedMsgs, "覆盖后世界书：星野凛学院研修生设定") {
		t.Fatalf("expected overridden lore content in upstream request, got: %s", capturedMsgs)
	}
	if strings.Contains(capturedMsgs, "原始世界书：星野凛14岁初中生设定") {
		t.Fatalf("expected original lore content to be replaced, got: %s", capturedMsgs)
	}
	if strings.Contains(capturedMsgs, "这条常驻词条应当被本局开关禁用掉") {
		t.Fatalf("expected disabled lore entry to be excluded, got: %s", capturedMsgs)
	}
	// Verify card file on disk was NOT mutated
	afterDisk, _ := os.ReadFile(cardFile)
	if !strings.Contains(string(afterDisk), "原始世界书：星野凛14岁初中生设定") {
		t.Fatalf("card file on disk was unexpectedly mutated")
	}
}

func TestMagicContextEnginePrefixFlashbackAndMVUAvoidance(t *testing.T) {
	var requests []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		s := string(raw)
		mu.Lock()
		requests = append(requests, s)
		mu.Unlock()

		// Rollup request (detects <chapter_card> prompt) returns <chapter_card> XML via SSE
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if strings.Contains(s, "chapter_card") {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"<chapter_card><title>雨夜密约与星港怀表</title><summary>玩家与角色在星港雨夜定下银色鸢尾暗号并收好怀表。</summary><state>星港码头 · 互相信任</state><hooks>怀表暗格尚未开启</hooks></chapter_card>\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		// Streaming turn request
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"我摸了摸口袋里的怀表，暗号当然是银色鸢尾。\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "mc_engine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg, _ := st.GetSettings(context.Background(), true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	_, _ = st.SaveSettings(context.Background(), cfg)

	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "sess_mc_eng", store.ScratchCardID, "长卷引擎验证", "", `{"stat_data":{"gold":500}}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Seed 6 turns (floors #1~#6) where floor #1/#2 has the ancient cipher "银色鸢尾与星港怀表"
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "记住我们的秘密暗号是『银色鸢尾』，这块星港怀表交给你保管。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "我把星港怀表贴身收好，绝不会忘记『银色鸢尾』这个暗号。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "接下来去酒馆打听飞船航班。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "酒保说下一班飞船在明早六点起飞。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "那我们先点两杯麦酒休息一下。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "麦酒泡沫细腻，窗外雨声渐小。", "")

	eng := newLoopbackTestEngine(st)
	// Manual rollup -> freezes floors #1~#4 into Chapter 1 while noticing MVU stat_data exists!
	ch, err := eng.RollupSessionChapter(ctx, sess.ID, true)
	if err != nil || ch == nil {
		t.Fatalf("RollupSessionChapter: %v", err)
	}
	if ch.StartFloor != 1 || ch.EndFloor != 4 || ch.Title != "雨夜密约与星港怀表" {
		t.Fatalf("unexpected chapter rolled up: %+v", ch)
	}

	mu.Lock()
	rollupPrompt := requests[0]
	mu.Unlock()
	if !strings.Contains(rollupPrompt, "已有独立 MVU 状态栏维护数值与背包") {
		t.Fatalf("expected MVU avoidance instruction when stat_data exists, got: %s", rollupPrompt)
	}

	// Now user asks about the ancient cipher on floor #7!
	// Floors #1~#4 should NOT be sent as raw history messages (replaced by frozen <archived_story_chapters> in prefix),
	// AND BM25 flashback should append [远古原文闪回] at the dynamic tail, AND recall_history tool should be exposed!
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "现在核对一下我们之前约定的星港怀表秘密暗号是什么？", "")
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	turnReq := requests[len(requests)-1]
	mu.Unlock()

	if !strings.Contains(turnReq, "archived_story_chapters") || !strings.Contains(turnReq, "雨夜密约与星港怀表") {
		t.Fatalf("expected frozen chapter rollup in system prefix, got: %s", turnReq)
	}
	if strings.Contains(turnReq, "接下来去酒馆打听飞船航班") {
		t.Fatalf("expected archived cold turn #3 to be omitted from raw message history, got: %s", turnReq)
	}
	if !strings.Contains(turnReq, "远古原文闪回") || !strings.Contains(turnReq, "银色鸢尾") {
		t.Fatalf("expected BM25 flashback to inject ancient cipher snippet into dynamic tail, got: %s", turnReq)
	}
	if !strings.Contains(turnReq, "recall_history") {
		t.Fatalf("expected recall_history tool to be exposed when cold turns exist, got: %s", turnReq)
	}
}
