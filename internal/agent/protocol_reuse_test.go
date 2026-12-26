package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type protocolReuseFixture struct {
	st     *store.Store
	eng    *Engine
	cardID string
}

func newProtocolReuseFixture(t *testing.T, baseURL string, model string) *protocolReuseFixture {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "perf1.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "档案馆守门人",
			"description": "负责协助玩家查阅档案馆设定条目。",
			"first_mes":   "欢迎来到档案馆。",
			"character_book": map[string]any{
				"entries": []any{
					map[string]any{
						"id":      1,
						"comment": "旧徽章档案",
						"keys":    []string{"旧徽章"},
						"enabled": true,
						"content": "旧徽章背面刻着『星港七号泊位』。",
					},
					map[string]any{
						"id":      2,
						"comment": "泊位日志",
						"keys":    []string{"星港七号泊位"},
						"enabled": true,
						"content": "七号泊位在十年前停靠过『银翼号』。",
					},
					map[string]any{
						"id":      3,
						"comment": "银翼号密约",
						"keys":    []string{"银翼号"},
						"enabled": true,
						"content": "银翼号船长留下的承诺暗号是『北极星不灭』。",
					},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(tmp, "archivist.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(context.Background(), summaries); err != nil {
		t.Fatalf("upsert cards: %v", err)
	}

	if _, err := st.SaveSettings(context.Background(), store.AppSettings{
		ProviderType: "openai",
		RuntimeMode:  "direct",
		BaseURL:      baseURL + "/v1",
		APIKey:       "sk-loopback-test",
		DefaultModel: model,
		UserName:     "调查员",
		Temperature:  0.2,
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	eng := newLoopbackTestEngine(st)
	return &protocolReuseFixture{
		st:     st,
		eng:    eng,
		cardID: summaries[0].ID,
	}
}

func (f *protocolReuseFixture) createSessionWithUserTurn(t *testing.T, sessionID, userMsg string) *store.Session {
	t.Helper()
	sess, err := f.st.CreateSession(context.Background(), sessionID, f.cardID, "PERF-1测试", "欢迎来到档案馆。", "{}")
	if err != nil {
		t.Fatalf("create session %s: %v", sessionID, err)
	}
	if _, err := f.st.AppendTurn(context.Background(), sess.ID, "user", userMsg, ""); err != nil {
		t.Fatalf("append user turn %s: %v", sessionID, err)
	}
	return sess
}

func writeChatToolCallSSE(w http.ResponseWriter, callID, name, argsJSON string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	payload, _ := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{
						map[string]any{
							"index": 0,
							"id":    callID,
							"function": map[string]any{
								"name":      name,
								"arguments": argsJSON,
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
		"usage": map[string]any{
			"prompt_tokens": 120,
		},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	if flusher != nil {
		flusher.Flush()
	}
}

func writeChatFinalTextSSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	payload, _ := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta":         map[string]any{"content": text},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens": 200,
		},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	if flusher != nil {
		flusher.Flush()
	}
}

func writeResponsesToolCallSSE(w http.ResponseWriter, callID, name, argsJSON string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	itemEv, _ := json.Marshal(map[string]any{
		"type": "response.output_item.done",
		"item": map[string]any{
			"type":      "function_call",
			"call_id":   callID,
			"name":      name,
			"arguments": argsJSON,
		},
	})
	doneEv, _ := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"status": "completed",
			"usage": map[string]any{
				"input_tokens": 120,
			},
		},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", itemEv, doneEv)
	if flusher != nil {
		flusher.Flush()
	}
}

func writeResponsesFinalTextSSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	deltaEv, _ := json.Marshal(map[string]any{
		"type":  "response.output_text.delta",
		"delta": text,
	})
	doneEv, _ := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"status": "completed",
			"usage": map[string]any{
				"input_tokens": 200,
			},
		},
	})
	fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", deltaEv, doneEv)
	if flusher != nil {
		flusher.Flush()
	}
}

const perf1ExpectedFinalProse = "查明结果：旧徽章对应星港七号泊位，十年前停靠的银翼号留下的承诺暗号是『北极星不灭』。"

