package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const (
	w9TagConstCore      = "W9-SRC-CONST-CORE-01"
	w9TagOptKeyword     = "W9-SRC-OPT-KEYWORD-02"
	w9TagFlashback      = "W9-SRC-FLASHBACK-03"
	w9TagMemPrefetch    = "W9-SRC-MEM-PREFETCH-04"
	w9TagDeferredTitle  = "W9-SRC-DEFERRED-TITLE-05"
	w9TagShortCueCustom = "W9-SRC-SHORT-CUE-06"
	w9TagSecretLore     = "W9-SRC-TOOL-LORE-SECRET-07"
)

func w9ExperimentCardDoc() map[string]any {
	// Entry 1 fits under ConstantLoreMaxChars (24000); entry 2 exceeds the
	// remaining budget so entry 2's comment appears in deferredTitles.
	filler := strings.Repeat("A", 23900)
	deferredBody := "延后常驻词条正文。" + strings.Repeat("B", 300)
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "W9实验控制合成卡",
			"description": "角色核心设定：" + w9TagConstCore,
			"first_mes":   "欢迎来到北境实验档案室。",
			"character_book": map[string]any{
				"name": "W9实验控制世界书",
				"entries": []map[string]any{
					{
						"id":              1,
						"comment":         "常规核心规则",
						"keys":            []string{"W9_CONST_CORE"},
						"constant":        true,
						"enabled":         true,
						"insertion_order": 10,
						"content":         w9TagConstCore + " " + filler,
					},
					{
						"id":              2,
						"comment":         w9TagDeferredTitle,
						"keys":            []string{"W9_CONST_DEFERRED"},
						"constant":        true,
						"enabled":         true,
						"insertion_order": 20,
						"content":         deferredBody,
					},
					{
						"id":              3,
						"comment":         "可选关键词条目",
						"keys":            []string{"霜狼密令"},
						"constant":        false,
						"enabled":         true,
						"insertion_order": 30,
						"content":         "可选关键词命中：" + w9TagOptKeyword,
					},
					{
						"id":              4,
						"comment":         "按需检索条目",
						"keys":            []string{"W9_MANUAL_ONLY_KEY"},
						"constant":        false,
						"enabled":         true,
						"insertion_order": 40,
						"content":         "按需检索内容：霜狼密令 " + w9TagSecretLore,
					},
				},
			},
		},
	}
}

func seedW9ExperimentSession(t *testing.T, st *store.Store, cardID, sid string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, sid, cardID, "W9实验会话", "开场白。", `{"gold":10}`); err != nil {
		t.Fatalf("CreateSession(%s): %v", sid, err)
	}
	// Seed 8 turns and freeze a chapter covering floors 1..4 so coldCutIdx == 4
	// and floor 2 is eligible for BuildColdFlashbackTail when user mentions "霜狼密令".
	if _, err := st.AppendTurn(ctx, sid, "user", "第2楼提到霜狼密令旧约："+w9TagFlashback, ""); err != nil {
		t.Fatalf("AppendTurn f2: %v", err)
	}
	for i := 3; i <= 14; i++ {
		role := "assistant"
		if i%2 == 0 {
			role = "user"
		}
		if _, err := st.AppendTurn(ctx, sid, role, fmt.Sprintf("第%d楼常规对话记录。", i), ""); err != nil {
			t.Fatalf("AppendTurn f%d: %v", i, err)
		}
	}
	if _, err := st.AppendTurn(ctx, sid, "user", "请核对关于霜狼密令的记录。", ""); err != nil {
		t.Fatalf("AppendTurn latest: %v", err)
	}
	turns, err := st.ListTurns(ctx, sid)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) < 12 {
		t.Fatalf("expected >=12 turns, got %d", len(turns))
	}
	if _, err := st.AppendSessionChapter(ctx, store.SessionChapter{
		SessionID:    sid,
		ChapterIndex: 1,
		StartFloor:   1,
		EndFloor:     4,
		StartTurnID:  turns[0].ID,
		EndTurnID:    turns[3].ID,
		Title:        "第一章",
		Summary:      "早先对话已归档（不含原话）。",
		Pinned:       true,
	}); err != nil {
		t.Fatalf("AppendSessionChapter: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "关于霜狼密令的长期记忆："+w9TagMemPrefetch, sid, 0, 80, 0.9); err != nil {
		t.Fatalf("AddMemoryWithMeta: %v", err)
	}
}

