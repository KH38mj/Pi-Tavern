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
	for i, ev := range observed {
		if ev.Step != i {
			t.Fatalf("hop %d: got step=%d, want %d", i, ev.Step, i)
		}
		if ev.ToolName != wantTools[i] {
			t.Fatalf("hop %d: got tool=%q, want %q", i, ev.ToolName, wantTools[i])
		}
		if ev.CallID != "" {
			t.Fatalf("hop %d: ID-less Gemini call must not leak synthetic CallID %q into host evidence", i, ev.CallID)
		}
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
	// 3: ID-less call must not collide with explicit ID, must not leak synthetic ID into host evidence, and must succeed
	if observed[3].CallID != "" {
		t.Fatalf("hop 1 ID-less call must not leak synthetic CallID into host evidence: %+v", observed[3])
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

func TestDirectGeminiOmittedThenExplicitSameNameCrossStepAndAdversarial(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name        string
		hop1ID      string
		hop2ID      string
		wantWireIDs []string // "" means omitted
	}{
		{
			name:        "hop2_explicit_gem_call_1_after_omitted_hop0",
			hop1ID:      "q3_C_2",
			hop2ID:      "gem_call_1",
			wantWireIDs: []string{"", "q3_C_2", "gem_call_1"},
		},
		{
			name:        "hop1_middle_explicit_gem_call_1_after_omitted_hop0",
			hop1ID:      "gem_call_1",
			hop2ID:      "q3_C_3",
			wantWireIDs: []string{"", "gem_call_1", "q3_C_3"},
		},
		{
			name:        "adversarial_explicit_synthetic_1_after_omitted_hop0",
			hop1ID:      "synthetic:1",
			hop2ID:      "gem_call_1",
			wantWireIDs: []string{"", "synthetic:1", "gem_call_1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				stepNum int
				reqs    []map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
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
					// Hop 0: omitted ID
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
					// Hop 1: explicit ID
					payload = map[string]any{
						"candidates": []map[string]any{{
							"content": map[string]any{
								"role": "model",
								"parts": []map[string]any{{
									"functionCall": map[string]any{
										"id":   tc.hop1ID,
										"name": "memory_store",
										"args": map[string]any{"action": "search", "query": "银色徽章"},
									},
								}},
							},
							"finishReason": "STOP",
						}},
					}
				case 2:
					// Hop 2: explicit ID (colliding with local name gem_call_1)
					payload = map[string]any{
						"candidates": []map[string]any{{
							"content": map[string]any{
								"role": "model",
								"parts": []map[string]any{{
									"functionCall": map[string]any{
										"id":   tc.hop2ID,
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
								"parts": []map[string]any{{"text": "三跳均已正常执行。"}},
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
			if err := eng.RunTurn(runCtx, sid, "先缺ID后显式同名ID", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if len(observed) != 3 {
				t.Fatalf("expected 3 host tool returns, got %d: %+v", len(observed), observed)
			}
			wantTools := []string{"card_lore", "memory_store", "recall_history"}
			for i, ev := range observed {
				if ev.Step != i || ev.ToolName != wantTools[i] {
					t.Fatalf("hop %d mismatch: got step=%d tool=%q, want step=%d tool=%q", i, ev.Step, ev.ToolName, i, wantTools[i])
				}
				if ev.CallID != tc.wantWireIDs[i] {
					t.Fatalf("hop %d host CallID=%q, want %q", i, ev.CallID, tc.wantWireIDs[i])
				}
				if strings.Contains(ev.Output, "工具调用被拒绝") || strings.Contains(ev.Output, "duplicate tool call id") {
					t.Fatalf("hop %d (%s) was rejected instead of executed: %q", i, ev.ToolName, ev.Output)
				}
			}
			if !strings.Contains(observed[1].Output, "潮汐钟响三声") {
				t.Fatalf("hop 1 memory_store did not return saved memory: %q", observed[1].Output)
			}
			if !strings.Contains(observed[2].Output, "旧港灯塔守望会") {
				t.Fatalf("hop 2 recall_history did not return opening history: %q", observed[2].Output)
			}

			// Verify wire continuation preserves exact original ID / omission semantics on BOTH functionCall & functionResponse.
			mu.Lock()
			reqsCopy := append([]map[string]any(nil), reqs...)
			mu.Unlock()
			if len(reqsCopy) != 4 {
				t.Fatalf("expected 4 Gemini packets, got %d", len(reqsCopy))
			}
			var fcs, frs []map[string]any
			contents, _ := reqsCopy[3]["contents"].([]any)
			for _, cRaw := range contents {
				cObj, _ := cRaw.(map[string]any)
				parts, _ := cObj["parts"].([]any)
				for _, pRaw := range parts {
					pObj, _ := pRaw.(map[string]any)
					if fc, ok := pObj["functionCall"].(map[string]any); ok {
						fcs = append(fcs, fc)
					}
					if fr, ok := pObj["functionResponse"].(map[string]any); ok {
						frs = append(frs, fr)
					}
				}
			}
			if len(fcs) != 3 || len(frs) != 3 {
				t.Fatalf("expected 3 functionCall & 3 functionResponse in final packet, got %d/%d", len(fcs), len(frs))
			}
			for i, wantID := range tc.wantWireIDs {
				gotFCID, hasFCID := fcs[i]["id"]
				gotFRID, hasFRID := frs[i]["id"]
				if wantID == "" {
					if hasFCID || hasFRID {
						t.Fatalf("hop %d omitted ID leaked on wire: fc=%+v fr=%+v", i, fcs[i], frs[i])
					}
				} else {
					if !hasFCID || gotFCID != wantID || !hasFRID || gotFRID != wantID {
						t.Fatalf("hop %d explicit ID mismatch on wire: fc=%+v fr=%+v want=%q", i, fcs[i], frs[i], wantID)
					}
				}
				respObj, _ := frs[i]["response"].(map[string]any)
				resStr, _ := respObj["result"].(string)
				if resStr != observed[i].Output {
					t.Fatalf("hop %d continuation result mismatch: got %q want %q", i, resStr, observed[i].Output)
				}
			}
		})
	}
}

func TestDirectGeminiSameBatchMixedIDCollisionBothOrders(t *testing.T) {
	ctx := context.Background()

	for _, omittedFirst := range []bool{true, false} {
		name := "omitted_then_explicit_same_batch"
		if !omittedFirst {
			name = "explicit_then_omitted_same_batch"
		}
		t.Run(name, func(t *testing.T) {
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
				if cur == 0 {
					omittedPart := map[string]any{
						"functionCall": map[string]any{
							"name": "memory_store",
							"args": map[string]any{"action": "search", "query": "银色徽章"},
						},
					}
					explicitPart := map[string]any{
						"functionCall": map[string]any{
							"id":   "gem_call_1",
							"name": "recall_history",
							"args": map[string]any{"start_floor": 1, "end_floor": 1},
						},
					}
					parts := []map[string]any{omittedPart, explicitPart}
					if !omittedFirst {
						parts = []map[string]any{explicitPart, omittedPart}
					}
					payload = map[string]any{
						"candidates": []map[string]any{{
							"content":      map[string]any{"role": "model", "parts": parts},
							"finishReason": "STOP",
						}},
					}
				} else {
					payload = map[string]any{
						"candidates": []map[string]any{{
							"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": "同批完成"}}},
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
			if err := eng.RunTurn(runCtx, sid, "同批混合ID", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if len(observed) != 2 {
				t.Fatalf("expected 2 host observations, got %d: %+v", len(observed), observed)
			}
			for i, ev := range observed {
				if ev.Step != 0 {
					t.Fatalf("call %d expected step=0, got %d", i, ev.Step)
				}
				if strings.Contains(ev.Output, "工具调用被拒绝") || strings.Contains(ev.Output, "duplicate tool call id") {
					t.Fatalf("call %d rejected: %+v", i, ev)
				}
			}
			if omittedFirst {
				if observed[0].CallID != "" || !strings.Contains(observed[0].Output, "潮汐钟响三声") {
					t.Fatalf("call 0 (omitted) unexpected: %+v", observed[0])
				}
				if observed[1].CallID != "gem_call_1" || !strings.Contains(observed[1].Output, "旧港灯塔守望会") {
					t.Fatalf("call 1 (explicit) unexpected: %+v", observed[1])
				}
			} else {
				if observed[0].CallID != "gem_call_1" || !strings.Contains(observed[0].Output, "旧港灯塔守望会") {
					t.Fatalf("call 0 (explicit) unexpected: %+v", observed[0])
				}
				if observed[1].CallID != "" || !strings.Contains(observed[1].Output, "潮汐钟响三声") {
					t.Fatalf("call 1 (omitted) unexpected: %+v", observed[1])
				}
			}

			// Verify wire continuation preserves omitted vs explicit ID in exact positions.
			mu.Lock()
			lastReq := reqs[len(reqs)-1]
			mu.Unlock()
			var frs []map[string]any
			contents, _ := lastReq["contents"].([]any)
			for _, cRaw := range contents {
				cObj, _ := cRaw.(map[string]any)
				parts, _ := cObj["parts"].([]any)
				for _, pRaw := range parts {
					pObj, _ := pRaw.(map[string]any)
					if fr, ok := pObj["functionResponse"].(map[string]any); ok {
						frs = append(frs, fr)
					}
				}
			}
			if len(frs) != 2 {
				t.Fatalf("expected 2 functionResponse parts, got %d", len(frs))
			}
			wantIDs := []string{"", "gem_call_1"}
			if !omittedFirst {
				wantIDs = []string{"gem_call_1", ""}
			}
			for i, wantID := range wantIDs {
				gotID, hasID := frs[i]["id"]
				if wantID == "" {
					if hasID {
						t.Fatalf("fr[%d] leaked id: %+v", i, frs[i])
					}
				} else if !hasID || gotID != wantID {
					t.Fatalf("fr[%d] id=%v want=%q", i, gotID, wantID)
				}
			}
		})
	}
}

func TestDirectChatAndResponsesMixedIDCollisionReplayAndConflict(t *testing.T) {
	ctx := context.Background()

	type protoSpec struct {
		name           string
		providerType   string
		localFirstName string
	}
	protocols := []protoSpec{
		{name: "openai_chat", providerType: "openai", localFirstName: "call_1"},
		{name: "openai_responses", providerType: "openai-responses", localFirstName: "resp_call_1"},
	}

	for _, ps := range protocols {
		t.Run(ps.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				stepNum int
				reqs    []map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				reqs = append(reqs, body)
				cur := stepNum
				stepNum++
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)

				emitChatCalls := func(calls []map[string]any) {
					chunk := map[string]any{
						"id": "cmpl-test",
						"choices": []map[string]any{{
							"index": 0,
							"delta": map[string]any{
								"role":       "assistant",
								"tool_calls": calls,
							},
							"finish_reason": "tool_calls",
						}},
					}
					raw, _ := json.Marshal(chunk)
					_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
				}
				emitRespCalls := func(calls []map[string]any) {
					for _, item := range calls {
						ev := map[string]any{
							"type": "response.output_item.done",
							"item": item,
						}
						raw, _ := json.Marshal(ev)
						_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\n", raw)
					}
					_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
				}

				switch cur {
				case 0:
					// Step 0: SAME-BATCH [omitted ID (would pick localFirstName), explicit localFirstName]
					// Plus explicit "synthetic:1" (mutating memory_store add) to test replay non-reexecution next step!
					if ps.providerType == "openai" {
						emitChatCalls([]map[string]any{
							{
								"index": 0,
								"type":  "function",
								"function": map[string]any{
									"name":      "card_lore",
									"arguments": `{"query":"银色徽章"}`,
								},
							},
							{
								"index": 1,
								"id":    ps.localFirstName,
								"type":  "function",
								"function": map[string]any{
									"name":      "recall_history",
									"arguments": `{"start_floor":1,"end_floor":1}`,
								},
							},
							{
								"index": 2,
								"id":    "synthetic:1",
								"type":  "function",
								"function": map[string]any{
									"name":      "update_vars",
									"arguments": `{"patch":{"replay_marker":"once"}}`,
								},
							},
						})
					} else {
						emitRespCalls([]map[string]any{
							{
								"type":      "function_call",
								"call_id":   "",
								"name":      "card_lore",
								"arguments": `{"query":"银色徽章"}`,
							},
							{
								"type":      "function_call",
								"call_id":   ps.localFirstName,
								"name":      "recall_history",
								"arguments": `{"start_floor":1,"end_floor":1}`,
							},
							{
								"type":      "function_call",
								"call_id":   "synthetic:1",
								"name":      "update_vars",
								"arguments": `{"patch":{"replay_marker":"once"}}`,
							},
						})
					}
				case 1:
					// Step 1:
					//  (a) Cross-step omitted ID -> fresh synthetic key, succeeds
					//  (b) Same explicit ID "synthetic:1" with IDENTICAL args -> MUST replay cleanly WITHOUT re-executing update_vars!
					//  (c) Same explicit ID localFirstName with DIFFERENT args -> MUST be rejected with ErrCallIDConflict!
					if ps.providerType == "openai" {
						emitChatCalls([]map[string]any{
							{
								"index": 0,
								"type":  "function",
								"function": map[string]any{
									"name":      "memory_store",
									"arguments": `{"action":"search","query":"银色徽章"}`,
								},
							},
							{
								"index": 1,
								"id":    "synthetic:1",
								"type":  "function",
								"function": map[string]any{
									"name":      "update_vars",
									"arguments": `{"patch":{"replay_marker":"once"}}`,
								},
							},
							{
								"index": 2,
								"id":    ps.localFirstName,
								"type":  "function",
								"function": map[string]any{
									"name":      "card_lore",
									"arguments": `{"query":"不同参数触发冲突"}`,
								},
							},
						})
					} else {
						emitRespCalls([]map[string]any{
							{
								"type":      "function_call",
								"call_id":   "",
								"name":      "memory_store",
								"arguments": `{"action":"search","query":"银色徽章"}`,
							},
							{
								"type":      "function_call",
								"call_id":   "synthetic:1",
								"name":      "update_vars",
								"arguments": `{"patch":{"replay_marker":"once"}}`,
							},
							{
								"type":      "function_call",
								"call_id":   ps.localFirstName,
								"name":      "card_lore",
								"arguments": `{"query":"不同参数触发冲突"}`,
							},
						})
					}
				default:
					if ps.providerType == "openai" {
						_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-end\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"全部验证完成\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					} else {
						_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"全部验证完成\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
					}
				}
				if flusher != nil {
					flusher.Flush()
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			st, err := store.Open(filepath.Join(dir, ps.name+".db"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			if _, err := st.SaveSettings(ctx, store.AppSettings{
				RuntimeMode:  "direct",
				ProviderType: ps.providerType,
				BaseURL:      srv.URL + "/v1",
				APIKey:       "sk-synth-chat-resp",
				DefaultModel: "gpt-synth-test",
				UserName:     "旅人",
			}); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			eng := NewEngine(st)
			eng.SetAllowLoopbackUpstream(true)
			sess, err := st.CreateSession(ctx, "sess-"+ps.name, store.ScratchCardID, "Mixed ID Test", "旧港灯塔守望会的银色徽章。", `{}`)
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if _, err := st.AddMemory(ctx, store.ScratchCardID, "fact", "银色徽章旧约：潮汐钟响三声时凭徽章启封地下密室。"); err != nil {
				t.Fatalf("AddMemory: %v", err)
			}

			var (
				obsMu    sync.Mutex
				observed []W9HostToolReturnEvidence
				traces   []StreamEvent
			)
			runCtx := WithW9HostToolObserver(ctx, func(ev W9HostToolReturnEvidence) {
				obsMu.Lock()
				observed = append(observed, ev)
				obsMu.Unlock()
			})
			if err := eng.RunTurn(runCtx, sess.ID, "验证Chat与Responses混合ID与重放冲突", false, func(ev StreamEvent) {
				if ev.Type == "tool_trace" {
					obsMu.Lock()
					traces = append(traces, ev)
					obsMu.Unlock()
				}
			}); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}

			if len(observed) != 6 {
				t.Fatalf("expected 6 host tool observations, got %d: %+v", len(observed), observed)
			}
			// Step 0, call 0 (omitted ID): must NOT collide with explicit ps.localFirstName on wire or idempotency!
			if observed[0].CallID == ps.localFirstName || observed[0].CallID == "" {
				t.Fatalf("step 0 omitted call got bad wire CallID=%q (collided with %q)", observed[0].CallID, ps.localFirstName)
			}
			if strings.Contains(observed[0].Output, "工具调用被拒绝") {
				t.Fatalf("step 0 omitted call rejected: %+v", observed[0])
			}
			// Step 0, call 1 (explicit ps.localFirstName): executed cleanly!
			if observed[1].CallID != ps.localFirstName || !strings.Contains(observed[1].Output, "旧港灯塔守望会") {
				t.Fatalf("step 0 explicit %s call unexpected: %+v", ps.localFirstName, observed[1])
			}
			// Step 0, call 2 (explicit "synthetic:1"): executed cleanly!
			if observed[2].CallID != "synthetic:1" || strings.Contains(observed[2].Output, "工具调用被拒绝") {
				t.Fatalf("step 0 explicit synthetic:1 call unexpected: %+v", observed[2])
			}
			// Step 1, call 0 (omitted ID): executed cleanly!
			if strings.Contains(observed[3].Output, "工具调用被拒绝") || !strings.Contains(observed[3].Output, "潮汐钟响三声") {
				t.Fatalf("step 1 omitted call unexpected: %+v", observed[3])
			}
			// Step 1, call 1 (duplicate explicit "synthetic:1" with IDENTICAL args): replayed cleanly WITHOUT re-executing!
			if observed[4].CallID != "synthetic:1" || observed[4].Output != observed[2].Output {
				t.Fatalf("step 1 replay output mismatch: got %+v want %q", observed[4], observed[2].Output)
			}
			if len(traces) < 5 || traces[4].ToolDetail != "已复用同一回合结果" {
				t.Fatalf("expected replay trace detail on call 4, got traces=%+v", traces)
			}
			// Step 1, call 2 (duplicate explicit ps.localFirstName with DIFFERENT args): MUST be rejected!
			if observed[5].CallID != ps.localFirstName || !strings.Contains(observed[5].Output, "duplicate tool call id with different arguments") {
				t.Fatalf("step 1 conflicting explicit ID must be rejected, got: %+v", observed[5])
			}

			// Prove update_vars committed its patch AND executed ONLY ONCE (1 tool_allowed + 1 tool_replayed, never 2 executions)!
			updatedSess, err := st.GetSession(ctx, sess.ID)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			if !strings.Contains(updatedSess.VarsJSON, `"replay_marker":"once"`) {
				t.Fatalf("expected committed update_vars patch in VarsJSON, got %q", updatedSess.VarsJSON)
			}
			audits, err := st.ListTurnAudit(ctx, sess.ID, 50)
			if err != nil {
				t.Fatalf("ListTurnAudit: %v", err)
			}
			var allowedUpdateVars, replayedUpdateVars, deniedConflict int
			for _, a := range audits {
				if a.ToolName == "update_vars" && a.Action == "tool_allowed" {
					allowedUpdateVars++
				}
				if a.ToolName == "update_vars" && a.Action == "tool_replayed" {
					replayedUpdateVars++
				}
				if a.Action == "tool_denied" && strings.Contains(a.Detail, "different args") {
					deniedConflict++
				}
			}
			if allowedUpdateVars != 1 || replayedUpdateVars != 1 || deniedConflict != 1 {
				t.Fatalf("expected audit counts allowed=1 replayed=1 conflict=1, got allowed=%d replayed=%d conflict=%d (audits=%+v)",
					allowedUpdateVars, replayedUpdateVars, deniedConflict, audits)
			}
			mu.Lock()
			reqCount := len(reqs)
			mu.Unlock()
			if reqCount != 3 {
				t.Fatalf("expected 3 upstream requests, got %d", reqCount)
			}
		})

		t.Run(ps.name+"_cross_step_omitted_then_explicit_same_wire_name", func(t *testing.T) {
			var (
				mu      sync.Mutex
				stepNum int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				cur := stepNum
				stepNum++
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)

				switch cur {
				case 0:
					// Step 0: ONLY omitted ID -> local wire ID will be ps.localFirstName ("call_1" / "resp_call_1")
					if ps.providerType == "openai" {
						_, _ = fmt.Fprint(w, "data: {\"id\":\"c0\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"银色徽章\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
					} else {
						_, _ = fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"\",\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"银色徽章\\\"}\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
					}
				case 1:
					// Step 1: FIRST explicit ID literally named ps.localFirstName ("call_1" / "resp_call_1")!
					// Must NOT collide with Step 0's synthetic idempotency key!
					if ps.providerType == "openai" {
						_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":\"recall_history\",\"arguments\":\"{\\\"start_floor\\\":1,\\\"end_floor\\\":1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", ps.localFirstName)
					} else {
						_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":%q,\"name\":\"recall_history\",\"arguments\":\"{\\\"start_floor\\\":1,\\\"end_floor\\\":1}\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n", ps.localFirstName)
					}
				default:
					if ps.providerType == "openai" {
						_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"跨步同名验证通过\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					} else {
						_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"跨步同名验证通过\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
					}
				}
				if flusher != nil {
					flusher.Flush()
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			st, err := store.Open(filepath.Join(dir, ps.name+"-xstep.db"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if _, err := st.SaveSettings(ctx, store.AppSettings{
				RuntimeMode:  "direct",
				ProviderType: ps.providerType,
				BaseURL:      srv.URL + "/v1",
				APIKey:       "sk-synth-xstep",
				DefaultModel: "gpt-synth-test",
				UserName:     "旅人",
			}); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			eng := NewEngine(st)
			eng.SetAllowLoopbackUpstream(true)
			sess, err := st.CreateSession(ctx, "sess-xstep-"+ps.name, store.ScratchCardID, "Cross-Step Test", "旧港灯塔守望会的银色徽章。", `{}`)
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}

			var (
				obsMu    sync.Mutex
				observed []W9HostToolReturnEvidence
			)
			runCtx := WithW9HostToolObserver(ctx, func(ev W9HostToolReturnEvidence) {
				obsMu.Lock()
				observed = append(observed, ev)
				obsMu.Unlock()
			})
			if err := eng.RunTurn(runCtx, sess.ID, "跨步先缺ID后显式同名", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if len(observed) != 2 {
				t.Fatalf("expected 2 host observations, got %d: %+v", len(observed), observed)
			}
			if observed[0].Step != 0 || strings.Contains(observed[0].Output, "工具调用被拒绝") {
				t.Fatalf("hop 0 omitted call unexpected: %+v", observed[0])
			}
			if observed[1].Step != 1 || observed[1].CallID != ps.localFirstName || strings.Contains(observed[1].Output, "工具调用被拒绝") || !strings.Contains(observed[1].Output, "旧港灯塔守望会") {
				t.Fatalf("hop 1 explicit %s call was rejected or failed: %+v", ps.localFirstName, observed[1])
			}
		})
	}
}