func perf1ToolStepSpec(stepIdx int) (callID, argsJSON string) {
	switch stepIdx {
	case 1:
		return "call_lore_1", `{"query":"旧徽章"}`
	case 2:
		return "call_lore_2", `{"query":"星港七号泊位"}`
	case 3:
		return "call_lore_3", `{"query":"银翼号"}`
	default:
		return "", ""
	}
}

func TestDirectIntraTurnProtocolReuse_ResponsesOnly4StepToolLoop(t *testing.T) {
	var (
		chatCount      atomic.Int32
		responsesCount atomic.Int32
		mu             sync.Mutex
		seenToolInputs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatCount.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model is only supported in /v1/responses and not in /v1/chat/completions."}}`))
		case "/v1/responses":
			step := int(responsesCount.Add(1))
			mu.Lock()
			seenToolInputs = append(seenToolInputs, string(raw))
			mu.Unlock()
			if step <= 3 {
				cid, args := perf1ToolStepSpec(step)
				writeResponsesToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeResponsesFinalTextSSE(w, perf1ExpectedFinalProse)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "responses-only-model")
	sess := fix.createSessionWithUserTurn(t, "perf1_resp_only", "请顺着线索查清当年的承诺。")

	var (
		gotText     strings.Builder
		toolTraces  []string
		doneCount   int
		committedID int64
	)
	err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		switch ev.Type {
		case "delta":
			gotText.WriteString(ev.Delta)
		case "tool_trace":
			if ev.ToolName == "card_lore" {
				toolTraces = append(toolTraces, ev.ToolName)
			}
		case "done":
			doneCount++
			if ev.Turn != nil {
				committedID = ev.Turn.ID
			}
		}
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	gotChat := int(chatCount.Load())
	gotResp := int(responsesCount.Load())
	if gotChat != 1 || gotResp != 4 || gotChat+gotResp != 5 {
		t.Fatalf("HTTP attempt counts mismatch: got chat=%d responses=%d total=%d; want chat=1 responses=4 total=5", gotChat, gotResp, gotChat+gotResp)
	}
	if len(toolTraces) != 3 {
		t.Fatalf("expected 3 card_lore tool traces, got %d (%v)", len(toolTraces), toolTraces)
	}
	if gotText.String() != perf1ExpectedFinalProse {
		t.Fatalf("unexpected final text: got %q, want %q", gotText.String(), perf1ExpectedFinalProse)
	}
	if doneCount != 1 || committedID == 0 {
		t.Fatalf("expected exactly 1 committed assistant turn, got doneCount=%d turnID=%d", doneCount, committedID)
	}

	// Verify tool outputs were passed into subsequent Responses requests.
	mu.Lock()
	lastBody := seenToolInputs[len(seenToolInputs)-1]
	mu.Unlock()
	for _, want := range []string{"星港七号泊位", "银翼号", "北极星不灭"} {
		if !strings.Contains(lastBody, want) {
			t.Fatalf("expected step 4 request to contain prior tool output %q", want)
		}
	}

	// Verify single persisted assistant commit (first_mes + user + 1 assistant = 3 turns).
	turns, err := fix.st.ListTurns(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != 3 || turns[2].Role != "assistant" || turns[2].Content != perf1ExpectedFinalProse {
		t.Fatalf("unexpected persisted turns: count=%d last=%+v", len(turns), turns[len(turns)-1])
	}

	// Verify per-attempt usage accounting recorded all 5 HTTP attempts (1 chat error + 4 responses success).
	usageRows, err := fix.st.ListUsage(context.Background(), sess.ID, 20)
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(usageRows) != 5 {
		t.Fatalf("expected 5 usage attempt rows (1 chat + 4 responses), got %d", len(usageRows))
	}
	var ledgerChat, ledgerResp int
	for _, row := range usageRows {
		switch row.Protocol {
		case "chat":
			ledgerChat++
		case "responses":
			ledgerResp++
		}
	}
	if ledgerChat != 1 || ledgerResp != 4 {
		t.Fatalf("unexpected usage ledger protocol split: chat=%d responses=%d, want 1 and 4", ledgerChat, ledgerResp)
	}
}

func TestDirectIntraTurnProtocolReuse_NormalChat4StepControl(t *testing.T) {
	var (
		chatCount      atomic.Int32
		responsesCount atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			step := int(chatCount.Add(1))
			if step <= 3 {
				cid, args := perf1ToolStepSpec(step)
				writeChatToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeChatFinalTextSSE(w, perf1ExpectedFinalProse)
		case "/v1/responses":
			responsesCount.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "chat-supported-model")
	sess := fix.createSessionWithUserTurn(t, "perf1_chat_ctrl", "请顺着线索查清当年的承诺。")

	var gotText strings.Builder
	var toolTraces int
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			gotText.WriteString(ev.Delta)
		}
		if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
			toolTraces++
		}
	}); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	if gotChat, gotResp := int(chatCount.Load()), int(responsesCount.Load()); gotChat != 4 || gotResp != 0 {
		t.Fatalf("expected chat=4 responses=0, got chat=%d responses=%d", gotChat, gotResp)
	}
	if toolTraces != 3 || gotText.String() != perf1ExpectedFinalProse {
		t.Fatalf("unexpected control outcome: tools=%d text=%q", toolTraces, gotText.String())
	}
	turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
	if len(turns) != 3 {
		t.Fatalf("expected 3 total turns (1 new assistant commit), got %d", len(turns))
	}
}