type w9CapturedDirect struct {
	rawBody   string
	sysPrompt string
	allText   string
	toolNames []string
}

func runW9DirectCapture(t *testing.T, ctrl *RecallExperimentControls, sid string) w9CapturedDirect {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var rawReq string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		if rawReq == "" {
			rawReq = string(raw)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"实验回合完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9ExperimentCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType:        "openai",
		BaseURL:             srv.URL + "/v1",
		APIKey:              "fixture-only",
		DefaultModel:        "w9-synth",
		UserName:            "W9Tester",
		MagicContextEnabled: true,
		IdleRollupEnabled:   false,
		CacheTTLSeconds:     86400,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	seedW9ExperimentSession(t, env.st, env.cardID, sid)

	runCtx := ctx
	if ctrl != nil {
		runCtx = WithRecallExperimentControls(runCtx, *ctrl)
	}
	if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn(%s): %v", sid, err)
	}

	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(rawReq), &body); err != nil {
		t.Fatalf("unmarshal direct body: %v", err)
	}
	var sysPrompt string
	var parts []string
	for _, m := range body.Messages {
		if m.Role == "system" && sysPrompt == "" {
			sysPrompt = m.Content
		}
		parts = append(parts, m.Content)
	}
	var toolNames []string
	for _, td := range body.Tools {
		toolNames = append(toolNames, td.Function.Name)
	}
	return w9CapturedDirect{
		rawBody:   rawReq,
		sysPrompt: sysPrompt,
		allText:   strings.Join(parts, "\n"),
		toolNames: toolNames,
	}
}

func runW9PiCapture(t *testing.T, ctrl *RecallExperimentControls, sid string) pirpc.TurnRequest {
	t.Helper()
	ctx := context.Background()
	env := newWVEnvWithCard(t, w9ExperimentCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:         "pi_rpc",
		ProviderType:        "openai",
		BaseURL:             "http://127.0.0.1:1/v1",
		APIKey:              "fixture-only",
		DefaultModel:        "w9-synth",
		UserName:            "W9Tester",
		MagicContextEnabled: true,
		IdleRollupEnabled:   false,
		CacheTTLSeconds:     86400,
	}); err != nil {
		t.Fatalf("SaveSettings pi: %v", err)
	}
	seedW9ExperimentSession(t, env.st, env.cardID, sid)

	fake := pirpc.NewFakeRuntime()
	var captured pirpc.TurnRequest
	fake.RunTurnFn = func(_ context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		captured = req
		return pirpc.TurnResult{FinalText: "Pi 实验回合完成。", ActiveModel: req.Model}, nil
	}
	env.eng.SetRuntime(fake)

	runCtx := ctx
	if ctrl != nil {
		runCtx = WithRecallExperimentControls(runCtx, *ctrl)
	}
	if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("Pi RunTurn(%s): %v", sid, err)
	}
	return captured
}

