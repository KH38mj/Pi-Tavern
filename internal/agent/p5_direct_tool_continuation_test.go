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
	"github.com/pi-tavern/pi-tavern/internal/gateway"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type p5Fixture struct {
	st     *store.Store
	eng    *Engine
	cardID string
}

func newP5Fixture(t *testing.T, providerType, baseURL, model string) *p5Fixture {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p5.db"))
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
	if err := os.WriteFile(filepath.Join(tmp, "archivist.json"), cardBytes, 0o644); err != nil {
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
		ProviderType: providerType,
		RuntimeMode:  "direct",
		BaseURL:      baseURL,
		APIKey:       "sk-p5-loopback-fixture",
		DefaultModel: model,
		UserName:     "调查员",
		Temperature:  0.2,
	}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	return &p5Fixture{
		st:     st,
		eng:    newLoopbackTestEngine(st),
		cardID: summaries[0].ID,
	}
}

func (f *p5Fixture) createSession(t *testing.T, sessionID, userMsg string) *store.Session {
	t.Helper()
	sess, err := f.st.CreateSession(context.Background(), sessionID, f.cardID, "P5直连工具续轮", "欢迎来到档案馆。", "{}")
	if err != nil {
		t.Fatalf("create session %s: %v", sessionID, err)
	}
	if _, err := f.st.AppendTurn(context.Background(), sess.ID, "user", userMsg, ""); err != nil {
		t.Fatalf("append user turn %s: %v", sessionID, err)
	}
	return sess
}

func writeGeminiSSEChunks(w http.ResponseWriter, chunks []map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, ch := range chunks {
		raw, _ := json.Marshal(ch)
		fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func assertNoTransientLeak(t *testing.T, st *store.Store, sessionID string, events []StreamEvent, forbidden []string) {
	t.Helper()
	turns, err := st.ListTurns(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	for _, token := range forbidden {
		if token == "" {
			continue
		}
		for _, ev := range events {
			raw, _ := json.Marshal(ev)
			if strings.Contains(string(raw), token) {
				t.Fatalf("StreamEvent leaked transient %q: %s", token, string(raw))
			}
		}
		for _, turn := range turns {
			if strings.Contains(turn.Content, token) {
				t.Fatalf("Turn.Content leaked transient %q: %q", token, turn.Content)
			}
			if strings.Contains(turn.StateJSON, token) {
				t.Fatalf("Turn.StateJSON leaked transient %q: %s", token, turn.StateJSON)
			}
		}
	}
}

// TestP5GeminiThoughtSignatureSingleAndMultiTurn reproduces and verifies Gemini
// thoughtSignature preservation across single-step and multi-step tool continuations,
// including original segment ordering (thought + text + functionCall) and strict hygiene.
func TestP5GeminiThoughtSignatureSingleAndMultiTurn(t *testing.T) {
	const (
		sigThought1 = "opaque-sig-thought-step1-v1=="
		sigCall1    = "opaque-sig-call-step1-v1=="
		sigCall2    = "opaque-sig-call-step2-v1=="
		hiddenThink = "SECRET_GEMINI_THOUGHT_DO_NOT_LEAK"
	)

	var (
		reqNum atomic.Int32
		mu     sync.Mutex
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()

		n := reqNum.Add(1)
		switch n {
		case 1:
			// Stream thought in 2 chunks (signature on 2nd), then visible text, then signed functionCall.
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{"text": hiddenThink[:12], "thought": true},
							},
						},
					}},
				},
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{"text": hiddenThink[12:], "thought": true, "thoughtSignature": sigThought1},
								map[string]any{"text": "先查旧徽章。"},
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "旧徽章"},
									},
									"thoughtSignature": sigCall1,
								},
							},
						},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 100},
				},
			})
		case 2:
			// Strictly validate step 1 model parts order & thoughtSignatures.
			contents, _ := body["contents"].([]any)
			var modelParts []any
			for i := len(contents) - 1; i >= 0; i-- {
				c, _ := contents[i].(map[string]any)
				if c["role"] == "model" {
					modelParts, _ = c["parts"].([]any)
					break
				}
			}
			if len(modelParts) != 3 {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"missing or misaligned Gemini model parts: got %d want 3"}}`, len(modelParts)), http.StatusBadRequest)
				return
			}
			p0, _ := modelParts[0].(map[string]any)
			p1, _ := modelParts[1].(map[string]any)
			p2, _ := modelParts[2].(map[string]any)
			if p0["thought"] != true || p0["text"] != hiddenThink || p0["thoughtSignature"] != sigThought1 {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"misaligned thought part: %v"}}`, p0), http.StatusBadRequest)
				return
			}
			if p1["text"] != "先查旧徽章。" || p1["thoughtSignature"] != nil {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"misaligned text part: %v"}}`, p1), http.StatusBadRequest)
				return
			}
			fc, _ := p2["functionCall"].(map[string]any)
			if fc["name"] != "card_lore" || p2["thoughtSignature"] != sigCall1 {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"missing or misaligned thoughtSignature on functionCall: %v"}}`, p2), http.StatusBadRequest)
				return
			}
			// Return a second tool call with a distinct thoughtSignature.
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "星港七号泊位"},
									},
									"thoughtSignature": sigCall2,
								},
							},
						},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 140},
				},
			})
		case 3:
			// Validate BOTH step 1 and step 2 model turns retained their own thoughtSignatures.
			contents, _ := body["contents"].([]any)
			var modelTurns [][]any
			for _, rawC := range contents {
				c, _ := rawC.(map[string]any)
				if c["role"] == "model" {
					parts, _ := c["parts"].([]any)
					modelTurns = append(modelTurns, parts)
				}
			}
			if len(modelTurns) < 2 {
				http.Error(w, `{"error":{"message":"missing multi-turn model history"}}`, http.StatusBadRequest)
				return
			}
			prevStep := modelTurns[len(modelTurns)-2]
			lastStep := modelTurns[len(modelTurns)-1]
			if len(prevStep) != 3 || prevStep[2].(map[string]any)["thoughtSignature"] != sigCall1 {
				http.Error(w, `{"error":{"message":"step 1 thoughtSignature lost on step 3"}}`, http.StatusBadRequest)
				return
			}
			if len(lastStep) != 1 || lastStep[0].(map[string]any)["thoughtSignature"] != sigCall2 {
				http.Error(w, `{"error":{"message":"step 2 thoughtSignature missing or misaligned"}}`, http.StatusBadRequest)
				return
			}
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "已查明：星港七号泊位停靠过银翼号。"}},
						},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 180},
				},
			})
		default:
			http.Error(w, `{"error":{"message":"unexpected extra Gemini request"}}`, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
	sess := fix.createSession(t, "s_p5_gemini_multi", "查一下旧徽章和泊位日志")

	var events []StreamEvent
	err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Gemini multi-turn thoughtSignature continuation failed: %v", err)
	}
	if reqNum.Load() != 3 {
		t.Fatalf("expected 3 Gemini requests, got %d", reqNum.Load())
	}

	turns, err := fix.st.ListTurns(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != 3 { // greeting + user + 1 assistant
		t.Fatalf("expected 3 turns (1 committed assistant), got %d", len(turns))
	}
	if !strings.Contains(turns[2].Content, "星港七号泊位停靠过银翼号") {
		t.Fatalf("unexpected committed content: %q", turns[2].Content)
	}
	assertNoTransientLeak(t, fix.st, sess.ID, events, []string{sigThought1, sigCall1, sigCall2, hiddenThink})
}