func TestDirectIntraTurnProtocolReuse_FreshTurnReprobesChat(t *testing.T) {
	var (
		mu             sync.Mutex
		turnPhase      int // 1: responses-only, 2: chat-supported, 3: responses-only again
		chatCount      int
		responsesCount int
		firstPath      string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		phase := turnPhase
		if firstPath == "" {
			firstPath = r.URL.Path
		}
		if r.URL.Path == "/v1/chat/completions" {
			chatCount++
			step := chatCount
			mu.Unlock()
			if phase == 2 {
				if step <= 3 {
					cid, args := perf1ToolStepSpec(step)
					writeChatToolCallSSE(w, cid, "card_lore", args)
					return
				}
				writeChatFinalTextSSE(w, "第二回合通过 Chat 完成。")
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Use /v1/responses for this model"}}`))
			return
		}
		if r.URL.Path == "/v1/responses" {
			responsesCount++
			step := responsesCount
			mu.Unlock()
			if step <= 3 {
				cid, args := perf1ToolStepSpec(step)
				writeResponsesToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeResponsesFinalTextSSE(w, perf1ExpectedFinalProse)
			return
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "dynamic-model")
	sess := fix.createSessionWithUserTurn(t, "perf1_fresh_turn", "第一回合提问")

	// Turn 1: Responses-only -> 1 Chat + 4 Responses = 5.
	mu.Lock()
	turnPhase = 1
	mu.Unlock()
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	mu.Lock()
	if firstPath != "/v1/chat/completions" || chatCount != 1 || responsesCount != 4 {
		t.Fatalf("turn 1 mismatch: firstPath=%s chat=%d responses=%d", firstPath, chatCount, responsesCount)
	}
	// Reset counters for Turn 2 where upstream now supports Chat Completions.
	turnPhase, chatCount, responsesCount, firstPath = 2, 0, 0, ""
	mu.Unlock()

	if _, err := fix.st.AppendTurn(context.Background(), sess.ID, "user", "第二回合提问", ""); err != nil {
		t.Fatalf("append turn 2: %v", err)
	}
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	mu.Lock()
	if firstPath != "/v1/chat/completions" || chatCount != 4 || responsesCount != 0 {
		t.Fatalf("turn 2 must re-probe /chat/completions and not reuse turn 1 protocol: firstPath=%s chat=%d responses=%d", firstPath, chatCount, responsesCount)
	}
	// Reset counters for Turn 3 where upstream is Responses-only again.
	turnPhase, chatCount, responsesCount, firstPath = 3, 0, 0, ""
	mu.Unlock()

	if _, err := fix.st.AppendTurn(context.Background(), sess.ID, "user", "第三回合提问", ""); err != nil {
		t.Fatalf("append turn 3: %v", err)
	}
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	mu.Lock()
	if firstPath != "/v1/chat/completions" || chatCount != 1 || responsesCount != 4 {
		t.Fatalf("turn 3 mismatch: firstPath=%s chat=%d responses=%d", firstPath, chatCount, responsesCount)
	}
	mu.Unlock()
}

func TestDirectIntraTurnProtocolReuse_ConcurrentSessionsIsolated(t *testing.T) {
	var (
		mu          sync.Mutex
		chatByModel = map[string]int{}
		respByModel = map[string]int{}
		aStep0Done  = make(chan struct{})
		aStep0Once  sync.Once
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)

		switch r.URL.Path {
		case "/v1/chat/completions":
			mu.Lock()
			chatByModel[model]++
			step := chatByModel[model]
			mu.Unlock()
			if model == "model-responses-only" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"model requires /v1/responses"}}`))
				return
			}
			// Wait until session A has already switched to /v1/responses before session B finishes step 0.
			if step == 1 {
				<-aStep0Done
			}
			if step <= 3 {
				cid, args := perf1ToolStepSpec(step)
				writeChatToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeChatFinalTextSSE(w, "Chat 会话正常完成。")
		case "/v1/responses":
			mu.Lock()
			respByModel[model]++
			step := respByModel[model]
			mu.Unlock()
			if model != "model-responses-only" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if step == 1 {
				aStep0Once.Do(func() { close(aStep0Done) })
			}
			if step <= 3 {
				cid, args := perf1ToolStepSpec(step)
				writeResponsesToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeResponsesFinalTextSSE(w, "Responses 会话正常完成。")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "default-model")
	sessA := fix.createSessionWithUserTurn(t, "perf1_conc_a", "会话 A 查询")
	sessB := fix.createSessionWithUserTurn(t, "perf1_conc_b", "会话 B 查询")

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := fix.eng.RunTurn(context.Background(), sessA.ID, "model-responses-only", false, func(StreamEvent) {}); err != nil {
			errCh <- fmt.Errorf("session A: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := fix.eng.RunTurn(context.Background(), sessB.ID, "model-chat-ok", false, func(StreamEvent) {}); err != nil {
			errCh <- fmt.Errorf("session B: %w", err)
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if chatByModel["model-responses-only"] != 1 || respByModel["model-responses-only"] != 4 {
		t.Fatalf("session A counts mismatch: chat=%d resp=%d, want 1 and 4", chatByModel["model-responses-only"], respByModel["model-responses-only"])
	}
	if chatByModel["model-chat-ok"] != 4 || respByModel["model-chat-ok"] != 0 {
		t.Fatalf("session B counts mismatch: chat=%d resp=%d, want 4 and 0", chatByModel["model-chat-ok"], respByModel["model-chat-ok"])
	}
}

func TestDirectIntraTurnProtocolReuse_SwitchFailureDoesNotStick(t *testing.T) {
	t.Run("responses_500_does_not_stick", func(t *testing.T) {
		var (
			chatCount atomic.Int32
			respCount atomic.Int32
			phase     atomic.Int32
		)
		phase.Store(1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatCount.Add(1)
				if phase.Load() == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"please use /v1/responses"}}`))
					return
				}
				writeChatFinalTextSSE(w, "第二次请求成功走 Chat。")
			case "/v1/responses":
				respCount.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"responses backend exploded"}}`))
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "flaky-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_switch_fail_500", "测试切换失败")
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err == nil {
			t.Fatal("expected turn 1 to fail when /v1/responses returns 500")
		}
		if chatCount.Load() != 1 || respCount.Load() != 1 {
			t.Fatalf("turn 1 expected chat=1 resp=1, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("failed turn must not commit assistant turn, got %d turns", len(turns))
		}

		phase.Store(2)
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("turn 2 should re-probe /chat/completions and succeed: %v", err)
		}
		if chatCount.Load() != 2 || respCount.Load() != 1 {
			t.Fatalf("turn 2 expected total chat=2 resp=1, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
	})

	t.Run("responses_tool_unsupported_falls_back_to_chat_no_tools", func(t *testing.T) {
		var (
			chatCount atomic.Int32
			respCount atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				n := chatCount.Add(1)
				if n == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"try /v1/responses"}}`))
					return
				}
				if _, hasTools := body["tools"]; hasTools {
					t.Errorf("expected tools to be omitted on fallback chat retry")
				}
				writeChatFinalTextSSE(w, "降级无工具 Chat 回复。")
			case "/v1/responses":
				respCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"HTTP 400: tool calling is not supported"}}`))
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "no-tools-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_switch_fail_notools", "测试降级")
		var got strings.Builder
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "delta" {
				got.WriteString(ev.Delta)
			}
		}); err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if chatCount.Load() != 2 || respCount.Load() != 1 {
			t.Fatalf("expected chat=2 resp=1, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		if got.String() != "降级无工具 Chat 回复。" {
			t.Fatalf("unexpected output: %q", got.String())
		}
	})
}

func TestDirectIntraTurnProtocolReuse_NormalUpstreamErrors(t *testing.T) {
	t.Run("step0_chat_500_no_fallback", func(t *testing.T) {
		var chatCount, respCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if r.URL.Path == "/v1/chat/completions" {
				chatCount.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream temporary failure"}}`))
				return
			}
			respCount.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "err-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_err_step0", "测试普通 500")
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err == nil {
			t.Fatal("expected error on HTTP 500")
		}
		if chatCount.Load() != 1 || respCount.Load() != 0 {
			t.Fatalf("expected chat=1 resp=0, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("expected no committed assistant turn, got %d turns", len(turns))
		}
	})

	t.Run("step1_responses_error_mentioning_responses_does_not_resend", func(t *testing.T) {
		var chatCount, respCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
			case "/v1/responses":
				n := respCount.Add(1)
				if n == 1 {
					writeResponsesToolCallSSE(w, "call_1", "card_lore", `{"query":"旧徽章"}`)
					return
				}
				// Even if the error text mentions "/v1/responses", step 1 is already on Responses and MUST NOT resend!
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"gateway error on /v1/responses"}}`))
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "err-resp-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_err_step1", "测试步骤 1 报错不重发")
		var toolCount int
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
				toolCount++
			}
		}); err == nil {
			t.Fatal("expected error on step 1 HTTP 502")
		}
		if chatCount.Load() != 1 || respCount.Load() != 2 {
			t.Fatalf("expected chat=1 resp=2 (no duplicate resend), got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		if toolCount != 1 {
			t.Fatalf("expected exactly 1 tool execution, got %d", toolCount)
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("expected no committed assistant turn, got %d turns", len(turns))
		}
	})
}

func TestDirectIntraTurnProtocolReuse_ToolUnsupportedFallback(t *testing.T) {
	var chatCount, respCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path == "/v1/responses" {
			respCount.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		n := chatCount.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"tools are not supported by this model"}}`))
			return
		}
		if _, hasTools := body["tools"]; hasTools {
			t.Errorf("expected tools omitted on retry")
		}
		writeChatFinalTextSSE(w, "无工具回退成功。")
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "chat-no-tools")
	sess := fix.createSessionWithUserTurn(t, "perf1_tool_unsupported", "测试工具不支持")
	var got strings.Builder
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			got.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if chatCount.Load() != 2 || respCount.Load() != 0 {
		t.Fatalf("expected chat=2 resp=0, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
	}
	if got.String() != "无工具回退成功。" {
		t.Fatalf("unexpected text: %q", got.String())
	}
}

