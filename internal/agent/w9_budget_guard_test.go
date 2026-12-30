package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func w9FloatPtr(v float64) *float64 { return &v }

func w9SyntheticPrices() W9SyntheticPriceTable {
	return W9SyntheticPriceTable{
		Version:                 "synthetic-w9-v1",
		InputPerMillionUSD:      w9FloatPtr(2.0),
		OutputPerMillionUSD:     w9FloatPtr(8.0),
		CacheReadPerMillionUSD:  w9FloatPtr(0.5),
		CacheWritePerMillionUSD: w9FloatPtr(2.5),
		SurchargeMaxUSD:         w9FloatPtr(0.0),
		RequireCostBound:        true,
	}
}

func w9VerifiedBound(maxIn, maxOut int64) *W9RequestUpperBound {
	return &W9RequestUpperBound{
		MaxInputTokens:  maxIn,
		MaxOutputTokens: maxOut,
	}
}

func w9FourStepResponsesServer(t *testing.T, chatHits, respHits, totalHits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model requires /v1/responses endpoint","type":"invalid_request_error"}}`))
			return
		case "/v1/responses":
			step := respHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			switch step {
			case 1:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc1","name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			case 2:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc2","name":"recall_history","arguments":"{\"start_floor\":1,\"end_floor\":2}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":110,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			case 3:
				fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"rc3","name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"北境档案\"}"}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"output_tokens":15}}}`)
				fmt.Fprintln(w)
			default:
				fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"W9-5 四步固定对照完成。"}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":130,"output_tokens":20}}}`)
				fmt.Fprintln(w)
			}
		default:
			http.NotFound(w, r)
		}
	}))
}

func w9FourStepNativeChatServer(t *testing.T, chatHits, totalHits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		step := chatHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"nc1","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15,"total_tokens":115}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		case 2:
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"nc2","type":"function","function":{"name":"recall_history","arguments":"{\"start_floor\":1,\"end_floor\":2}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":110,"completion_tokens":15,"total_tokens":125}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		case 3:
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"nc3","type":"function","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"北境档案\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":15,"total_tokens":135}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		default:
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"W9-5 原生 Chat 四步对照完成。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":130,"completion_tokens":20,"total_tokens":150}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}
	}))
}

func setupW9BudgetEnv(t *testing.T, baseURL string, extra func(*store.AppSettings)) (*wvEnv, string) {
	t.Helper()
	ctx := context.Background()
	env := newWVEnvWithCard(t, w9StrictCardDoc(), nil)
	cfg := store.AppSettings{
		ProviderType: "openai",
		BaseURL:      baseURL + "/v1",
		APIKey:       "fixture-only",
		DefaultModel: "w9-synth",
		UserName:     "W9BudgetTester",
	}
	if extra != nil {
		extra(&cfg)
	}
	if _, err := env.st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings base: %v", err)
	}
	// Second save if budget scope fields were set (Store.SaveSettings resets Window/Retry on scope change).
	if cfg.ContextWindow > 0 || cfg.ContextRetry {
		if _, err := env.st.SaveSettings(ctx, cfg); err != nil {
			t.Fatalf("SaveSettings budget: %v", err)
		}
	}
	sid := "w9_budget_" + strings.ReplaceAll(t.Name(), "/", "_")
	seedW9StrictScene(t, env.st, env.cardID, sid)
	return env, sid
}

// TestW9BudgetDirectFourStepResponsesFixedControl verifies the W9-5 fixed controls:
//   - Direct 4-step Responses: cap=4 intercepts 5th packet before send & commits 0 turns;
//     cap=5 allows exact 1+4=5 HTTP attempts, 3 tools, 1 turn commit.
//   - Native Chat 4-step: exact 4 HTTP attempts, 0 protocol fallbacks, 3 tools, 1 turn commit.
func TestW9BudgetDirectFourStepResponsesFixedControl(t *testing.T) {
	t.Run("responses_cap_4_intercepts_5th_before_send_no_commit", func(t *testing.T) {
		var chatHits, respHits, totalHits atomic.Int32
		srv := w9FourStepResponsesServer(t, &chatHits, &respHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		batch := NewW9BatchBudget(W9BudgetCaps{MaxQuestionHTTPAttempts: 4}, W9SyntheticPriceTable{}, nil)
		q := batch.NewQuestion(nil)
		ctx := WithW9BudgetGuard(context.Background(), q)

		err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9HTTPCapExceed) {
			t.Fatalf("cap=4 expected ErrW9HTTPCapExceed, got %v", err)
		}
		if chatHits.Load() != 1 || respHits.Load() != 3 || totalHits.Load() != 4 {
			t.Fatalf("cap=4 upstream mismatch: chat=%d resp=%d total=%d, want 1/3/4", chatHits.Load(), respHits.Load(), totalHits.Load())
		}
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 4 || snap.InterceptedBeforeSend != 1 || snap.ProtocolFallbacks != 1 {
			t.Fatalf("cap=4 snapshot mismatch: reserved=%d intercepted=%d fallbacks=%d", snap.SenderReservedHTTP, snap.InterceptedBeforeSend, snap.ProtocolFallbacks)
		}
		if snap.ToolCalls != 3 {
			t.Fatalf("cap=4 expected 3 tool executions before 5th attempt, got %d", snap.ToolCalls)
		}
		if snap.MockReported.InputTokens != 330 || snap.MockReported.OutputTokens != 45 {
			t.Fatalf("cap=4 already-incurred usage must NOT roll back: got in=%d out=%d, want 330/45", snap.MockReported.InputTokens, snap.MockReported.OutputTokens)
		}
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("cap=4 must not commit partial assistant turn: before=%d after=%d", len(turnsBefore), len(turnsAfter))
		}
	})

	t.Run("responses_cap_5_allows_exact_1_plus_4_and_commits", func(t *testing.T) {
		var chatHits, respHits, totalHits atomic.Int32
		srv := w9FourStepResponsesServer(t, &chatHits, &respHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		batch := NewW9BatchBudget(W9BudgetCaps{MaxQuestionHTTPAttempts: 5}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		q := batch.NewQuestion(nil)
		ctx := WithW9BudgetGuard(context.Background(), q)

		if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("cap=5 unexpected error: %v", err)
		}
		if chatHits.Load() != 1 || respHits.Load() != 4 || totalHits.Load() != 5 {
			t.Fatalf("cap=5 upstream mismatch: chat=%d resp=%d total=%d, want 1/4/5", chatHits.Load(), respHits.Load(), totalHits.Load())
		}
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 5 || snap.InterceptedBeforeSend != 0 || snap.LogicalSteps != 4 || snap.ProtocolFallbacks != 1 || snap.Failures != 1 {
			t.Fatalf("cap=5 snapshot mismatch: %+v", snap)
		}
		if snap.ToolCalls != 3 {
			t.Fatalf("cap=5 expected 3 tool calls, got %d", snap.ToolCalls)
		}
		// 1st Chat 400 had unknown usage -> held conservatively; 4 Responses had known usage -> settled.
		if snap.MockReported.UnknownSettlementCount != 1 || snap.MockReported.HeldUnknownSyntheticUSD <= 0 {
			t.Fatalf("expected 1 failed Chat 400 to keep reservation held: %+v", snap.MockReported)
		}
		if snap.ActualBilled.ConfirmedUSD != nil || snap.ActualBilled.ConfirmedBillableRequests != nil {
			t.Fatalf("synthetic loopback must keep actual_billed unknown (nil), got %+v", snap.ActualBilled)
		}
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore)+1 {
			t.Fatalf("cap=5 expected 1 committed assistant turn, got delta=%d", len(turnsAfter)-len(turnsBefore))
		}
	})

	t.Run("native_chat_4_steps_remains_4_http_attempts", func(t *testing.T) {
		var chatHits, totalHits atomic.Int32
		srv := w9FourStepNativeChatServer(t, &chatHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		batch := NewW9BatchBudget(W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxLogicalSteps: 4}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		q := batch.NewQuestion(nil)
		ctx := WithW9BudgetGuard(context.Background(), q)

		if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("native chat 4-step unexpected error: %v", err)
		}
		if chatHits.Load() != 4 || totalHits.Load() != 4 {
			t.Fatalf("native chat expected 4 HTTP attempts, got chat=%d total=%d", chatHits.Load(), totalHits.Load())
		}
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 4 || snap.LogicalSteps != 4 || snap.ProtocolFallbacks != 0 || snap.ToolCalls != 3 {
			t.Fatalf("native chat snapshot mismatch: %+v", snap)
		}
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore)+1 {
			t.Fatalf("native chat expected 1 committed turn, got delta=%d", len(turnsAfter)-len(turnsBefore))
		}
	})
}

