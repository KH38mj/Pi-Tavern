package agent

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestDirectAndPiHostTurnInputsPreserveSameFrozenContext(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "parity.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name":        "请求对照卡",
			"description": "稳定角色设定",
			"first_mes":   "你好",
		},
	})
	if err := os.WriteFile(filepath.Join(tmp, "parity.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, summaries[0].ID, "fact", "蓝灯笼的秘密藏在钟楼", "seed_session", 0, 80, 0.9); err != nil {
		t.Fatalf("AddMemoryWithMeta: %v", err)
	}

	var directBodies []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		directBodies = append(directBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		txt := "direct reply"
		if len(directBodies) > 1 {
			txt = "direct reply 2"
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"%s\"}}]}\n\ndata: [DONE]\n\n", txt)
		flusher.Flush()
	}))
	defer upstream.Close()

	settings := store.AppSettings{
		RuntimeMode: "direct", ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "mock-model", UserName: "玩家", Temperature: 0.7,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	stateJSON := `{"images":[{"mimeType":"image/png","data":"aW1hZ2U=","name":"clue.png"}]}`
	makeSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "请求对照", "你好", `{"affinity":5}`)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", id, err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "蓝灯笼的秘密是什么？", stateJSON); err != nil {
			t.Fatalf("AppendTurn %s: %v", id, err)
		}
		return s
	}
	directSess := makeSession("s_parity_direct")
	piSess := makeSession("s_parity_pi")
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(pirpc.NewFakeRuntime())

	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}
	if len(directBodies) != 1 {
		t.Fatalf("direct captured requests = %d", len(directBodies))
	}

	// Second direct turn for prefix stability.
	if _, err := st.AppendTurn(ctx, directSess.ID, "user", "继续查钟楼", ""); err != nil {
		t.Fatalf("AppendTurn direct2: %v", err)
	}
	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct RunTurn 2: %v", err)
	}
	if len(directBodies) != 2 {
		t.Fatalf("direct captured requests after turn2 = %d", len(directBodies))
	}

	piSettings := settings
	piSettings.RuntimeMode = "pi_rpc"
	if _, err := st.SaveSettings(ctx, piSettings); err != nil {
		t.Fatalf("SaveSettings pi: %v", err)
	}
	fake := pirpc.NewFakeRuntime()
	var piReqs []pirpc.TurnRequest
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		piReqs = append(piReqs, req)
		txt := "pi reply"
		if len(piReqs) > 1 {
			txt = "pi reply 2"
		}
		return pirpc.TurnResult{FinalText: txt, ActiveModel: req.Model}, nil
	}
	eng.SetRuntime(fake)
	if err := eng.RunTurn(ctx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi RunTurn: %v", err)
	}
	if _, err := st.AppendTurn(ctx, piSess.ID, "user", "继续查钟楼", ""); err != nil {
		t.Fatalf("AppendTurn pi2: %v", err)
	}
	if err := eng.RunTurn(ctx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi RunTurn 2: %v", err)
	}
	if len(piReqs) != 2 {
		t.Fatalf("pi captured requests = %d", len(piReqs))
	}

	firstDirect := directBodies[0]
	directMsgs, _ := firstDirect["messages"].([]any)
	if len(directMsgs) < 3 {
		t.Fatalf("direct messages too short: %+v", directMsgs)
	}
	sys0, _ := directMsgs[0].(map[string]any)
	if sys0["role"] != "system" {
		t.Fatalf("first direct message not system: %+v", sys0)
	}
	directSystem := fmt.Sprint(sys0["content"])
	if directSystem != piReqs[0].SystemPrompt {
		t.Fatalf("system prompt diverged:\nDIRECT=%q\nPI=%q", directSystem, piReqs[0].SystemPrompt)
	}
	if !strings.Contains(piReqs[0].TailContext, "蓝灯笼的秘密藏在钟楼") {
		t.Fatalf("pi dynamic recall missing from TailContext: %q", piReqs[0].TailContext)
	}
	// Direct puts dynamic tail as a system message immediately before the newest user message.
	var directTail string
	for i, raw := range directMsgs {
		m, _ := raw.(map[string]any)
		if i > 0 && m["role"] == "system" {
			directTail = fmt.Sprint(m["content"])
		}
	}
	if !strings.Contains(directTail, "蓝灯笼的秘密藏在钟楼") {
		t.Fatalf("direct dynamic recall missing from payload: %+v", directMsgs)
	}
	if directTail != piReqs[0].TailContext {
		t.Fatalf("dynamic tail diverged:\nDIRECT=%q\nPI=%q", directTail, piReqs[0].TailContext)
	}
	if piReqs[0].UserMessage != "蓝灯笼的秘密是什么？" {
		t.Fatalf("pi user message mismatch: %q", piReqs[0].UserMessage)
	}
	if len(piReqs[0].UserImages) != 1 || piReqs[0].UserImages[0].Data != "aW1hZ2U=" || piReqs[0].UserImages[0].MimeType != "image/png" {
		t.Fatalf("pi user images mismatch: %+v", piReqs[0].UserImages)
	}
	// Direct payload carries the same image and the same history role/content before the tail.
	lastDirect, _ := directMsgs[len(directMsgs)-1].(map[string]any)
	directContentJSON, _ := json.Marshal(lastDirect["content"])
	if !strings.Contains(string(directContentJSON), "data:image/png;base64,aW1hZ2U=") || !strings.Contains(string(directContentJSON), "蓝灯笼的秘密是什么？") {
		t.Fatalf("direct last user message lost image/text: %s", string(directContentJSON))
	}
	if len(piReqs[0].HistoryMessages) != 1 || piReqs[0].HistoryMessages[0].Role != "assistant" || !strings.Contains(fmt.Sprint(piReqs[0].HistoryMessages[0].Content), "你好") {
		t.Fatalf("pi history mismatch: %+v", piReqs[0].HistoryMessages)
	}
	histDirect, _ := directMsgs[1].(map[string]any)
	if histDirect["role"] != "assistant" || !strings.Contains(fmt.Sprint(histDirect["content"]), "你好") {
		t.Fatalf("direct history mismatch: %+v", histDirect)
	}

	// Prefix stability: system prompt stays byte-identical across turns in both paths.
	secondDirect := directBodies[1]
	msgs2, _ := secondDirect["messages"].([]any)
	sys2, _ := msgs2[0].(map[string]any)
	if fmt.Sprint(sys2["content"]) != directSystem {
		t.Fatalf("direct system prompt changed between turns")
	}
	if piReqs[1].SystemPrompt != piReqs[0].SystemPrompt {
		t.Fatalf("pi system prompt changed between turns")
	}
	if len(piReqs[1].HistoryMessages) <= len(piReqs[0].HistoryMessages) {
		t.Fatalf("pi history did not grow append-only: %d -> %d", len(piReqs[0].HistoryMessages), len(piReqs[1].HistoryMessages))
	}
	// The first turn's history entry remains the same prefix in turn two.
	if piReqs[1].HistoryMessages[0].Role != piReqs[0].HistoryMessages[0].Role || fmt.Sprint(piReqs[1].HistoryMessages[0].Content) != fmt.Sprint(piReqs[0].HistoryMessages[0].Content) {
		t.Fatalf("pi history prefix changed between turns: %+v vs %+v", piReqs[0].HistoryMessages[0], piReqs[1].HistoryMessages[0])
	}
	if len(msgs2) <= len(directMsgs) {
		t.Fatalf("direct messages did not grow append-only: %d -> %d", len(directMsgs), len(msgs2))
	}
	firstHist2, _ := msgs2[1].(map[string]any)
	if firstHist2["role"] != histDirect["role"] || fmt.Sprint(firstHist2["content"]) != fmt.Sprint(histDirect["content"]) {
		t.Fatalf("direct history prefix changed between turns: %+v vs %+v", histDirect, firstHist2)
	}
}