// TestW9ExperimentSingleSwitchSourceIsolation tags every source distinctly and
// toggles ONE switch at a time across both Direct and Pi RPC to prove strict
// single-variable isolation while keeping character core & constant rules intact.
func TestW9ExperimentSingleSwitchSourceIsolation(t *testing.T) {
	type expectation struct {
		name               string
		ctrl               *RecallExperimentControls
		wantOptKeyword     bool
		wantFlashback      bool
		wantMemPrefetch    bool
		wantDeferredTitle  bool
		wantRetrievalTools bool
		wantShortCue       bool
	}
	cases := []expectation{
		{
			name:               "baseline_nil",
			ctrl:               nil,
			wantOptKeyword:     true,
			wantFlashback:      true,
			wantMemPrefetch:    true,
			wantDeferredTitle:  true,
			wantRetrievalTools: true,
			wantShortCue:       false,
		},
		{
			name:               "toggle_disable_optional_keywords",
			ctrl:               &RecallExperimentControls{DisableOptionalKeywords: true},
			wantOptKeyword:     false,
			wantFlashback:      true,
			wantMemPrefetch:    true,
			wantDeferredTitle:  true,
			wantRetrievalTools: true,
			wantShortCue:       false,
		},
		{
			name:               "toggle_disable_flashback",
			ctrl:               &RecallExperimentControls{DisableFlashback: true},
			wantOptKeyword:     true,
			wantFlashback:      false,
			wantMemPrefetch:    true,
			wantDeferredTitle:  true,
			wantRetrievalTools: true,
			wantShortCue:       false,
		},
		{
			name:               "toggle_disable_memory_prefetch",
			ctrl:               &RecallExperimentControls{DisableMemoryPrefetch: true},
			wantOptKeyword:     true,
			wantFlashback:      true,
			wantMemPrefetch:    false,
			wantDeferredTitle:  true,
			wantRetrievalTools: true,
			wantShortCue:       false,
		},
		{
			name:               "toggle_disable_title_navigation",
			ctrl:               &RecallExperimentControls{DisableTitleNavigation: true},
			wantOptKeyword:     true,
			wantFlashback:      true,
			wantMemPrefetch:    true,
			wantDeferredTitle:  false,
			wantRetrievalTools: true,
			wantShortCue:       false,
		},
		{
			name:               "toggle_disable_retrieval_tools",
			ctrl:               &RecallExperimentControls{DisableRetrievalTools: true},
			wantOptKeyword:     true,
			wantFlashback:      true,
			wantMemPrefetch:    true,
			wantDeferredTitle:  false, // guide is omitted when retrieval tools are disabled
			wantRetrievalTools: false,
			wantShortCue:       false,
		},
		{
			name:               "toggle_short_cue_only",
			ctrl:               &RecallExperimentControls{ShortCue: w9TagShortCueCustom},
			wantOptKeyword:     true,
			wantFlashback:      true,
			wantMemPrefetch:    true,
			wantDeferredTitle:  true,
			wantRetrievalTools: true,
			wantShortCue:       true,
		},
	}

	checkTags := func(t *testing.T, label, combined string, tc expectation) {
		t.Helper()
		if !strings.Contains(combined, w9TagConstCore) {
			t.Fatalf("%s: character core/constant lore %q must NEVER be disabled", label, w9TagConstCore)
		}
		assertContains := func(tag string, want bool) {
			got := strings.Contains(combined, tag)
			if got != want {
				t.Fatalf("%s: tag %q presence=%v, want %v", label, tag, got, want)
			}
		}
		assertContains(w9TagOptKeyword, tc.wantOptKeyword)
		assertContains(w9TagFlashback, tc.wantFlashback)
		assertContains(w9TagMemPrefetch, tc.wantMemPrefetch)
		assertContains(w9TagDeferredTitle, tc.wantDeferredTitle)
		assertContains(w9TagShortCueCustom, tc.wantShortCue)
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			direct := runW9DirectCapture(t, tc.ctrl, "w9_iso_d_"+tc.name)
			checkTags(t, "direct/"+tc.name, direct.allText, tc)
			hasCardLore := slices.Contains(direct.toolNames, toolcontract.ToolCardLore)
			hasRecall := slices.Contains(direct.toolNames, toolcontract.ToolRecallHistory)
			hasMem := slices.Contains(direct.toolNames, toolcontract.ToolMemoryStore)
			hasUpdateVars := slices.Contains(direct.toolNames, toolcontract.ToolUpdateVars)
			if !hasUpdateVars {
				t.Fatalf("direct/%s: non-retrieval tool update_vars must remain declared", tc.name)
			}
			if hasCardLore != tc.wantRetrievalTools || hasRecall != tc.wantRetrievalTools || hasMem != tc.wantRetrievalTools {
				t.Fatalf("direct/%s: retrieval tools declared=(lore:%v recall:%v mem:%v), want %v",
					tc.name, hasCardLore, hasRecall, hasMem, tc.wantRetrievalTools)
			}

			piReq := runW9PiCapture(t, tc.ctrl, "w9_iso_p_"+tc.name)
			checkTags(t, "pi/"+tc.name, piReq.SystemPrompt+"\n"+piReq.TailContext, tc)
			if piReq.HasCardLore != tc.wantRetrievalTools || piReq.HasRecall != tc.wantRetrievalTools {
				t.Fatalf("pi/%s: HasCardLore=%v HasRecall=%v, want %v",
					tc.name, piReq.HasCardLore, piReq.HasRecall, tc.wantRetrievalTools)
			}
			if tc.wantRetrievalTools && len(piReq.DisabledTools) != 0 {
				t.Fatalf("pi/%s: expected empty DisabledTools, got %v", tc.name, piReq.DisabledTools)
			}
			if !tc.wantRetrievalTools && !slices.Contains(piReq.DisabledTools, toolcontract.ToolCardLore) {
				t.Fatalf("pi/%s: expected card_lore in DisabledTools, got %v", tc.name, piReq.DisabledTools)
			}
		})
	}
}