// TestW9BudgetMultiDimensionalCaps verifies simultaneous enforcement of logical steps,
// single & cumulative tool outputs, input/output tokens, and batch vs question HTTP caps.
func TestW9BudgetMultiDimensionalCaps(t *testing.T) {
	t.Run("logical_steps_cap", func(t *testing.T) {
		var chatHits, totalHits atomic.Int32
		srv := w9FourStepNativeChatServer(t, &chatHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxLogicalSteps: 2, MaxQuestionHTTPAttempts: 10}, W9SyntheticPriceTable{}, nil)
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9LogicalStepCapExceed) {
			t.Fatalf("expected ErrW9LogicalStepCapExceed, got %v", err)
		}
		if totalHits.Load() != 2 || q.Snapshot().SenderReservedHTTP != 2 || q.Snapshot().InterceptedBeforeSend != 1 {
			t.Fatalf("logical step cap mismatch: hits=%d snap=%+v", totalHits.Load(), q.Snapshot())
		}
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("logical step cap must not commit partial turn")
		}
	})

	t.Run("single_and_cumulative_tool_output_caps", func(t *testing.T) {
		var chatHits, totalHits atomic.Int32
		srv := w9FourStepNativeChatServer(t, &chatHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		// Single tool output cap of 10 bytes must trip right after step 1's card_lore tool, before step 2 sends.
		qSingle := NewW9QuestionBudget(nil, W9BudgetCaps{MaxSingleToolOutputBytes: 10}, W9SyntheticPriceTable{}, nil)
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), qSingle), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9ToolOutputCapExceed) {
			t.Fatalf("expected ErrW9ToolOutputCapExceed (single), got %v", err)
		}
		if totalHits.Load() != 1 {
			t.Fatalf("single tool output cap must stop before 2nd HTTP send, got %d hits", totalHits.Load())
		}
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("single tool output cap must not commit partial turn")
		}

		// Measure first tool output byte size, then set cumulative cap just above 1 tool so tool 2 trips before 3rd send.
		firstToolBytes := qSingle.Snapshot().SingleToolOutputMaxBytes
		if firstToolBytes <= 10 {
			t.Fatalf("expected first tool output > 10 bytes, got %d", firstToolBytes)
		}
		chatHits.Store(0)
		totalHits.Store(0)
		qCum := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxSingleToolOutputBytes:     firstToolBytes * 10,
			MaxCumulativeToolOutputBytes: firstToolBytes + 1,
		}, W9SyntheticPriceTable{}, nil)
		err = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), qCum), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9ToolOutputCapExceed) {
			t.Fatalf("expected ErrW9ToolOutputCapExceed (cumulative), got %v", err)
		}
		if totalHits.Load() != 2 {
			t.Fatalf("cumulative tool output cap must stop before 3rd HTTP send, got %d hits", totalHits.Load())
		}
	})

	t.Run("input_and_output_token_caps", func(t *testing.T) {
		var chatHits, totalHits atomic.Int32
		srv := w9FourStepNativeChatServer(t, &chatHits, &totalHits)
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, nil)

		// Verified output token bound (512) > MaxOutputTokens (256) -> refuses BEFORE 1st packet leaves client!
		qOut := NewW9QuestionBudget(nil, W9BudgetCaps{MaxOutputTokens: 256}, W9SyntheticPriceTable{}, w9VerifiedBound(100, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), qOut), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("expected ErrW9TokenCapExceed (output), got %v", err)
		}
		if totalHits.Load() != 0 {
			t.Fatalf("output token cap must send 0 packets, got %d", totalHits.Load())
		}

		// Input token cap = 150 -> step 1 reports 100 input tokens; step 2 projected (100+100=200 > 150) refused BEFORE send!
		qIn := NewW9QuestionBudget(nil, W9BudgetCaps{MaxInputTokens: 150}, W9SyntheticPriceTable{}, w9VerifiedBound(100, 64))
		err = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), qIn), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("expected ErrW9TokenCapExceed (input), got %v", err)
		}
		if totalHits.Load() != 1 {
			t.Fatalf("input token cap must stop before 2nd packet, got %d hits", totalHits.Load())
		}
	})

	t.Run("batch_http_cap_across_multiple_questions", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n%2 == 1 {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"bc1","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}]}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":80,"completion_tokens":10}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
				return
			}
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"批内问题完成。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":12}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid1 := setupW9BudgetEnv(t, srv.URL, nil)
		sid2 := sid1 + "_q2"
		seedW9StrictScene(t, env.st, env.cardID, sid2)
		q2TurnsBefore, _ := env.st.ListTurns(context.Background(), sid2)

		batch := NewW9BatchBudget(W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 3}, W9SyntheticPriceTable{}, nil)
		q1 := batch.NewQuestion(nil)
		if err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q1), sid1, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("Q1 unexpected error: %v", err)
		}
		q2 := batch.NewQuestion(nil)
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid2, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9HTTPCapExceed) {
			t.Fatalf("Q2 expected batch HTTP cap error, got %v", err)
		}
		if hits.Load() != 3 || batch.Snapshot().SenderReservedHTTP != 3 || batch.Snapshot().InterceptedBeforeSend != 1 {
			t.Fatalf("batch cap mismatch: hits=%d snap=%+v", hits.Load(), batch.Snapshot())
		}
		q2TurnsAfter, _ := env.st.ListTurns(context.Background(), sid2)
		if len(q2TurnsAfter) != len(q2TurnsBefore) {
			t.Fatalf("Q2 hit batch cap and must not commit")
		}
	})
}