// TestP5GeminiParallelSameNameCallsAndUnsigned verifies same-name parallel tool calls
// preserve exact order, signature ownership (signed first call + unsigned second call),
// grouped functionResponse order, and never forge missing signatures.
func TestP5GeminiParallelSameNameCallsAndUnsigned(t *testing.T) {
	const sigFirstOnly = "opaque-sig-parallel-first-only=="

	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		n := reqNum.Add(1)
		switch n {
		case 1:
			// Parallel same-name calls: first has thoughtSignature, second is unsigned (standard Gemini parallel FC pattern).
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "旧徽章"},
									},
									"thoughtSignature": sigFirstOnly,
								},
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "银翼号"},
									},
								},
							},
						},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 90},
				},
			})
		case 2:
			contents, _ := body["contents"].([]any)
			if len(contents) < 2 {
				http.Error(w, `{"error":{"message":"too few contents"}}`, http.StatusBadRequest)
				return
			}
			modelTurn, _ := contents[len(contents)-2].(map[string]any)
			userRespTurn, _ := contents[len(contents)-1].(map[string]any)
			if modelTurn["role"] != "model" || userRespTurn["role"] != "user" {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"expected model then grouped user functionResponses, got %v -> %v"}}`, modelTurn["role"], userRespTurn["role"]), http.StatusBadRequest)
				return
			}
			mParts, _ := modelTurn["parts"].([]any)
			if len(mParts) != 2 {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"expected 2 parallel functionCall parts, got %d"}}`, len(mParts)), http.StatusBadRequest)
				return
			}
			p0, _ := mParts[0].(map[string]any)
			p1, _ := mParts[1].(map[string]any)
			if p0["thoughtSignature"] != sigFirstOnly {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"first parallel call missing thoughtSignature: %v"}}`, p0), http.StatusBadRequest)
				return
			}
			if _, forged := p1["thoughtSignature"]; forged {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"second parallel call forged thoughtSignature: %v"}}`, p1), http.StatusBadRequest)
				return
			}
			fc0, _ := p0["functionCall"].(map[string]any)
			fc1, _ := p1["functionCall"].(map[string]any)
			if fc0["args"].(map[string]any)["query"] != "旧徽章" || fc1["args"].(map[string]any)["query"] != "银翼号" {
				http.Error(w, `{"error":{"message":"parallel same-name call order corrupted"}}`, http.StatusBadRequest)
				return
			}
			// Grouped functionResponses in exact call order.
			uParts, _ := userRespTurn["parts"].([]any)
			if len(uParts) != 2 {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"expected 2 grouped functionResponse parts in single user turn, got %d"}}`, len(uParts)), http.StatusBadRequest)
				return
			}
			r0 := uParts[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["result"].(string)
			r1 := uParts[1].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["result"].(string)
			if !strings.Contains(r0, "星港七号泊位") || !strings.Contains(r1, "北极星不灭") {
				http.Error(w, fmt.Sprintf(`{"error":{"message":"parallel functionResponse order mismatch: r0=%q r1=%q"}}`, r0, r1), http.StatusBadRequest)
				return
			}
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "并行查询完成：星港七号泊位与北极星不灭。"}},
						},
						"finishReason": "STOP",
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 150},
				},
			})
		default:
			http.Error(w, `{"error":{"message":"unexpected request"}}`, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
	sess := fix.createSession(t, "s_p5_gemini_parallel", "同时查旧徽章和银翼号")

	var events []StreamEvent
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("Gemini parallel same-name tool continuation failed: %v", err)
	}
	assertNoTransientLeak(t, fix.st, sess.ID, events, []string{sigFirstOnly})
}

// TestP5GeminiUnsignedToolCallNeverForgesSignature ensures unsigned Gemini tool calls
// stay completely unsigned in continuation requests.
func TestP5GeminiUnsignedToolCallNeverForgesSignature(t *testing.T) {
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := reqNum.Add(1)
		switch n {
		case 1:
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "旧徽章"},
									},
								},
							},
						},
						"finishReason": "STOP",
					}},
				},
			})
		case 2:
			raw, _ := json.Marshal(body)
			if strings.Contains(string(raw), "thoughtSignature") {
				http.Error(w, `{"error":{"message":"forged thoughtSignature on unsigned tool call"}}`, http.StatusBadRequest)
				return
			}
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "无签名调用完成。"}},
						},
						"finishReason": "STOP",
					}},
				},
			})
		}
	}))
	defer srv.Close()

	fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-flash")
	sess := fix.createSession(t, "s_p5_gemini_unsigned", "查旧徽章")
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("unsigned Gemini tool call failed: %v", err)
	}
}

// TestP5GeminiCancelAndResendNoForgedOrStaleSignature verifies cancelling a Gemini tool
// turn commits nothing and a subsequent resend does not carry or forge old signatures.
func TestP5GeminiCancelAndResendNoForgedOrStaleSignature(t *testing.T) {
	const cancelledSig = "opaque-sig-from-cancelled-turn=="
	const freshSig = "opaque-sig-from-fresh-resend=="

	var reqNum atomic.Int32
	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		n := reqNum.Add(1)
		switch n {
		case 1:
			// First attempt returns signed tool call, then we cancel before continuation completes.
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "旧徽章"},
									},
									"thoughtSignature": cancelledSig,
								},
							},
						},
						"finishReason": "STOP",
					}},
				},
			})
		case 2:
			// Cancel during continuation of attempt 1.
			cancel()
			<-r.Context().Done()
		case 3:
			// Fresh resend must NOT contain cancelledSig or any forged thoughtSignature.
			if strings.Contains(string(rawBody), cancelledSig) || strings.Contains(string(rawBody), "thoughtSignature") {
				http.Error(w, `{"error":{"message":"stale or forged thoughtSignature leaked into resend"}}`, http.StatusBadRequest)
				return
			}
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "card_lore",
										"args": map[string]any{"query": "银翼号"},
									},
									"thoughtSignature": freshSig,
								},
							},
						},
						"finishReason": "STOP",
					}},
				},
			})
		case 4:
			if strings.Contains(string(rawBody), cancelledSig) {
				http.Error(w, `{"error":{"message":"cancelled signature leaked into fresh continuation"}}`, http.StatusBadRequest)
				return
			}
			if !strings.Contains(string(rawBody), freshSig) {
				http.Error(w, `{"error":{"message":"fresh resend signature missing on continuation"}}`, http.StatusBadRequest)
				return
			}
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content": map[string]any{
							"role":  "model",
							"parts": []any{map[string]any{"text": "重发后完成：北极星不灭。"}},
						},
						"finishReason": "STOP",
					}},
				},
			})
		}
	}))
	defer srv.Close()

	fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
	sess := fix.createSession(t, "s_p5_gemini_cancel", "查旧徽章")

	err := fix.eng.RunTurn(cancelCtx, sess.ID, "", false, func(StreamEvent) {})
	if err == nil {
		t.Fatal("expected cancelled turn to fail")
	}
	turnsAfterCancel, _ := fix.st.ListTurns(context.Background(), sess.ID)
	if len(turnsAfterCancel) != 2 { // greeting + user only
		t.Fatalf("cancelled turn must not commit assistant turn: got %d turns", len(turnsAfterCancel))
	}

	var resendEvents []StreamEvent
	if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) { resendEvents = append(resendEvents, ev) }); err != nil {
		t.Fatalf("resend after cancel failed: %v", err)
	}
	turnsAfterResend, _ := fix.st.ListTurns(context.Background(), sess.ID)
	if len(turnsAfterResend) != 3 {
		t.Fatalf("expected 3 turns after resend, got %d", len(turnsAfterResend))
	}
	assertNoTransientLeak(t, fix.st, sess.ID, resendEvents, []string{cancelledSig, freshSig})
}

// TestP5ChatReasoningRoundTrip reproduces and verifies Chat Completions
// reasoning_content and reasoning_text verbatim round-trip across streaming,
// non-streaming, missing fields, multi-tool calls, cross-turn non-reuse, and
// cross-model/cross-protocol isolation.
func TestP5ChatReasoningRoundTrip(t *testing.T) {
	cases := []struct {
		name         string
		field        string // "reasoning_content" | "reasoning_text" | ""
		otherField   string
		nonStreaming bool
		multiTool    bool
		rawValue     string
	}{
		{
			name:       "streaming_reasoning_content",
			field:      "reasoning_content",
			otherField: "reasoning_text",
			rawValue:   "  STEP-1: inspect lore\n  STEP-2: call card_lore  ",
		},
		{
			name:       "streaming_reasoning_text",
			field:      "reasoning_text",
			otherField: "reasoning_content",
			rawValue:   "\nTHINKING_TEXT_VERBATIM: check badge -> dock 7\n",
		},
		{
			name:         "non_streaming_reasoning_content",
			field:        "reasoning_content",
			otherField:   "reasoning_text",
			nonStreaming: true,
			rawValue:     "NON_STREAM_REASONING_CONTENT_VERBATIM",
		},
		{
			name:         "non_streaming_reasoning_text",
			field:        "reasoning_text",
			otherField:   "reasoning_content",
			nonStreaming: true,
			rawValue:     "NON_STREAM_REASONING_TEXT_VERBATIM",
		},
		{
			name:       "streaming_multi_tool_reasoning_content",
			field:      "reasoning_content",
			otherField: "reasoning_text",
			multiTool:  true,
			rawValue:   "MULTI_TOOL_REASONING_CONTENT_VERBATIM",
		},
		{
			name:       "streaming_multi_tool_reasoning_text",
			field:      "reasoning_text",
			otherField: "reasoning_content",
			multiTool:  true,
			rawValue:   "MULTI_TOOL_REASONING_TEXT_VERBATIM",
		},
		{
			name:       "missing_fields_no_fabrication",
			field:      "",
			otherField: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqNum atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.Error(w, `{"error":{"message":"unexpected path"}}`, http.StatusBadRequest)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				n := reqNum.Add(1)
				switch n {
				case 1:
					toolCalls := []any{
						map[string]any{
							"index": 0,
							"id":    "call_p5_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "card_lore",
								"arguments": `{"query":"旧徽章"}`,
							},
						},
					}
					if tc.multiTool {
						toolCalls = append(toolCalls, map[string]any{
							"index": 1,
							"id":    "call_p5_2",
							"type":  "function",
							"function": map[string]any{
								"name":      "card_lore",
								"arguments": `{"query":"银翼号"}`,
							},
						})
					}
					if tc.nonStreaming {
						w.Header().Set("Content-Type", "application/json")
						msg := map[string]any{
							"role":       "assistant",
							"content":    "",
							"tool_calls": toolCalls,
						}
						if tc.field != "" {
							msg[tc.field] = tc.rawValue
						}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"choices": []any{map[string]any{
								"message":       msg,
								"finish_reason": "tool_calls",
							}},
							"usage": map[string]any{"prompt_tokens": 110},
						})
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					flusher, _ := w.(http.Flusher)
					if tc.field != "" {
						mid := len(tc.rawValue) / 2
						for _, part := range []string{tc.rawValue[:mid], tc.rawValue[mid:]} {
							ch, _ := json.Marshal(map[string]any{
								"choices": []any{map[string]any{
									"delta": map[string]any{tc.field: part},
								}},
							})
							fmt.Fprintf(w, "data: %s\n\n", ch)
						}
					}
					tcChunk, _ := json.Marshal(map[string]any{
						"choices": []any{map[string]any{
							"delta":         map[string]any{"tool_calls": toolCalls},
							"finish_reason": "tool_calls",
						}},
						"usage": map[string]any{"prompt_tokens": 110},
					})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", tcChunk)
					if flusher != nil {
						flusher.Flush()
					}
				case 2:
					msgs, _ := body["messages"].([]any)
					// Locate assistant message immediately preceding tool result(s).
					firstToolIdx := -1
					for i, rawM := range msgs {
						m, _ := rawM.(map[string]any)
						if m["role"] == "tool" {
							firstToolIdx = i
							break
						}
					}
					if firstToolIdx <= 0 {
						http.Error(w, `{"error":{"message":"missing tool result messages"}}`, http.StatusBadRequest)
						return
					}
					asst, _ := msgs[firstToolIdx-1].(map[string]any)
					if asst["role"] != "assistant" {
						http.Error(w, `{"error":{"message":"message before tool is not assistant"}}`, http.StatusBadRequest)
						return
					}
					if tc.field == "" {
						if _, hasRC := asst["reasoning_content"]; hasRC {
							http.Error(w, `{"error":{"message":"fabricated reasoning_content when absent"}}`, http.StatusBadRequest)
							return
						}
						if _, hasRT := asst["reasoning_text"]; hasRT {
							http.Error(w, `{"error":{"message":"fabricated reasoning_text when absent"}}`, http.StatusBadRequest)
							return
						}
					} else {
						got, ok := asst[tc.field].(string)
						if !ok || got != tc.rawValue {
							http.Error(w, fmt.Sprintf(`{"error":{"message":"missing or mutated %s: got=%q want=%q"}}`, tc.field, got, tc.rawValue), http.StatusBadRequest)
							return
						}
						if _, leakedOther := asst[tc.otherField]; leakedOther {
							http.Error(w, fmt.Sprintf(`{"error":{"message":"fabricated unrelated field %s"}}`, tc.otherField), http.StatusBadRequest)
							return
						}
					}
					if tc.multiTool {
						toolCount := 0
						for i := firstToolIdx; i < len(msgs); i++ {
							if msgs[i].(map[string]any)["role"] == "tool" {
								toolCount++
							}
						}
						if toolCount != 2 {
							http.Error(w, fmt.Sprintf(`{"error":{"message":"expected 2 tool results, got %d"}}`, toolCount), http.StatusBadRequest)
							return
						}
					}
					writeChatFinalTextSSE(w, "查明结果：星港七号泊位。")
				case 3:
					// Turn 2: must NEVER reuse reasoning_content or reasoning_text from Turn 1!
					rawBody, _ := json.Marshal(body)
					if strings.Contains(string(rawBody), "reasoning_content") || strings.Contains(string(rawBody), "reasoning_text") {
						http.Error(w, `{"error":{"message":"reasoning leaked across turns"}}`, http.StatusBadRequest)
						return
					}
					if tc.rawValue != "" && strings.Contains(string(rawBody), tc.rawValue) {
						http.Error(w, `{"error":{"message":"reasoning text value leaked across turns"}}`, http.StatusBadRequest)
						return
					}
					writeChatFinalTextSSE(w, "第二轮正常结束。")
				default:
					http.Error(w, `{"error":{"message":"unexpected request"}}`, http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			fix := newP5Fixture(t, "openai", srv.URL+"/v1", "deepseek-reasoner")
			sess := fix.createSession(t, "s_p5_chat_"+tc.name, "帮我查旧徽章")

			var events []StreamEvent
			if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
				events = append(events, ev)
			}); err != nil {
				t.Fatalf("Turn 1 failed: %v", err)
			}
			if tc.rawValue != "" {
				assertNoTransientLeak(t, fix.st, sess.ID, events, []string{tc.rawValue})
			}

			// Start Turn 2 to prove reasoning is never reused across turns.
			if _, err := fix.st.AppendTurn(context.Background(), sess.ID, "user", "还有别的线索吗？", ""); err != nil {
				t.Fatalf("append turn 2: %v", err)
			}
			if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("Turn 2 failed: %v", err)
			}
			if reqNum.Load() != 3 {
				t.Fatalf("expected 3 Chat requests across 2 turns, got %d", reqNum.Load())
			}
		})
	}
}

// TestP5FailureNonCommitAndExplicitProtocolNoSilentSwitch verifies:
// 1. Gemini signature HTTP 400 error, missing terminal state, or truncation commits 0 turns.
// 2. Explicit fixed protocol (Gemini, forced openai-completions, forced openai-responses) does not silently switch.
func TestP5FailureNonCommitAndExplicitProtocolNoSilentSwitch(t *testing.T) {
	t.Run("gemini_signature_400_no_commit_and_no_fallback", func(t *testing.T) {
		var geminiHits, otherHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, ":streamGenerateContent") {
				n := geminiHits.Add(1)
				if n == 1 {
					writeGeminiSSEChunks(w, []map[string]any{
						{
							"candidates": []any{map[string]any{
								"content": map[string]any{
									"role": "model",
									"parts": []any{
										map[string]any{
											"functionCall": map[string]any{
												"name": "card_lore",
												"args": map[string]any{"query": "旧徽章"},
											},
											"thoughtSignature": "sig-rejected-by-upstream",
										},
									},
								},
								"finishReason": "STOP",
							}},
						},
					})
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid thoughtSignature"}}`)
				return
			}
			otherHits.Add(1)
			http.Error(w, "must not switch protocol", http.StatusInternalServerError)
		}))
		defer srv.Close()

		fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
		sess := fix.createSession(t, "s_p5_gemini_400", "查旧徽章")

		err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {})
		if err == nil || !strings.Contains(err.Error(), "400") {
			t.Fatalf("expected Gemini HTTP 400 error, got %v", err)
		}
		if otherHits.Load() != 0 {
			t.Fatalf("explicit Gemini protocol must not switch to another endpoint: otherHits=%d", otherHits.Load())
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("signature 400 must not commit story turn: got %d turns", len(turns))
		}
	})

	t.Run("forced_chat_protocol_does_not_switch_to_responses", func(t *testing.T) {
		var chatHits, respHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/chat/completions":
				chatHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Please use /v1/responses"}}`)
			case "/v1/responses":
				respHits.Add(1)
				writeResponsesFinalTextSSE(w, "should not be reached")
			}
		}))
		defer srv.Close()

		fix := newP5Fixture(t, "openai", srv.URL+"/v1", "fixed-chat-model")
		sess := fix.createSession(t, "s_p5_fixed_chat", "你好")

		q := NewW9QuestionBudget(nil, W9BudgetCaps{}, W9SyntheticPriceTable{}, &W9RequestUpperBound{FrozenProtocol: "openai-completions"})
		ctx := WithW9BudgetGuard(context.Background(), q)
		err := fix.eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		if err == nil {
			t.Fatal("expected forced Chat protocol to fail instead of switching")
		}
		if chatHits.Load() != 1 || respHits.Load() != 0 {
			t.Fatalf("forced Chat protocol switched unexpectedly: chat=%d responses=%d", chatHits.Load(), respHits.Load())
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("failed turn must not commit: got %d turns", len(turns))
		}
	})

	t.Run("chat_truncation_finish_reason_length_no_commit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{
					"delta":         map[string]any{"content": "半截正文"},
					"finish_reason": "length",
				}},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		}))
		defer srv.Close()

		fix := newP5Fixture(t, "openai", srv.URL+"/v1", "deepseek-reasoner")
		sess := fix.createSession(t, "s_p5_chat_trunc", "继续")
		err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {})
		if err == nil || !strings.Contains(err.Error(), "length") {
			t.Fatalf("expected length truncation error, got %v", err)
		}
		turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
		if len(turns) != 2 {
			t.Fatalf("truncated turn must not commit: got %d turns", len(turns))
		}
	})

	t.Run("gemini_missing_terminal_and_max_tokens_no_commit", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			chunks []map[string]any
		}{
			{
				name: "missing_finish_reason",
				chunks: []map[string]any{
					{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": "半截未终态"}},
							},
						}},
					},
				},
			},
			{
				name: "max_tokens_truncation",
				chunks: []map[string]any{
					{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": "半截截断"}},
							},
							"finishReason": "MAX_TOKENS",
						}},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeGeminiSSEChunks(w, tc.chunks)
				}))
				defer srv.Close()

				fix := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
				sess := fix.createSession(t, "s_p5_gem_"+tc.name, "继续")
				if err := fix.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err == nil {
					t.Fatalf("expected %s to fail", tc.name)
				}
				turns, _ := fix.st.ListTurns(context.Background(), sess.ID)
				if len(turns) != 2 {
					t.Fatalf("%s must not commit story turn: got %d turns", tc.name, len(turns))
				}
			})
		}
	})

	t.Run("forced_responses_protocol_does_not_switch_to_chat", func(t *testing.T) {
		var chatHits, respHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/responses":
				respHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"tool not supported"}}`)
			case "/v1/chat/completions":
				chatHits.Add(1)
				writeChatFinalTextSSE(w, "should not be reached")
			}
		}))
		defer srv.Close()

		fix := newP5Fixture(t, "openai", srv.URL+"/v1", "fixed-responses-model")
		sess := fix.createSession(t, "s_p5_fixed_resp", "你好")

		q := NewW9QuestionBudget(nil, W9BudgetCaps{}, W9SyntheticPriceTable{}, &W9RequestUpperBound{FrozenProtocol: "openai-responses"})
		ctx := WithW9BudgetGuard(context.Background(), q)
		if err := fix.eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err == nil {
			t.Fatal("expected forced Responses protocol to fail instead of switching")
		}
		if respHits.Load() != 1 || chatHits.Load() != 0 {
			t.Fatalf("forced Responses protocol switched unexpectedly: responses=%d chat=%d", respHits.Load(), chatHits.Load())
		}
	})
}

// TestP5CrossModelAndCrossProtocolIsolation verifies that transient Chat reasoning
// fields and Gemini thoughtSignature parts never leak across models or protocols.
func TestP5CrossModelAndCrossProtocolIsolation(t *testing.T) {
	const (
		secretRC  = "SECRET_CHAT_REASONING_CONTENT"
		secretRT  = "SECRET_CHAT_REASONING_TEXT"
		secretSig = "SECRET_GEMINI_THOUGHT_SIGNATURE"
	)

	var (
		mu       sync.Mutex
		captured = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured[r.URL.Path] = string(raw)
		mu.Unlock()
		switch {
		case r.URL.Path == "/v1/chat/completions":
			writeChatFinalTextSSE(w, "chat ok")
		case r.URL.Path == "/v1/responses":
			writeResponsesFinalTextSSE(w, "responses ok")
		case strings.Contains(r.URL.Path, ":streamGenerateContent"):
			writeGeminiSSEChunks(w, []map[string]any{
				{
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "gemini ok"}}},
						"finishReason": "STOP",
					}},
				},
			})
		}
	}))
	defer srv.Close()

	e := newLoopbackTestEngine(nil)
	acc := newP5ChatReasoningHelper("model-alpha", secretRC, secretRT)
	msgs := []chatMsg{
		{Role: "user", Content: "hi"},
		{
			chatReasoning: acc,
			geminiParts: []geminiModelPart{
				{
					Text:             "check",
					ThoughtSignature: secretSig,
				},
			},
			Role:    "assistant",
			Content: "check",
		},
		{Role: "user", Content: "continue"},
	}

	// 1. Different Chat model must NOT receive model-alpha's reasoning or Gemini's thoughtSignature.
	cfgChat := store.AppSettings{ProviderType: "openai", BaseURL: srv.URL + "/v1", APIKey: "sk-test"}
	if _, _, _, err := e.streamOpenAIOnce(context.Background(), cfgChat, "model-beta", msgs, false, func(string) {}, nil); err != nil {
		t.Fatalf("streamOpenAIOnce: %v", err)
	}
	// 2. Responses protocol must NOT receive Chat reasoning or Gemini thoughtSignature.
	if _, _, _, err := e.streamOpenAIResponsesOnce(context.Background(), cfgChat, "model-alpha", msgs, false, func(string) {}, nil); err != nil {
		t.Fatalf("streamOpenAIResponsesOnce: %v", err)
	}
	// 3. Gemini protocol must NOT receive Chat reasoning_content or reasoning_text.
	cfgGem := store.AppSettings{ProviderType: "gemini", BaseURL: srv.URL + "/v1beta", APIKey: "sk-test"}
	if _, _, _, err := e.streamGeminiOnce(context.Background(), cfgGem, "gemini-2.5-pro", msgs, false, func(string) {}, nil); err != nil {
		t.Fatalf("streamGeminiOnce: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, forbidden := range []string{secretRC, secretRT, secretSig, "reasoning_content", "reasoning_text", "thoughtSignature"} {
		if strings.Contains(captured["/v1/chat/completions"], forbidden) {
			t.Fatalf("different Chat model leaked %q: %s", forbidden, captured["/v1/chat/completions"])
		}
		if strings.Contains(captured["/v1/responses"], forbidden) {
			t.Fatalf("Responses protocol leaked %q: %s", forbidden, captured["/v1/responses"])
		}
	}
	gemPath := "/v1beta/models/gemini-2.5-pro:streamGenerateContent"
	for _, forbidden := range []string{secretRC, secretRT, "reasoning_content", "reasoning_text"} {
		if strings.Contains(captured[gemPath], forbidden) {
			t.Fatalf("Gemini protocol leaked %q: %s", forbidden, captured[gemPath])
		}
	}
}

func newP5ChatReasoningHelper(model, rc, rt string) *gateway.ChatReasoning {
	acc := gateway.NewChatReasoningAccumulator(model)
	acc.ObserveDelta(&rc, &rt)
	return acc.Snapshot()
}

// TestP5GeminiSameEventDistinctTextSignatureOwnership verifies that independent
// text parts within the same Gemini SSE event never merge or transfer
// thoughtSignature ownership across parts (in either signature order), while
// preserving call association, single commit on success, and zero commits on
// upstream error or cancellation.
func TestP5GeminiSameEventDistinctTextSignatureOwnership(t *testing.T) {
	const (
		sigText      = "p5-sig-text-part-opaque-v1=="
		sigCall      = "p5-sig-recall-call-opaque-v2=="
		callID       = "gem_recall_same_event_1"
		floor1Record = "第一楼档案原文：北极星密钥在档案馆二层。"
	)

	type orderCase struct {
		name              string
		signFirstTextPart bool
	}

	assertPartSignature := func(part map[string]any, wantSigned bool, wantSig string) string {
		raw, exists := part["thoughtSignature"]
		if !wantSigned {
			if exists {
				return "unexpected thoughtSignature present on unsigned part"
			}
			return ""
		}
		got, ok := raw.(string)
		if !exists || !ok || got != wantSig {
			return "missing or mismatched thoughtSignature on signed part"
		}
		return ""
	}

	validateContinuationBody := func(body map[string]any, signFirst bool) (int, string) {
		contents, _ := body["contents"].([]any)
		modelIdx := -1
		for i := len(contents) - 1; i >= 0; i-- {
			c, _ := contents[i].(map[string]any)
			if c["role"] == "model" {
				modelIdx = i
				break
			}
		}
		if modelIdx < 0 || modelIdx+1 >= len(contents) {
			return http.StatusBadRequest, "missing model/user continuation pair"
		}
		modelTurn, _ := contents[modelIdx].(map[string]any)
		modelParts, _ := modelTurn["parts"].([]any)
		if len(modelParts) != 3 {
			return http.StatusBadRequest, fmt.Sprintf("source_parts=3, continued_parts=%d", len(modelParts))
		}

		// Part 0: visible text "alpha"
		p0, _ := modelParts[0].(map[string]any)
		if p0["thought"] == true || p0["functionCall"] != nil || p0["text"] != "alpha" {
			return http.StatusBadRequest, "part[0] type or content mismatch"
		}
		if msg := assertPartSignature(p0, signFirst, sigText); msg != "" {
			return http.StatusBadRequest, "part[0]: " + msg
		}

		// Part 1: visible text "beta"
		p1, _ := modelParts[1].(map[string]any)
		if p1["thought"] == true || p1["functionCall"] != nil || p1["text"] != "beta" {
			return http.StatusBadRequest, "part[1] type or content mismatch"
		}
		if msg := assertPartSignature(p1, !signFirst, sigText); msg != "" {
			return http.StatusBadRequest, "part[1]: " + msg
		}

		// Part 2: signed recall_history functionCall
		p2, _ := modelParts[2].(map[string]any)
		if p2["thought"] == true || p2["text"] != nil {
			return http.StatusBadRequest, "part[2] unexpected text/thought fields on functionCall part"
		}
		fc, _ := p2["functionCall"].(map[string]any)
		if fc == nil || fc["name"] != "recall_history" || fc["id"] != callID {
			return http.StatusBadRequest, "part[2] functionCall name or id mismatch"
		}
		args, _ := fc["args"].(map[string]any)
		if args == nil || args["start_floor"] != float64(1) || args["end_floor"] != float64(1) {
			return http.StatusBadRequest, "part[2] functionCall args mismatch"
		}
		if msg := assertPartSignature(p2, true, sigCall); msg != "" {
			return http.StatusBadRequest, "part[2]: " + msg
		}

		// Immediately following user turn must carry the matching recall_history functionResponse.
		userTurn, _ := contents[modelIdx+1].(map[string]any)
		if userTurn["role"] != "user" {
			return http.StatusBadRequest, "expected user functionResponse turn after model turn"
		}
		userParts, _ := userTurn["parts"].([]any)
		if len(userParts) != 1 {
			return http.StatusBadRequest, fmt.Sprintf("expected 1 functionResponse part, got %d", len(userParts))
		}
		frWrap, _ := userParts[0].(map[string]any)
		fr, _ := frWrap["functionResponse"].(map[string]any)
		if fr == nil || fr["name"] != "recall_history" || fr["id"] != callID {
			return http.StatusBadRequest, "functionResponse name or id mismatch"
		}
		respObj, _ := fr["response"].(map[string]any)
		resText, _ := respObj["result"].(string)
		if !strings.Contains(resText, floor1Record) {
			return http.StatusBadRequest, "functionResponse missing recalled floor 1 record"
		}
		return http.StatusOK, ""
	}

	buildStep1Parts := func(signFirst bool) []any {
		p0 := map[string]any{"text": "alpha"}
		p1 := map[string]any{"text": "beta"}
		if signFirst {
			p0["thoughtSignature"] = sigText
		} else {
			p1["thoughtSignature"] = sigText
		}
		p2 := map[string]any{
			"functionCall": map[string]any{
				"id":   callID,
				"name": "recall_history",
				"args": map[string]any{"start_floor": 1, "end_floor": 1},
			},
			"thoughtSignature": sigCall,
		}
		return []any{p0, p1, p2}
	}

	for _, tc := range []orderCase{
		{name: "unsigned_alpha_then_signed_beta_then_signed_recall_history", signFirstTextPart: false},
		{name: "signed_alpha_then_unsigned_beta_then_signed_recall_history", signFirstTextPart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqCount atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
					return
				}
				switch reqCount.Add(1) {
				case 1:
					writeGeminiSSEChunks(w, []map[string]any{
						{
							"candidates": []any{map[string]any{
								"content": map[string]any{
									"role":  "model",
									"parts": buildStep1Parts(tc.signFirstTextPart),
								},
								"finishReason": "STOP",
							}},
							"usageMetadata": map[string]any{"promptTokenCount": 90},
						},
					})
				case 2:
					if code, errMsg := validateContinuationBody(body, tc.signFirstTextPart); code != http.StatusOK {
						http.Error(w, fmt.Sprintf(`{"error":{"message":%q}}`, errMsg), code)
						return
					}
					writeGeminiSSEChunks(w, []map[string]any{
						{
							"candidates": []any{map[string]any{
								"content": map[string]any{
									"role":  "model",
									"parts": []any{map[string]any{"text": "已核对第一楼记录。"}},
								},
								"finishReason": "STOP",
							}},
							"usageMetadata": map[string]any{"promptTokenCount": 140},
						},
					})
				default:
					http.Error(w, `{"error":{"message":"unexpected extra request"}}`, http.StatusInternalServerError)
				}
			}))
			defer srv.Close()

			fx := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
			sess, err := fx.st.CreateSession(context.Background(), "p5-gem-same-evt-"+tc.name, fx.cardID, "P5同包签名归属", floor1Record, "{}")
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if _, err := fx.st.AppendTurn(context.Background(), sess.ID, "user", "请回顾第一楼档案。", ""); err != nil {
				t.Fatalf("AppendTurn: %v", err)
			}
			beforeTurns, err := fx.st.ListTurns(context.Background(), sess.ID)
			if err != nil {
				t.Fatalf("ListTurns before: %v", err)
			}

			var events []StreamEvent
			if err := fx.eng.RunTurn(context.Background(), sess.ID, "", false, func(ev StreamEvent) {
				events = append(events, ev)
			}); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if got := reqCount.Load(); got != 2 {
				t.Fatalf("expected 2 Gemini requests, got %d", got)
			}
			afterTurns, err := fx.st.ListTurns(context.Background(), sess.ID)
			if err != nil {
				t.Fatalf("ListTurns after: %v", err)
			}
			if len(afterTurns) != len(beforeTurns)+1 {
				t.Fatalf("expected exactly 1 committed assistant turn, before=%d after=%d", len(beforeTurns), len(afterTurns))
			}
			lastTurn := afterTurns[len(afterTurns)-1]
			if lastTurn.Role != "assistant" || !strings.Contains(lastTurn.Content, "已核对第一楼记录。") {
				t.Fatalf("unexpected committed assistant turn role=%q", lastTurn.Role)
			}
			for _, ev := range events {
				raw, _ := json.Marshal(ev)
				if strings.Contains(string(raw), sigText) || strings.Contains(string(raw), sigCall) {
					t.Fatalf("StreamEvent leaked transient signature")
				}
			}
			for _, turn := range afterTurns {
				if strings.Contains(turn.Content, sigText) || strings.Contains(turn.Content, sigCall) ||
					strings.Contains(turn.StateJSON, sigText) || strings.Contains(turn.StateJSON, sigCall) {
					t.Fatalf("persisted turn leaked transient signature")
				}
			}
		})
	}

	t.Run("upstream_http_400_does_not_commit", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch reqCount.Add(1) {
			case 1:
				writeGeminiSSEChunks(w, []map[string]any{
					{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": buildStep1Parts(false),
							},
							"finishReason": "STOP",
						}},
					},
				})
			default:
				http.Error(w, `{"error":{"message":"simulated strict continuation rejection"}}`, http.StatusBadRequest)
			}
		}))
		defer srv.Close()

		fx := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
		sess, err := fx.st.CreateSession(context.Background(), "p5-gem-same-evt-err", fx.cardID, "P5错误不提交", floor1Record, "{}")
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := fx.st.AppendTurn(context.Background(), sess.ID, "user", "请回顾第一楼档案。", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		beforeTurns, _ := fx.st.ListTurns(context.Background(), sess.ID)
		if err := fx.eng.RunTurn(context.Background(), sess.ID, "", false, func(StreamEvent) {}); err == nil {
			t.Fatalf("expected error on HTTP 400 continuation")
		}
		afterTurns, _ := fx.st.ListTurns(context.Background(), sess.ID)
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("HTTP 400 continuation must not commit: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})

	t.Run("canceled_continuation_does_not_commit", func(t *testing.T) {
		var reqCount atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopHandler := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch reqCount.Add(1) {
			case 1:
				writeGeminiSSEChunks(w, []map[string]any{
					{
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": buildStep1Parts(false),
							},
							"finishReason": "STOP",
						}},
					},
				})
			default:
				cancel()
				select {
				case <-r.Context().Done():
				case <-stopHandler:
				}
			}
		}))
		defer srv.Close()
		defer close(stopHandler)

		fx := newP5Fixture(t, "gemini", srv.URL+"/v1beta", "gemini-2.5-pro")
		sess, err := fx.st.CreateSession(context.Background(), "p5-gem-same-evt-cancel", fx.cardID, "P5取消不提交", floor1Record, "{}")
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := fx.st.AppendTurn(context.Background(), sess.ID, "user", "请回顾第一楼档案。", ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		beforeTurns, _ := fx.st.ListTurns(context.Background(), sess.ID)
		if err := fx.eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err == nil {
			t.Fatalf("expected error on canceled continuation")
		}
		afterTurns, _ := fx.st.ListTurns(context.Background(), sess.ID)
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("canceled continuation must not commit: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})
}

// TestP5GeminiPartAccumulatorCrossEventVsSameEvent directly verifies that
// geminiPartAccumulator preserves cross-event streaming fragment coalescing
// while keeping same-event independent parts separate.
func TestP5GeminiPartAccumulatorCrossEventVsSameEvent(t *testing.T) {
	const (
		sig1 = "acc-sig-1=="
		sig2 = "acc-sig-2=="
	)

	t.Run("same_event_unsigned_then_signed_not_merged", func(t *testing.T) {
		var acc geminiPartAccumulator
		acc.Observe("alpha", false, "", nil, true)
		acc.Observe("beta", false, sig1, nil, false)
		acc.Observe("", false, sig2, &geminiFunctionCall{ID: "c1", Name: "recall_history", Args: json.RawMessage(`{"start_floor":1}`)}, false)

		parts := acc.Snapshot()
		if len(parts) != 3 {
			t.Fatalf("expected 3 parts, got %d", len(parts))
		}
		if parts[0].Text != "alpha" || parts[0].ThoughtSignature != "" {
			t.Fatalf("part[0] mismatch: text=%q hasSig=%v", parts[0].Text, parts[0].ThoughtSignature != "")
		}
		if parts[1].Text != "beta" || parts[1].ThoughtSignature != sig1 {
			t.Fatalf("part[1] mismatch: text=%q sigMatch=%v", parts[1].Text, parts[1].ThoughtSignature == sig1)
		}
		if parts[2].FunctionCall == nil || parts[2].FunctionCall.Name != "recall_history" || parts[2].ThoughtSignature != sig2 {
			t.Fatalf("part[2] mismatch: hasFC=%v sigMatch=%v", parts[2].FunctionCall != nil, parts[2].ThoughtSignature == sig2)
		}
	})

	t.Run("cross_event_streaming_coalesces_while_same_event_splits", func(t *testing.T) {
		var acc geminiPartAccumulator
		// Event 1: independent unsigned "alpha", then start of second text part "be".
		acc.Observe("alpha", false, "", nil, true)
		acc.Observe("be", false, "", nil, false)
		// Event 2: cross-event continuation "ta" with sig1 at partIdx=0, then functionCall at partIdx=1.
		acc.Observe("ta", false, sig1, nil, true)
		acc.Observe("", false, sig2, &geminiFunctionCall{ID: "c2", Name: "recall_history", Args: json.RawMessage(`{"start_floor":1}`)}, false)

		parts := acc.Snapshot()
		if len(parts) != 3 {
			t.Fatalf("expected 3 parts, got %d", len(parts))
		}
		if parts[0].Text != "alpha" || parts[0].ThoughtSignature != "" {
			t.Fatalf("part[0] mismatch: text=%q hasSig=%v", parts[0].Text, parts[0].ThoughtSignature != "")
		}
		if parts[1].Text != "beta" || parts[1].ThoughtSignature != sig1 {
			t.Fatalf("part[1] mismatch: text=%q sigMatch=%v", parts[1].Text, parts[1].ThoughtSignature == sig1)
		}
		if parts[2].FunctionCall == nil || parts[2].FunctionCall.Name != "recall_history" || parts[2].ThoughtSignature != sig2 {
			t.Fatalf("part[2] mismatch: hasFC=%v sigMatch=%v", parts[2].FunctionCall != nil, parts[2].ThoughtSignature == sig2)
		}
	})
}