// TestW9ExperimentFourGroupsAndDefaultEquivalence verifies default (nil) == Group B
// byte-for-byte, and verifies the exact single-variable differences across A, B, C, D
// on both Direct and Pi RPC paths.
func TestW9ExperimentFourGroupsAndDefaultEquivalence(t *testing.T) {
	ctrlA, ok := ControlsForGroup(RecallGroupA)
	if !ok {
		t.Fatal("ControlsForGroup(A) failed")
	}
	ctrlB, ok := ControlsForGroup(RecallGroupB)
	if !ok {
		t.Fatal("ControlsForGroup(B) failed")
	}
	ctrlC, ok := ControlsForGroup(RecallGroupC)
	if !ok {
		t.Fatal("ControlsForGroup(C) failed")
	}
	ctrlD, ok := ControlsForGroup(RecallGroupD)
	if !ok {
		t.Fatal("ControlsForGroup(D) failed")
	}

	// Direct path comparison.
	dNil := runW9DirectCapture(t, nil, "w9_eq_direct")
	dB := runW9DirectCapture(t, &ctrlB, "w9_eq_direct")
	if dNil.rawBody != dB.rawBody {
		t.Fatalf("Direct default (nil) vs Group B payload drifted:\nnil=%s\nB=%s", dNil.rawBody, dB.rawBody)
	}

	dA := runW9DirectCapture(t, &ctrlA, "w9_eq_direct")
	dC := runW9DirectCapture(t, &ctrlC, "w9_eq_direct")
	dD := runW9DirectCapture(t, &ctrlD, "w9_eq_direct")

	// Group A: keyword ON, flashback/mem/title/retrieval OFF.
	if !strings.Contains(dA.allText, w9TagOptKeyword) {
		t.Fatal("Direct Group A missing optional keyword injection")
	}
	if strings.Contains(dA.allText, w9TagFlashback) || strings.Contains(dA.allText, w9TagMemPrefetch) || strings.Contains(dA.allText, w9TagDeferredTitle) {
		t.Fatal("Direct Group A leaked flashback, memory prefetch, or deferred title")
	}
	for _, rt := range toolcontract.RetrievalToolNames() {
		if slices.Contains(dA.toolNames, rt) {
			t.Fatalf("Direct Group A must not declare retrieval tool %q", rt)
		}
	}

	// Group C: all optional auto-injection OFF, neutral guide + retrieval tools ON, no short cue.
	if strings.Contains(dC.allText, w9TagOptKeyword) || strings.Contains(dC.allText, w9TagFlashback) || strings.Contains(dC.allText, w9TagMemPrefetch) || strings.Contains(dC.allText, w9TagDeferredTitle) {
		t.Fatal("Direct Group C leaked optional auto-injection or deferred title")
	}
	if !strings.Contains(dC.sysPrompt, "<agent_tools_guide>") {
		t.Fatal("Direct Group C missing neutral <agent_tools_guide>")
	}
	if strings.Contains(dC.allText, "<recall_short_cue>") {
		t.Fatal("Direct Group C must not contain <recall_short_cue>")
	}
	if !slices.Contains(dC.toolNames, toolcontract.ToolCardLore) || !slices.Contains(dC.toolNames, toolcontract.ToolRecallHistory) {
		t.Fatalf("Direct Group C missing retrieval tools: %v", dC.toolNames)
	}

	// Group D: identical to C except one visible short cue.
	if dC.sysPrompt != dD.sysPrompt {
		t.Fatal("Direct Group D system prompt must equal Group C system prompt")
	}
	if !slices.Equal(dC.toolNames, dD.toolNames) {
		t.Fatalf("Direct Group D tools %v must equal Group C tools %v", dD.toolNames, dC.toolNames)
	}
	if !strings.Contains(dD.allText, "<recall_short_cue>\n"+DefaultW9SyntheticShortCue+"\n</recall_short_cue>") {
		t.Fatal("Direct Group D missing expected synthetic short cue")
	}

	// Pi RPC path comparison.
	pNil := runW9PiCapture(t, nil, "w9_eq_pi")
	pB := runW9PiCapture(t, &ctrlB, "w9_eq_pi")
	if pNil.SystemPrompt != pB.SystemPrompt || pNil.TailContext != pB.TailContext || pNil.HasCardLore != pB.HasCardLore || pNil.HasRecall != pB.HasRecall || len(pB.DisabledTools) != 0 {
		t.Fatalf("Pi RPC default (nil) vs Group B drifted")
	}
	pC := runW9PiCapture(t, &ctrlC, "w9_eq_pi")
	pD := runW9PiCapture(t, &ctrlD, "w9_eq_pi")
	if pC.SystemPrompt != pD.SystemPrompt {
		t.Fatal("Pi RPC Group D system prompt must equal Group C")
	}
	if pC.TailContext != "" {
		t.Fatalf("Pi RPC Group C expected empty tail context, got %q", pC.TailContext)
	}
	wantCueBlock := "<recall_short_cue>\n" + DefaultW9SyntheticShortCue + "\n</recall_short_cue>"
	if pD.TailContext != wantCueBlock {
		t.Fatalf("Pi RPC Group D tail=%q, want %q", pD.TailContext, wantCueBlock)
	}
}