// TestW9BudgetUnknownPriceBoundAndSettlement verifies fail-closed refusal on unknown
// unit price or cost upper bound, non-refund of unknown settlements, and strict 3-column separation.
func TestW9BudgetUnknownPriceBoundAndSettlement(t *testing.T) {
	t.Run("unknown_unit_price_and_unknown_bound_refused_before_send", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		env, sid := setupW9BudgetEnv(t, srv.URL, nil)

		cases := []struct {
			name  string
			price W9SyntheticPriceTable
			bound *W9RequestUpperBound
		}{
			{
				name:  "nil_input_price",
				price: W9SyntheticPriceTable{OutputPerMillionUSD: w9FloatPtr(8), SurchargeMaxUSD: w9FloatPtr(0), RequireCostBound: true},
				bound: w9VerifiedBound(1000, 256),
			},
			{
				name:  "nil_surcharge_bound",
				price: W9SyntheticPriceTable{InputPerMillionUSD: w9FloatPtr(2), OutputPerMillionUSD: w9FloatPtr(8), CacheReadPerMillionUSD: w9FloatPtr(0.5), RequireCostBound: true},
				bound: w9VerifiedBound(1000, 256),
			},
			{
				name:  "nil_cache_read_price",
				price: W9SyntheticPriceTable{InputPerMillionUSD: w9FloatPtr(2), OutputPerMillionUSD: w9FloatPtr(8), SurchargeMaxUSD: w9FloatPtr(0), RequireCostBound: true},
				bound: w9VerifiedBound(1000, 256),
			},
			{
				name:  "nil_cache_write_price_with_prefix_bound",
				price: W9SyntheticPriceTable{InputPerMillionUSD: w9FloatPtr(2), OutputPerMillionUSD: w9FloatPtr(8), CacheReadPerMillionUSD: w9FloatPtr(0.5), SurchargeMaxUSD: w9FloatPtr(0), RequireCostBound: true},
				bound: &W9RequestUpperBound{MaxInputTokens: 1000, MaxOutputTokens: 256, MaxPrefixTokens: 100},
			},
			{
				name:  "nil_media_surcharge_with_inline_media",
				price: w9SyntheticPrices(),
				bound: &W9RequestUpperBound{MaxInputTokens: 1000, MaxOutputTokens: 256, HasInlineMedia: true},
			},
			{
				name:  "missing_verified_bound_heuristic_not_allowed",
				price: w9SyntheticPrices(),
				bound: nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionSyntheticUSD: w9FloatPtr(1.0)}, tc.price, tc.bound)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err, ErrW9UnknownPriceOrBound) {
					t.Fatalf("%s: expected ErrW9UnknownPriceOrBound, got %v", tc.name, err)
				}
				if hits.Load() != 0 {
					t.Fatalf("%s: must send 0 packets when price/bound is unknown, got %d", tc.name, hits.Load())
				}
				snap := q.Snapshot()
				if snap.Estimated.IsCostUpperBound {
					t.Fatalf("heuristic estimate must never be marked as a cost upper bound")
				}
				if snap.InterceptedBeforeSend != 1 {
					t.Fatalf("%s: expected 1 pre-send interception, got %d", tc.name, snap.InterceptedBeforeSend)
				}
			})
		}
	})

	t.Run("unknown_settlement_stays_held_and_blocks_next_send", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			// Return HTTP 200 SSE with NO usage field (unknown settlement).
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"无用量回执回复。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid1 := setupW9BudgetEnv(t, srv.URL, nil)
		sid2 := sid1 + "_second"
		seedW9StrictScene(t, env.st, env.cardID, sid2)

		// Per-request CostUpper = (1000/1e6)*2 + (1000/1e6)*8 = 0.002 + 0.008 = $0.010.
		// Batch cap = $0.015: 1st request succeeds with unknown usage -> $0.010 stays HELD (NOT refunded!).
		// 2nd request needs $0.010 -> $0.010 + $0.010 = $0.020 > $0.015 -> REFUSED BEFORE SEND!
		batch := NewW9BatchBudget(
			W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(0.015)},
			w9SyntheticPrices(),
			w9VerifiedBound(1000, 1000),
		)
		if err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), batch.NewQuestion(nil)), sid1, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("1st turn unexpected error: %v", err)
		}
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), batch.NewQuestion(nil)), sid2, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9CostCapExceed) {
			t.Fatalf("2nd turn expected ErrW9CostCapExceed because 1st unknown settlement stayed held, got %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("2nd turn must be intercepted before send, got %d total upstream hits", hits.Load())
		}
		snap := batch.Snapshot()
		if snap.MockReported.HeldUnknownSyntheticUSD < 0.0099 || snap.MockReported.SettledSyntheticUSD != 0 || snap.MockReported.UnknownSettlementCount != 1 {
			t.Fatalf("unknown settlement must stay held, got %+v", snap.MockReported)
		}
		if snap.MockReported.PendingReservedSyntheticUSD != 0 {
			t.Fatalf("pending reserved should be 0 after settlement, got %f", snap.MockReported.PendingReservedSyntheticUSD)
		}
		// Verify strict 3-column JSON separation.
		raw, _ := json.Marshal(snap)
		if !strings.Contains(string(raw), `"confirmed_usd":null`) || !strings.Contains(string(raw), `"is_cost_upper_bound":false`) {
			t.Fatalf("unexpected 3-column JSON serialization: %s", raw)
		}
	})
}