func TestDirectIntraTurnProtocolReuse_ContextBudgetShrinkAndOverBudgetInterception(t *testing.T) {
	t.Run("reduce_after_responses_switch_still_reuses_responses", func(t *testing.T) {
		var chatCount, respCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
			case "/v1/responses":
				n := int(respCount.Add(1))
				if n == 1 {
					// Trigger provider context_length_exceeded -> reduce() shrinks optional recall tail and retries Responses.
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"too long"}}`))
					return
				}
				step := n - 1
				if step <= 3 {
					cid, args := perf1ToolStepSpec(step)
					writeResponsesToolCallSSE(w, cid, "card_lore", args)
					return
				}
				writeResponsesFinalTextSSE(w, perf1ExpectedFinalProse)
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "budget-resp-model")
		cfg, _ := fix.st.GetSettings(context.Background(), true)
		cfg.ContextWindow = 32768
		cfg.ContextRetry = true
		if _, err := fix.st.SaveSettings(context.Background(), cfg); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		sess := fix.createSessionWithUserTurn(t, "perf1_reduce_resp", "旧徽章线索查询")
		// Seed a long-term memory matching the user query so optional tail exists for reduce() to shrink.
		if _, err := fix.st.AddMemoryWithMeta(context.Background(), fix.cardID, "fact", "旧徽章相关的冗长可选记忆 "+strings.Repeat("记", 120), sess.ID, 0, 5, 1.0); err != nil {
			t.Fatalf("AddMemoryWithMeta: %v", err)
		}

		var sawReduce bool
		var gotText strings.Builder
		if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && ev.ToolName == "context_reduce" {
				sawReduce = true
			}
			if ev.Type == "delta" {
				gotText.WriteString(ev.Delta)
			}
		}); err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if !sawReduce {
			t.Fatal("expected context_reduce trace after provider overflow")
		}
		// Step 0: 1 Chat + 1 Responses (overflow) + 1 Responses (reduced retry) = 1 Chat + 2 Responses.
		// Steps 1..3: 3 Responses reused directly -> total 1 Chat + 5 Responses = 6.
		if chatCount.Load() != 1 || respCount.Load() != 5 {
			t.Fatalf("expected chat=1 resp=5, got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		if gotText.String() != perf1ExpectedFinalProse {
			t.Fatalf("unexpected prose: %q", gotText.String())
		}
	})

	t.Run("over_budget_preflight_intercepts_before_http", func(t *testing.T) {
		var totalHTTP atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalHTTP.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "small-window-model")
		cfg, _ := fix.st.GetSettings(context.Background(), true)
		cfg.ContextWindow = 2048
		cfg.ContextRetry = false
		if _, err := fix.st.SaveSettings(context.Background(), cfg); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		sess := fix.createSessionWithUserTurn(t, "perf1_over_budget", strings.Repeat("超长剧情输入", 2000))
		err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {})
		if !errors.Is(err, contextbudget.ErrLocal) {
			t.Fatalf("expected contextbudget.ErrLocal, got %v", err)
		}
		if totalHTTP.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests on local over-budget interception, got %d", totalHTTP.Load())
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("expected no committed assistant turn, got %d turns", len(turns))
		}
	})
}

func TestDirectIntraTurnProtocolReuse_MidStreamDisconnectAfterPartialOutput(t *testing.T) {
	var chatCount, respCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatCount.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
		case "/v1/responses":
			step := int(respCount.Add(1))
			if step <= 2 {
				cid, args := perf1ToolStepSpec(step)
				writeResponsesToolCallSSE(w, cid, "card_lore", args)
				return
			}
			// Step 2 (3rd Responses attempt): emit partial text delta, then disconnect without response.completed.
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"半截输出内容"}`)
			fmt.Fprintln(w)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "disconnect-model")
	sess := fix.createSessionWithUserTurn(t, "perf1_disconnect", "测试断流")

	var toolCount int
	var gotPartial strings.Builder
	err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
			toolCount++
		}
		if ev.Type == "delta" {
			gotPartial.WriteString(ev.Delta)
		}
	})
	if err == nil {
		t.Fatal("expected error on mid-stream disconnect")
	}
	if chatCount.Load() != 1 || respCount.Load() != 3 {
		t.Fatalf("expected chat=1 resp=3 (no extra resends), got chat=%d resp=%d", chatCount.Load(), respCount.Load())
	}
	if toolCount != 2 {
		t.Fatalf("expected exactly 2 tool executions (no duplicates), got %d", toolCount)
	}
	if !strings.Contains(gotPartial.String(), "半截输出内容") {
		t.Fatalf("expected partial delta observed before disconnect, got %q", gotPartial.String())
	}
	turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
	if len(turns) != 2 {
		t.Fatalf("mid-stream disconnect must not commit partial assistant turn, got %d turns", len(turns))
	}
}