// TestW9ExperimentGroupADisabledToolExecutionRejected verifies that even if a
// misbehaving upstream emits retrieval tool calls under Group A, execution fails
// closed and never returns lore/history/memory/workspace content.
func TestW9ExperimentGroupADisabledToolExecutionRejected(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, string(raw))
		step := len(reqs)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if step == 1 {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[`+
				`{"index":0,"id":"ga_1","function":{"name":"card_lore","arguments":"{\"query\":\"霜狼密令\"}"}},`+
				`{"index":1,"id":"ga_2","function":{"name":"recall_history","arguments":"{\"start_floor\":1,\"end_floor\":3}"}},`+
				`{"index":2,"id":"ga_3","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"霜狼密令\"}"}}`+
				`]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"A组拒绝查档完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9ExperimentCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType:        "openai",
		BaseURL:             srv.URL + "/v1",
		APIKey:              "fixture-only",
		DefaultModel:        "w9-synth",
		UserName:            "W9Tester",
		MagicContextEnabled: true,
		IdleRollupEnabled:   false,
		CacheTTLSeconds:     86400,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sid := "w9_group_a_reject"
	seedW9ExperimentSession(t, env.st, env.cardID, sid)

	ctrlA, _ := ControlsForGroup(RecallGroupA)
	if err := env.eng.RunTurn(WithRecallExperimentControls(ctx, ctrlA), sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn(A): %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	for _, secret := range []string{w9TagSecretLore, w9TagFlashback, w9TagMemPrefetch} {
		if strings.Contains(reqs[1], secret) {
			t.Fatalf("Group A follow-up packet leaked disabled tool content %q", secret)
		}
	}
	if !strings.Contains(reqs[1], "工具调用被拒绝") {
		t.Fatalf("Group A follow-up packet missing fail-closed rejection message")
	}
}