// TestW9BudgetSeparatedAccountingFailuresRetriesRollups verifies separated recording of
// failures, retries (ContextRetry), and sync TTL rollups alongside 3-column accounting.
func TestW9BudgetSeparatedAccountingFailuresRetriesRollups(t *testing.T) {
	t.Run("context_retry_recorded_separately_from_logical_steps", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"too long"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"重试后成功。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":10}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, func(cfg *store.AppSettings) {
			cfg.ContextWindow = 65536
			cfg.ContextRetry = true
		})
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxLogicalSteps: 1, MaxQuestionHTTPAttempts: 2}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("ContextRetry turn failed: %v", err)
		}
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 2 || snap.LogicalSteps != 1 || snap.Retries != 1 || snap.Failures != 1 {
			t.Fatalf("retry accounting mismatch: %+v", snap)
		}
	})

	t.Run("sync_ttl_rollup_recorded_separately", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(string(bodyBytes), "归档") {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"<chapter_card><title>W9归档</title><summary>合成摘要</summary><state>正常</state></chapter_card>"}}]}`)
			} else {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"归档后主回复。"}}]}`)
			}
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":60,"completion_tokens":15}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, func(cfg *store.AppSettings) {
			cfg.MagicContextEnabled = true
			cfg.IdleRollupEnabled = false
			cfg.CacheTTLSeconds = 1
			cfg.HotWindowTurns = 2
			cfg.RollupChunkTurns = 4
		})
		// Seed extra turns and wait past CacheTTLSeconds=1 so sync TTL rollup fires.
		ctx := context.Background()
		for i := 0; i < 4; i++ {
			_, _ = env.st.AppendTurn(ctx, sid, "assistant", fmt.Sprintf("旧助手楼 %d", i), "{}")
			_, _ = env.st.AppendTurn(ctx, sid, "user", fmt.Sprintf("旧用户楼 %d", i), "")
		}
		time.Sleep(1100 * time.Millisecond)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 3}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := env.eng.RunTurn(WithW9BudgetGuard(ctx, q), sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("rollup turn failed: %v", err)
		}
		snap := q.Snapshot()
		if snap.Rollups != 1 || snap.SenderReservedHTTP != 2 || snap.LogicalSteps != 1 || hits.Load() != 2 {
			t.Fatalf("rollup accounting mismatch: hits=%d snap=%+v", hits.Load(), snap)
		}
	})
}

// TestW9BudgetConcurrentRaceLastQuotaSlot verifies under -race that concurrent goroutines
// racing for the last HTTP slot or last synthetic USD slot allow AT MOST ONE winner.
func TestW9BudgetConcurrentRaceLastQuotaSlot(t *testing.T) {
	runRace := func(t *testing.T, caps W9BudgetCaps, price W9SyntheticPriceTable, bound *W9RequestUpperBound) {
		t.Helper()
		var upstreamHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"唯一胜出者。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":1000}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, baseSID := setupW9BudgetEnv(t, srv.URL, nil)
		const workers = 16
		sids := make([]string, workers)
		for i := 0; i < workers; i++ {
			sids[i] = fmt.Sprintf("%s_race_%d", baseSID, i)
			seedW9StrictScene(t, env.st, env.cardID, sids[i])
		}

		batch := NewW9BatchBudget(caps, price, bound)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var winners atomic.Int32
		var budgetErrors atomic.Int32

		for i := 0; i < workers; i++ {
			sid := sids[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), batch.NewQuestion(nil)), sid, "", false, func(StreamEvent) {})
				if err == nil {
					winners.Add(1)
				} else if errors.Is(err, ErrW9BudgetExceeded) {
					budgetErrors.Add(1)
				} else {
					t.Errorf("unexpected non-budget error in race: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		if winners.Load() != 1 || upstreamHits.Load() != 1 {
			t.Fatalf("last-slot race must allow at most 1 winner: winners=%d upstreamHits=%d", winners.Load(), upstreamHits.Load())
		}
		if budgetErrors.Load() != workers-1 {
			t.Fatalf("expected %d pre-send budget refusals, got %d", workers-1, budgetErrors.Load())
		}
		snap := batch.Snapshot()
		if snap.SenderReservedHTTP != 1 || snap.InterceptedBeforeSend != workers-1 {
			t.Fatalf("batch race snapshot mismatch: reserved=%d intercepted=%d", snap.SenderReservedHTTP, snap.InterceptedBeforeSend)
		}
	}

	t.Run("last_http_slot_16_goroutines", func(t *testing.T) {
		runRace(t, W9BudgetCaps{MaxBatchHTTPAttempts: 1}, W9SyntheticPriceTable{}, nil)
	})
	t.Run("last_synthetic_usd_slot_16_goroutines", func(t *testing.T) {
		// CostUpper = (1000/1e6)*2 + (1000/1e6)*8 = $0.010; cap = $0.015 allows strictly 1 in-flight reservation.
		runRace(t, W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(0.015)}, w9SyntheticPrices(), w9VerifiedBound(1000, 1000))
	})
}