func TestDirectIntraTurnProtocolReuse_ContextCancellation(t *testing.T) {
	var chatCount, respCount atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatCount.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
		case "/v1/responses":
			step := int(respCount.Add(1))
			if step <= 2 {
				cid, args := perf1ToolStepSpec(step)
				writeResponsesToolCallSSE(w, cid, "card_lore", args)
				return
			}
			writeResponsesFinalTextSSE(w, "不应到达此处")
		}
	}))
	defer srv.Close()

	fix := newProtocolReuseFixture(t, srv.URL, "cancel-model")
	sess := fix.createSessionWithUserTurn(t, "perf1_cancel", "测试取消")

	var toolCount int
	err := fix.eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
			toolCount++
			if toolCount == 2 {
				// Cancel right after step 1 tool completes, before step 2 HTTP attempt.
				cancel()
			}
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if chatCount.Load() != 1 || respCount.Load() != 2 {
		t.Fatalf("expected chat=1 resp=2 (step 2 aborted before HTTP), got chat=%d resp=%d", chatCount.Load(), respCount.Load())
	}
	if toolCount != 2 {
		t.Fatalf("expected 2 tool executions before cancel, got %d", toolCount)
	}
	turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
	if len(turns) != 2 {
		t.Fatalf("cancelled turn must not commit, got %d turns", len(turns))
	}
}

