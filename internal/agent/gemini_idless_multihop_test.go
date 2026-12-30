package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func setupGeminiMultiHopEnv(t *testing.T, upstreamURL string) (*store.Store, *Engine, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "gemini-idless.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:  "direct",
		ProviderType: "gemini",
		BaseURL:      upstreamURL + "/v1beta",
		APIKey:       "sk-synth-gemini-idless",
		DefaultModel: "gemini-synth-test",
		UserName:     "旅人",
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)

	sess, err := st.CreateSession(ctx, "sess-gem-idless", store.ScratchCardID, "Gemini ID-less Multi-hop", "旧港灯塔守望会的银色徽章。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AddMemory(ctx, store.ScratchCardID, "fact", "银色徽章旧约：潮汐钟响三声时凭徽章启封地下密室。"); err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	return st, eng, sess.ID
}

func TestDirectGeminiIDLessThreeHopExecutesAllHopsAndPreservesWireProtocol(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		requests []map[string]any
		stepNum  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		cur := stepNum
		stepNum++
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		var payload map[string]any
		switch cur {
		case 0:
			// Hop 0: card_lore with OMITTED id
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{{
							"functionCall": map[string]any{
								"name": "card_lore",
								"args": map[string]any{"query": "银色徽章"},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			}
		case 1:
			// Hop 1: memory_store search with OMITTED id
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{{
							"functionCall": map[string]any{
								"name": "memory_store",
								"args": map[string]any{"action": "search", "query": "银色徽章"},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			}
		case 2:
			// Hop 2: recall_history with OMITTED id
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{{
							"functionCall": map[string]any{
								"name": "recall_history",
								"args": map[string]any{"start_floor": 1, "end_floor": 1},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			}
		default:
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"text": "已核对旧港灯塔守望会与旧约内容。"}},
					},
					"finishReason": "STOP",
				}},
			}
		}
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	_, eng, sid := setupGeminiMultiHopEnv(t, srv.URL)

	var (
		obsMu    sync.Mutex
		observed []W9HostToolReturnEvidence
		finalTxt strings.Builder
	)
	runCtx := WithW9HostToolObserver(ctx, func(ev W9HostToolReturnEvidence) {
		obsMu.Lock()
		observed = append(observed, ev)
		obsMu.Unlock()
	})
	err := eng.RunTurn(runCtx, sid, "查一下银色徽章的来历", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			finalTxt.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !strings.Contains(finalTxt.String(), "旧港灯塔守望会") {
		t.Fatalf("unexpected final text: %q", finalTxt.String())
	}

	if len(observed) != 3 {
		t.Fatalf("expected 3 host tool returns, got %d: %+v", len(observed), observed)
	}
	wantTools := []string{"card_lore", "memory_store", "recall_history"}
	seenIDs := map[string]bool{}
	for i, ev := range observed {
		if ev.Step != i {
			t.Fatalf("hop %d: got step=%d, want %d", i, ev.Step, i)
		}
		if ev.ToolName != wantTools[i] {
			t.Fatalf("hop %d: got tool=%q, want %q", i, ev.ToolName, wantTools[i])
		}
		if ev.CallID == "" {
			t.Fatalf("hop %d: local CallID must be non-empty", i)
		}
		if seenIDs[ev.CallID] {
			t.Fatalf("hop %d: duplicate local CallID %q across hops", i, ev.CallID)
		}
		seenIDs[ev.CallID] = true
		if strings.Contains(ev.Output, "工具调用被拒绝") || strings.Contains(ev.Output, "duplicate tool call id") {
			t.Fatalf("hop %d (%s) was rejected instead of executed: %q", i, ev.ToolName, ev.Output)
		}
	}
	if !strings.Contains(observed[1].Output, "潮汐钟响三声") {
		t.Fatalf("hop 1 memory_store search did not return saved memory: %q", observed[1].Output)
	}
	if !strings.Contains(observed[2].Output, "旧港灯塔守望会") {
		t.Fatalf("hop 2 recall_history did not return opening history: %q", observed[2].Output)
	}

	// Verify Gemini wire protocol fidelity: no synthetic "id" leaked into functionCall or functionResponse.
	mu.Lock()
	reqsCopy := append([]map[string]any(nil), requests...)
	mu.Unlock()
	if len(reqsCopy) != 4 {
		t.Fatalf("expected 4 upstream Gemini requests, got %d", len(reqsCopy))
	}
	for reqIdx := 1; reqIdx < len(reqsCopy); reqIdx++ {
		contents, _ := reqsCopy[reqIdx]["contents"].([]any)
		for _, cRaw := range contents {
			cObj, _ := cRaw.(map[string]any)
			parts, _ := cObj["parts"].([]any)
			for _, pRaw := range parts {
				pObj, _ := pRaw.(map[string]any)
				if fc, ok := pObj["functionCall"].(map[string]any); ok {
					if _, hasID := fc["id"]; hasID {
						t.Fatalf("req %d leaked synthetic id onto ID-less functionCall: %+v", reqIdx, fc)
					}
				}
				if fr, ok := pObj["functionResponse"].(map[string]any); ok {
					if _, hasID := fr["id"]; hasID {
						t.Fatalf("req %d leaked synthetic id onto ID-less functionResponse: %+v", reqIdx, fr)
					}
				}
			}
		}
	}
}

func TestDirectGeminiExplicitIDReplayConflictAndNoCollisionWithSynthetic(t *testing.T) {
	ctx := context.Background()

	var (
		mu      sync.Mutex
		stepNum int
		reqs    []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, body)
		cur := stepNum
		stepNum++
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		var payload map[string]any
		switch cur {
		case 0:
			// Explicit upstream ID literally named "gem_call_1"
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{{
							"functionCall": map[string]any{
								"id":   "gem_call_1",
								"name": "memory_store",
								"args": map[string]any{"action": "search", "query": "银色徽章"},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			}
		case 1:
			// Hop 1:
			//  (a) Duplicate explicit ID "gem_call_1" with IDENTICAL args -> replayed cleanly!
			//  (b) Duplicate explicit ID "gem_call_1" with DIFFERENT args -> MUST hit ErrCallIDConflict!
			//  (c) Omitted ID call -> MUST allocate "gem_call_2" (skipping used "gem_call_1") and succeed!
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{
							{
								"functionCall": map[string]any{
									"id":   "gem_call_1",
									"name": "memory_store",
									"args": map[string]any{"action": "search", "query": "银色徽章"},
								},
							},
							{
								"functionCall": map[string]any{
									"id":   "gem_call_1",
									"name": "recall_history",
									"args": map[string]any{"start_floor": 1, "end_floor": 1},
								},
							},
							{
								"functionCall": map[string]any{
									"name": "recall_history",
									"args": map[string]any{"start_floor": 1, "end_floor": 1},
								},
							},
						},
					},
					"finishReason": "STOP",
				}},
			}
		default:
			payload = map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"text": "完成"}},
					},
					"finishReason": "STOP",
				}},
			}
		}
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	_, eng, sid := setupGeminiMultiHopEnv(t, srv.URL)

	var (
		obsMu    sync.Mutex
		observed []W9HostToolReturnEvidence
	)
	runCtx := WithW9HostToolObserver(ctx, func(ev W9HostToolReturnEvidence) {
		obsMu.Lock()
		observed = append(observed, ev)
		obsMu.Unlock()
	})
	if err := eng.RunTurn(runCtx, sid, "测试显式ID重放冲突与缺ID不碰撞", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if len(observed) != 4 {
		t.Fatalf("expected 4 host observations, got %d: %+v", len(observed), observed)
	}
	// 0: explicit gem_call_1 succeeded
	if observed[0].CallID != "gem_call_1" || !strings.Contains(observed[0].Output, "潮汐钟响三声") {
		t.Fatalf("hop 0 explicit call unexpected: %+v", observed[0])
	}
	// 1: duplicate explicit gem_call_1 with IDENTICAL args replayed cleanly
	if observed[1].CallID != "gem_call_1" || observed[1].Output != observed[0].Output {
		t.Fatalf("hop 1 identical explicit replay unexpected: got %+v want output=%q", observed[1], observed[0].Output)
	}
	// 2: duplicate explicit gem_call_1 with DIFFERENT args MUST be rejected with ErrCallIDConflict
	if observed[2].CallID != "gem_call_1" || !strings.Contains(observed[2].Output, "duplicate tool call id with different arguments") {
		t.Fatalf("hop 1 conflicting explicit ID must trigger ErrCallIDConflict, got: %+v", observed[2])
	}
	// 3: ID-less call must skip "gem_call_1", allocate a distinct synthetic ID, and succeed
	if observed[3].CallID == "gem_call_1" || observed[3].CallID == "" {
		t.Fatalf("hop 1 ID-less call collided with explicit ID or empty: %+v", observed[3])
	}
	if !strings.Contains(observed[3].Output, "旧港灯塔守望会") {
		t.Fatalf("hop 1 ID-less call did not succeed: %+v", observed[3])
	}

	// Verify explicit ID was preserved in wire functionResponse while ID-less response omitted "id".
	mu.Lock()
	lastReq := reqs[len(reqs)-1]
	mu.Unlock()
	contents, _ := lastReq["contents"].([]any)
	sawExplicitFR := false
	sawIDLessFR := false
	for _, cRaw := range contents {
		cObj, _ := cRaw.(map[string]any)
		parts, _ := cObj["parts"].([]any)
		for _, pRaw := range parts {
			pObj, _ := pRaw.(map[string]any)
			if fr, ok := pObj["functionResponse"].(map[string]any); ok {
				if idVal, hasID := fr["id"]; hasID {
					if idVal != "gem_call_1" {
						t.Fatalf("unexpected explicit functionResponse.id: %v", idVal)
					}
					sawExplicitFR = true
				} else {
					sawIDLessFR = true
				}
			}
		}
	}
	if !sawExplicitFR || !sawIDLessFR {
		t.Fatalf("expected both explicit and ID-less functionResponse in wire continuation: explicit=%v idless=%v", sawExplicitFR, sawIDLessFR)
	}
}