// TestW9BudgetCancelRevocationAndNoUsageRollback verifies that cancel, permission
// revocation, or cap breach sends NO extra packets, commits NO partial turn, and
// NEVER rolls back already-incurred usage when story state rolls back.
func TestW9BudgetCancelRevocationAndNoUsageRollback(t *testing.T) {
	cases := []string{"cancel_mid_turn", "revocation_mid_turn", "cap_breach_mid_turn"}
	for _, mode := range cases {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var revoked atomic.Bool
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				if n == 1 {
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"半截正文...","tool_calls":[{"index":0,"id":"cr1","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"北境档案\"}"}}]}}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":123,"completion_tokens":17}}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: [DONE]`)
					fmt.Fprintln(w)
					if mode == "revocation_mid_turn" {
						revoked.Store(true)
					}
					return
				}
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"不应发出的第2包回复。"}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			}))
			defer srv.Close()

			env, sid := setupW9BudgetEnv(t, srv.URL, nil)
			turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

			caps := W9BudgetCaps{MaxQuestionHTTPAttempts: 5}
			if mode == "cap_breach_mid_turn" {
				caps.MaxQuestionHTTPAttempts = 1
			}
			q := NewW9QuestionBudget(nil, caps, w9SyntheticPrices(), w9VerifiedBound(2000, 256))
			runCtx := WithW9BudgetGuard(ctx, q)
			if mode == "revocation_mid_turn" {
				runCtx = withTurnApprovalCheck(runCtx, func() error {
					if revoked.Load() {
						return errors.New("permission revoked mid-turn")
					}
					return nil
				})
			}

			if err := env.eng.RunTurn(runCtx, sid, "", false, func(ev StreamEvent) {
				if mode == "cancel_mid_turn" && ev.Type == "tool_trace" && ev.ToolName == "card_lore" {
					cancel()
				}
			}); err == nil {
				t.Fatalf("%s: expected error, got nil", mode)
			}
			if hits.Load() != 1 {
				t.Fatalf("%s: must not send 2nd packet, got %d upstream hits", mode, hits.Load())
			}
			turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
			if len(turnsAfter) != len(turnsBefore) {
				t.Fatalf("%s: must not commit partial turn (before=%d after=%d)", mode, len(turnsBefore), len(turnsAfter))
			}
			// Already-incurred usage from packet 1 must NOT roll back!
			snap := q.Snapshot()
			if snap.SenderReservedHTTP != 1 || snap.MockReported.InputTokens != 123 || snap.MockReported.OutputTokens != 17 {
				t.Fatalf("%s: incurred usage rolled back unexpectedly: %+v", mode, snap)
			}
			usageRows, uErr := env.st.ListUsage(context.Background(), sid, 10)
			if uErr != nil {
				t.Fatalf("ListUsage: %v", uErr)
			}
			if len(usageRows) < 1 {
				t.Fatalf("%s: expected persisted usage_attempts row >= 1 after story rollback, got %d", mode, len(usageRows))
			}
		})
	}
}

// TestW9BudgetFrozenProtocolP6 verifies P6 frozen protocol enforcement:
// - google-generative-ai maps to Direct HTTP "gemini" and blocks "chat"/"responses".
// - anthropic-messages is Bundled Pi only and fails closed on Direct HTTP with 0 sends.
func TestW9BudgetFrozenProtocolP6(t *testing.T) {
	ctx := context.Background()

	t.Run("google_generative_ai_allows_gemini_and_blocks_chat", func(t *testing.T) {
		bound := &W9RequestUpperBound{
			MaxInputTokens:       4096,
			MaxOutputTokens:      512,
			EnforcePayloadBounds: true,
			FrozenProtocol:       "google-generative-ai",
		}
		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxQuestionHTTPAttempts: 4,
		}, W9SyntheticPriceTable{}, bound)

		resv, err := q.Reserve(ctx, W9SendRequest{
			Protocol:        "gemini",
			Kind:            w9AttemptMain,
			Step:            1,
			RawPayloadBytes: 256,
			DeclaredMaxOut:  128,
		})
		if err != nil {
			t.Fatalf("expected google-generative-ai to allow gemini Direct HTTP, got %v", err)
		}
		resv.Settle(W9SendOutcome{})

		if _, err := q.Reserve(ctx, W9SendRequest{
			Protocol:        "chat",
			Kind:            w9AttemptMain,
			Step:            1,
			RawPayloadBytes: 256,
			DeclaredMaxOut:  128,
		}); !errors.Is(err, ErrW9UnknownPriceOrBound) {
			t.Fatalf("expected ErrW9UnknownPriceOrBound for chat under google-generative-ai, got %v", err)
		}
		if _, err := q.Reserve(ctx, W9SendRequest{
			Protocol:        "responses",
			Kind:            w9AttemptMain,
			Step:            1,
			RawPayloadBytes: 256,
			DeclaredMaxOut:  128,
		}); !errors.Is(err, ErrW9UnknownPriceOrBound) {
			t.Fatalf("expected ErrW9UnknownPriceOrBound for responses under google-generative-ai, got %v", err)
		}
	})

	t.Run("anthropic_messages_fails_closed_on_direct_http", func(t *testing.T) {
		bound := &W9RequestUpperBound{
			MaxInputTokens:       4096,
			MaxOutputTokens:      512,
			EnforcePayloadBounds: true,
			FrozenProtocol:       "anthropic-messages",
		}
		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxQuestionHTTPAttempts: 4,
		}, W9SyntheticPriceTable{}, bound)

		for _, proto := range []string{"chat", "responses", "gemini", "anthropic-messages"} {
			if _, err := q.Reserve(ctx, W9SendRequest{
				Protocol:        proto,
				Kind:            w9AttemptMain,
				Step:            1,
				RawPayloadBytes: 256,
				DeclaredMaxOut:  128,
			}); !errors.Is(err, ErrW9UnknownPriceOrBound) {
				t.Fatalf("expected ErrW9UnknownPriceOrBound for Direct HTTP protocol=%q under anthropic-messages, got %v", proto, err)
			}
		}
		if snap := q.Snapshot(); snap.SenderReservedHTTP != 0 || snap.InterceptedBeforeSend != 4 {
			t.Fatalf("expected 0 reserved and 4 intercepted, got %+v", snap)
		}
	})
}