func TestDirectIntraTurnProtocolReuse_PermissionRevocation(t *testing.T) {
	t.Run("revoked_before_tool_execution", func(t *testing.T) {
		var chatCount, respCount atomic.Int32
		var revoked atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
			case "/v1/responses":
				respCount.Add(1)
				// Revoke approval right as step 0 tool call returns.
				revoked.Store(true)
				writeResponsesToolCallSSE(w, "call_1", "card_lore", `{"query":"旧徽章"}`)
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "revoke-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_revoke_before_tool", "测试撤权")
		ctx := withTurnApprovalCheck(context.Background(), func() error {
			if revoked.Load() {
				return errors.New("approval revoked by user")
			}
			return nil
		})

		var toolCount int
		err := fix.eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
				toolCount++
			}
		})
		if err == nil || !strings.Contains(err.Error(), "approval revoked by user") {
			t.Fatalf("expected approval revocation error, got %v", err)
		}
		if chatCount.Load() != 1 || respCount.Load() != 1 {
			t.Fatalf("expected chat=1 resp=1 (no extra resends), got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		if toolCount != 0 {
			t.Fatalf("expected 0 tool executions after revocation, got %d", toolCount)
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("revoked turn must not commit, got %d turns", len(turns))
		}
	})

	t.Run("revoked_before_step1_http_attempt", func(t *testing.T) {
		var chatCount, respCount atomic.Int32
		var revoked atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"use /v1/responses"}}`))
			case "/v1/responses":
				step := int(respCount.Add(1))
				if step == 1 {
					writeResponsesToolCallSSE(w, "call_1", "card_lore", `{"query":"旧徽章"}`)
					return
				}
				writeResponsesFinalTextSSE(w, "不应到达此处")
			}
		}))
		defer srv.Close()

		fix := newProtocolReuseFixture(t, srv.URL, "revoke-step1-model")
		sess := fix.createSessionWithUserTurn(t, "perf1_revoke_step1", "测试步骤 1 前撤权")
		ctx := withTurnApprovalCheck(context.Background(), func() error {
			if revoked.Load() {
				return errors.New("approval revoked before step 1")
			}
			return nil
		})

		var toolCount int
		err := fix.eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
			if ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
				toolCount++
				revoked.Store(true)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "approval revoked before step 1") {
			t.Fatalf("expected approval revocation error, got %v", err)
		}
		if chatCount.Load() != 1 || respCount.Load() != 1 {
			t.Fatalf("expected chat=1 resp=1 (step 1 blocked before HTTP), got chat=%d resp=%d", chatCount.Load(), respCount.Load())
		}
		if toolCount != 1 {
			t.Fatalf("expected 1 tool execution before revocation, got %d", toolCount)
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("revoked turn must not commit, got %d turns", len(turns))
		}
	})
}