// TestW9ExperimentConcurrentGroupACNoCrossTalk proves per-turn context isolation
// by running Group A and Group C concurrently on the SAME Engine instance.
func TestW9ExperimentConcurrentGroupACNoCrossTalk(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	seenBySession := make(map[string]string)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		switch {
		case strings.Contains(body, "CONC_MARK_A_"):
			seenBySession["A"] = body
		case strings.Contains(body, "CONC_MARK_C_"):
			seenBySession["C"] = body
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"并发回合完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9ExperimentCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType:        "openai",
		BaseURL:             srv.URL + "/v1",
		APIKey:              "fixture-only",
		DefaultModel:        "w9-synth",
		UserName:            "W9Tester",
		MagicContextEnabled: true,
		IdleRollupEnabled:   false,
		CacheTTLSeconds:     86400,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	ctrlA, _ := ControlsForGroup(RecallGroupA)
	ctrlC, _ := ControlsForGroup(RecallGroupC)

	const rounds = 4
	for round := 0; round < rounds; round++ {
		sidA := fmt.Sprintf("w9_conc_a_%d", round)
		sidC := fmt.Sprintf("w9_conc_c_%d", round)
		seedW9ExperimentSession(t, env.st, env.cardID, sidA)
		seedW9ExperimentSession(t, env.st, env.cardID, sidC)
		if _, err := env.st.AppendTurn(ctx, sidA, "user", fmt.Sprintf("CONC_MARK_A_%d 霜狼密令", round), ""); err != nil {
			t.Fatalf("AppendTurn A: %v", err)
		}
		if _, err := env.st.AppendTurn(ctx, sidC, "user", fmt.Sprintf("CONC_MARK_C_%d 霜狼密令", round), ""); err != nil {
			t.Fatalf("AppendTurn C: %v", err)
		}

		mu.Lock()
		clear(seenBySession)
		mu.Unlock()

		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errCh <- env.eng.RunTurn(WithRecallExperimentControls(ctx, ctrlA), sidA, "", false, func(StreamEvent) {})
		}()
		go func() {
			defer wg.Done()
			<-start
			errCh <- env.eng.RunTurn(WithRecallExperimentControls(ctx, ctrlC), sidC, "", false, func(StreamEvent) {})
		}()
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("round %d concurrent RunTurn error: %v", round, err)
			}
		}

		mu.Lock()
		reqA := seenBySession["A"]
		reqC := seenBySession["C"]
		mu.Unlock()

		if !strings.Contains(reqA, w9TagOptKeyword) || strings.Contains(reqA, `"card_lore"`) {
			t.Fatalf("round %d Group A cross-talk detected: optKeyword=%v card_lore=%v",
				round, strings.Contains(reqA, w9TagOptKeyword), strings.Contains(reqA, `"card_lore"`))
		}
		if strings.Contains(reqC, w9TagOptKeyword) || !strings.Contains(reqC, `"card_lore"`) {
			t.Fatalf("round %d Group C cross-talk detected: optKeyword=%v card_lore=%v",
				round, strings.Contains(reqC, w9TagOptKeyword), strings.Contains(reqC, `"card_lore"`))
		}
	}
}

// TestW9ExperimentStrictViewNeverWeakened verifies RecallExperimentControls
// cannot weaken strict-view filtering and respects DisableRetrievalTools.
func TestW9ExperimentStrictViewNeverWeakened(t *testing.T) {
	ctx := context.Background()
	var reqBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		reqBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"严格视角实验完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "fixture-only",
		DefaultModel: "w9-synth",
		UserName:     w9SVUserName,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sid := "w9_sv_exp_isolation"
	seedW9StrictScene(t, env.st, env.cardID, sid)

	ctrlA, _ := ControlsForGroup(RecallGroupA)
	runCtx := WithTurnView(ctx, TurnView{
		Present:        []string{"messenger"},
		Strict:         true,
		AllowRetrieval: true,
	})
	runCtx = WithRecallExperimentControls(runCtx, ctrlA)
	if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn strict+A: %v", err)
	}
	for _, secret := range []string{w9SVPrivTitleSecret, w9SVPrivLore, w9SVPrivSpeech, w9SVPrivMemory, w9SVUserName} {
		if strings.Contains(reqBody, secret) {
			t.Fatalf("strict view + Group A leaked forbidden marker %q", secret)
		}
	}
	if strings.Contains(reqBody, `"card_lore"`) || strings.Contains(reqBody, `"recall_history"`) {
		t.Fatalf("strict view + Group A must not declare retrieval tools")
	}
}