func TestW9BudgetThinkingCostUpperBoundParity(t *testing.T) {
	t.Run("invalid_thinking_price_fails_closed", func(t *testing.T) {
		bound := W9RequestUpperBound{
			MaxInputTokens:    1000,
			MaxOutputTokens:   500,
			MaxThinkingTokens: 250,
			FrozenProtocol:    "google-generative-ai",
		}
		for _, tc := range []struct {
			name string
			val  float64
		}{
			{name: "negative", val: -1.5},
			{name: "nan", val: math.NaN()},
			{name: "pos_inf", val: math.Inf(1)},
			{name: "neg_inf", val: math.Inf(-1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prices := w9SyntheticPrices()
				prices.ThinkingPerMillionUSD = w9FloatPtr(tc.val)
				_, err := bound.CostUpperUSD(prices)
				if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9UnknownPriceOrBound) {
					t.Fatalf("%s: expected ErrW9BudgetExceeded+ErrW9UnknownPriceOrBound, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("google_generative_ai_adds_separate_thinking_tokens", func(t *testing.T) {
		// input: 1000 / 1e6 * 2.0 = 0.002
		// output: 500 / 1e6 * max(8.0, 12.0) = 0.006
		// thinking: 2000 / 1e6 * 12.0 = 0.024
		// total = 0.032
		prices := w9SyntheticPrices()
		prices.ThinkingPerMillionUSD = w9FloatPtr(12.0)
		bound := W9RequestUpperBound{
			MaxInputTokens:    1000,
			MaxOutputTokens:   500,
			MaxThinkingTokens: 2000,
			FrozenProtocol:    "google-generative-ai",
		}
		got, err := bound.CostUpperUSD(prices)
		if err != nil {
			t.Fatalf("CostUpperUSD failed: %v", err)
		}
		want := 0.032
		if math.Abs(got-want) > 1e-12 {
			t.Fatalf("google-generative-ai custom thinking rate: got %.12f want %.12f", got, want)
		}

		// When ThinkingPerMillionUSD < OutputPerMillionUSD (e.g. 5.0 < 8.0):
		// output: 500 / 1e6 * max(8.0, 5.0) = 0.004
		// thinking: 2000 / 1e6 * 5.0 = 0.010
		// input: 0.002 -> total = 0.016
		prices.ThinkingPerMillionUSD = w9FloatPtr(5.0)
		got2, err := bound.CostUpperUSD(prices)
		if err != nil {
			t.Fatalf("CostUpperUSD failed: %v", err)
		}
		want2 := 0.016
		if math.Abs(got2-want2) > 1e-12 {
			t.Fatalf("google-generative-ai lower thinking rate: got %.12f want %.12f", got2, want2)
		}

		// When ThinkingPerMillionUSD is nil, falls back to OutputPerMillionUSD (8.0):
		// input: 0.002, output: 500/1e6*8 = 0.004, thinking: 2000/1e6*8 = 0.016 -> total = 0.022
		prices.ThinkingPerMillionUSD = nil
		got3, err := bound.CostUpperUSD(prices)
		if err != nil {
			t.Fatalf("CostUpperUSD failed: %v", err)
		}
		want3 := 0.022
		if math.Abs(got3-want3) > 1e-12 {
			t.Fatalf("google-generative-ai nil thinking rate: got %.12f want %.12f", got3, want3)
		}
	})

	t.Run("thinking_included_protocol_uses_max_output_or_thinking_rate", func(t *testing.T) {
		prices := w9SyntheticPrices()
		prices.ThinkingPerMillionUSD = w9FloatPtr(20.0) // > OutputPerMillionUSD (8.0)
		for _, proto := range []string{"openai-completions", "openai-responses", "anthropic-messages", ""} {
			bound := W9RequestUpperBound{
				MaxInputTokens:    1000,
				MaxOutputTokens:   500,
				MaxThinkingTokens: 2000, // included in MaxOutputTokens for these protocols
				FrozenProtocol:    proto,
			}
			got, err := bound.CostUpperUSD(prices)
			if err != nil {
				t.Fatalf("protocol=%q CostUpperUSD failed: %v", proto, err)
			}
			// input: 1000/1e6*2.0 = 0.002
			// output: 500/1e6*max(8.0, 20.0) = 0.010
			// total = 0.012
			want := 0.012
			if math.Abs(got-want) > 1e-12 {
				t.Fatalf("protocol=%q: got %.12f want %.12f", proto, got, want)
			}
		}
	})
}

func TestW9BudgetThinkingSplitPricingAndControls(t *testing.T) {
	splitPrices := W9SyntheticPriceTable{
		Version:                 "synthetic-gemini-split-v1",
		InputPerMillionUSD:      w9FloatPtr(1.0),
		OutputPerMillionUSD:     w9FloatPtr(1.0),
		CacheReadPerMillionUSD:  w9FloatPtr(1.0),
		CacheWritePerMillionUSD: w9FloatPtr(0.0),
		ThinkingPerMillionUSD:   w9FloatPtr(100.0),
		SurchargeMaxUSD:         w9FloatPtr(0.0),
		RequireCostBound:        true,
	}
	geminiBound := &W9RequestUpperBound{
		MaxInputTokens:    65536,
		MaxOutputTokens:   2048,
		MaxThinkingTokens: 1800,
		MaxPrefixTokens:   0,
		FrozenProtocol:    "google-generative-ai",
	}

	t.Run("gemini_exact_repro_split_pricing_blocks_packet_2_before_send", func(t *testing.T) {
		wantUpper := 0.450336
		gotUpper, err := geminiBound.CostUpperUSD(splitPrices)
		if err != nil {
			t.Fatalf("CostUpperUSD: %v", err)
		}
		if math.Abs(gotUpper-wantUpper) > 1e-12 {
			t.Fatalf("CostUpperUSD = %.12f, want %.12f", gotUpper, wantUpper)
		}

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprintln(w, `data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"card_lore","args":{"query":"北境档案"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"thoughtsTokenCount":1800,"cachedContentTokenCount":0}}`)
				fmt.Fprintln(w)
				return
			}
			fmt.Fprintln(w, `data: {"candidates":[{"content":{"parts":[{"text":"packet 2 should never be reached"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"thoughtsTokenCount":1800,"cachedContentTokenCount":0}}`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, func(cfg *store.AppSettings) {
			cfg.ProviderType = "gemini"
			cfg.BaseURL = srv.URL + "/v1beta"
			cfg.DefaultModel = "w9-6-pilot-synth"
		})
		batch := NewW9BatchBudget(W9BudgetCaps{
			MaxBatchSyntheticUSD: w9FloatPtr(0.455336),
		}, splitPrices, geminiBound)
		q := batch.NewQuestion(nil)
		err = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9CostCapExceed) {
			t.Fatalf("expected ErrW9CostCapExceed before packet 2, got %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 upstream packet before block, got %d", hits.Load())
		}
		snap := q.Snapshot()
		if math.Abs(snap.MockReported.SettledSyntheticUSD-0.18011) > 1e-12 {
			t.Fatalf("settled_usd = %.12f, want 0.18011", snap.MockReported.SettledSyntheticUSD)
		}
		if snap.MockReported.HeldUnknownSyntheticUSD != 0 || snap.MockReported.UnknownSettlementCount != 0 {
			t.Fatalf("unexpected unknown hold: %+v", snap.MockReported)
		}
		if snap.MockReported.InputTokens != 100 || snap.MockReported.OutputTokens != 1810 || snap.MockReported.ThinkingTokens != 1800 {
			t.Fatalf("unexpected token counts: in=%d out=%d think=%d",
				snap.MockReported.InputTokens, snap.MockReported.OutputTokens, snap.MockReported.ThinkingTokens)
		}
		if snap.InterceptedBeforeSend != 1 {
			t.Fatalf("expected 1 intercepted packet before send, got %d", snap.InterceptedBeforeSend)
		}
	})

	t.Run("gemini_equal_pricing_allows_packet_2", func(t *testing.T) {
		equalPrices := splitPrices
		equalPrices.ThinkingPerMillionUSD = w9FloatPtr(1.0)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprintln(w, `data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"card_lore","args":{"query":"北境档案"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"thoughtsTokenCount":1800,"cachedContentTokenCount":0}}`)
				fmt.Fprintln(w)
				return
			}
			fmt.Fprintln(w, `data: {"candidates":[{"content":{"parts":[{"text":"equal price completed"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"thoughtsTokenCount":1800,"cachedContentTokenCount":0}}`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env, sid := setupW9BudgetEnv(t, srv.URL, func(cfg *store.AppSettings) {
			cfg.ProviderType = "gemini"
			cfg.BaseURL = srv.URL + "/v1beta"
			cfg.DefaultModel = "w9-6-pilot-synth"
		})
		batch := NewW9BatchBudget(W9BudgetCaps{
			MaxBatchSyntheticUSD: w9FloatPtr(0.10),
		}, equalPrices, geminiBound)
		q := batch.NewQuestion(nil)
		if err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("equal pricing expected success, got %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("equal pricing expected 2 packets, got %d", hits.Load())
		}
		snap := q.Snapshot()
		wantSettled := 2 * 0.00191
		if math.Abs(snap.MockReported.SettledSyntheticUSD-wantSettled) > 1e-12 {
			t.Fatalf("equal pricing settled = %.12f, want %.12f", snap.MockReported.SettledSyntheticUSD, wantSettled)
		}
	})

	t.Run("gemini_explicit_zero_vs_omitted_vs_missing_usage_and_rollback", func(t *testing.T) {
		i64 := func(v int64) *int64 { return &v }
		ctx := context.Background()
		// 1. Explicit thoughtsTokenCount=0 releases thinking reserve cleanly.
		bZero := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(1.0)}, splitPrices, geminiBound)
		qZero := bZero.NewQuestion(nil)
		r1, err := qZero.Reserve(ctx, W9SendRequest{Protocol: "gemini", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048})
		if err != nil {
			t.Fatalf("reserve zero: %v", err)
		}
		r1.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(10), Thinking: i64(0)}})
		sZero := qZero.Snapshot().MockReported
		if math.Abs(sZero.SettledSyntheticUSD-0.00011) > 1e-12 || sZero.HeldUnknownSyntheticUSD != 0 || sZero.UnknownSettlementCount != 0 {
			t.Fatalf("explicit zero thinking mismatch: %+v", sZero)
		}

		// 2. Omitted thoughtsTokenCount (nil) holds thinking upper ($0.18) conservatively.
		bOmit := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(0.455336)}, splitPrices, geminiBound)
		qOmit := bOmit.NewQuestion(nil)
		r2, err := qOmit.Reserve(ctx, W9SendRequest{Protocol: "gemini", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048})
		if err != nil {
			t.Fatalf("reserve omit: %v", err)
		}
		r2.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(10)}})
		sOmit := qOmit.Snapshot().MockReported
		if math.Abs(sOmit.SettledSyntheticUSD-0.00011) > 1e-12 || math.Abs(sOmit.HeldUnknownSyntheticUSD-0.18) > 1e-12 || sOmit.UnknownSettlementCount != 1 {
			t.Fatalf("omitted thinking mismatch: %+v", sOmit)
		}
		// Remaining = 0.455336 - 0.18011 = 0.275226 < 0.450336 -> 2nd reserve must fail!
		if _, err := qOmit.Reserve(ctx, W9SendRequest{Protocol: "gemini", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048}); !errors.Is(err, ErrW9CostCapExceed) {
			t.Fatalf("expected 2nd reserve after omitted thinking hold to fail with ErrW9CostCapExceed, got %v", err)
		}

		// 3. Missing usage or failed attempt holds full packet upper ($0.450336).
		bFail := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(1.0)}, splitPrices, geminiBound)
		qFail := bFail.NewQuestion(nil)
		r3, err := qFail.Reserve(ctx, W9SendRequest{Protocol: "gemini", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048})
		if err != nil {
			t.Fatalf("reserve fail: %v", err)
		}
		r3.Settle(W9SendOutcome{Err: errors.New("upstream disconnect")})
		sFail := qFail.Snapshot()
		if sFail.MockReported.SettledSyntheticUSD != 0 || math.Abs(sFail.MockReported.HeldUnknownSyntheticUSD-0.450336) > 1e-12 || sFail.Failures != 1 {
			t.Fatalf("failed attempt hold mismatch: %+v", sFail)
		}
	})

	t.Run("included_in_output_split_and_indistinguishable_breakdown", func(t *testing.T) {
		i64 := func(v int64) *int64 { return &v }
		ctx := context.Background()
		incBound := &W9RequestUpperBound{
			MaxInputTokens:  1000,
			MaxOutputTokens: 500,
			FrozenProtocol:  "openai-completions",
		}
		// 1. Chat with explicit reasoning_tokens=30 out of completion_tokens=50:
		//    input 100*$1 + visible 20*$1 + reasoning 30*$100 = 0.0001 + 0.00002 + 0.003 = 0.00312
		bChat := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(1.0)}, splitPrices, incBound)
		qChat := bChat.NewQuestion(nil)
		r1, err := qChat.Reserve(ctx, W9SendRequest{Protocol: "chat", Model: "w9-synth", DeclaredMaxOut: 500})
		if err != nil {
			t.Fatalf("reserve chat: %v", err)
		}
		r1.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(50), Thinking: i64(30)}})
		sChat := qChat.Snapshot().MockReported
		if math.Abs(sChat.SettledSyntheticUSD-0.00312) > 1e-12 || sChat.HeldUnknownSyntheticUSD != 0 || sChat.UnknownSettlementCount != 0 {
			t.Fatalf("chat split thinking mismatch: %+v", sChat)
		}

		// 2. Chat / Pi RPC with indistinguishable breakdown (Thinking == nil) when Thinking rate ($100) > Output rate ($1):
		//    settled = 150*$1 = 0.00015; held premium = 50*($100-$1) = 0.00495
		for _, proto := range []string{"chat", "responses", "pi"} {
			bInd := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(1.0)}, splitPrices, incBound)
			qInd := bInd.NewQuestion(nil)
			r, err := qInd.Reserve(ctx, W9SendRequest{Protocol: proto, Model: "w9-synth", DeclaredMaxOut: 500})
			if err != nil {
				t.Fatalf("reserve %s: %v", proto, err)
			}
			r.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(50)}})
			sInd := qInd.Snapshot().MockReported
			if math.Abs(sInd.SettledSyntheticUSD-0.00015) > 1e-12 || math.Abs(sInd.HeldUnknownSyntheticUSD-0.00495) > 1e-12 || sInd.UnknownSettlementCount != 1 {
				t.Fatalf("protocol=%s indistinguishable breakdown mismatch: %+v", proto, sInd)
			}
		}

		// 3. Pi RPC under google-generative-ai with MaxThinkingTokens=1800 and Thinking==nil:
		//    Must NOT release reserved.thinkingUSD ($0.18) early even when Pi only reports Output=10.
		bPiGem := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(0.455336)}, splitPrices, geminiBound)
		qPiGem := bPiGem.NewQuestion(nil)
		rPi, err := qPiGem.Reserve(ctx, W9SendRequest{Protocol: "pi", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048})
		if err != nil {
			t.Fatalf("reserve pi+gemini: %v", err)
		}
		rPi.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(10)}})
		sPi := qPiGem.Snapshot().MockReported
		// settled = (100+10)/1e6 * $1 = 0.00011; held = $0.18 + 10/1e6 * $99 = 0.18099
		if math.Abs(sPi.SettledSyntheticUSD-0.00011) > 1e-12 || math.Abs(sPi.HeldUnknownSyntheticUSD-0.18099) > 1e-12 || sPi.UnknownSettlementCount != 1 || sPi.HeldUnknownOutputTokens != 1800 {
			t.Fatalf("pi+gemini indistinguishable split mismatch: %+v", sPi)
		}
		// Remaining = 0.455336 - 0.18110 = 0.274236 < 0.450336 -> 2nd packet blocked before send.
		if _, err := qPiGem.Reserve(ctx, W9SendRequest{Protocol: "pi", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048}); !errors.Is(err, ErrW9CostCapExceed) {
			t.Fatalf("expected 2nd pi+gemini reserve to fail with ErrW9CostCapExceed, got %v", err)
		}

		// 4. Pi RPC under google-generative-ai with equal pricing ($1 vs $1) and MaxThinkingTokens=1800, Thinking==nil:
		//    Still conservatively holds reserved.thinkingUSD ($0.0018) because Pi does not separate thinking.
		equalPrices := splitPrices
		equalPrices.ThinkingPerMillionUSD = w9FloatPtr(1.0)
		bPiGemEq := NewW9BatchBudget(W9BudgetCaps{MaxBatchSyntheticUSD: w9FloatPtr(1.0)}, equalPrices, geminiBound)
		qPiGemEq := bPiGemEq.NewQuestion(nil)
		rPiEq, err := qPiGemEq.Reserve(ctx, W9SendRequest{Protocol: "pi", Model: "w9-6-pilot-synth", DeclaredMaxOut: 2048})
		if err != nil {
			t.Fatalf("reserve pi+gemini equal: %v", err)
		}
		rPiEq.Settle(W9SendOutcome{Usage: meter.Usage{Input: i64(100), Output: i64(10)}})
		sPiEq := qPiGemEq.Snapshot().MockReported
		if math.Abs(sPiEq.SettledSyntheticUSD-0.00011) > 1e-12 || math.Abs(sPiEq.HeldUnknownSyntheticUSD-0.0018) > 1e-12 || sPiEq.UnknownSettlementCount != 1 {
			t.Fatalf("pi+gemini equal-rate indistinguishable mismatch: %+v", sPiEq)
		}
	})
}

