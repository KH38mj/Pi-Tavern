package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func w9Int64Ptr(v int64) *int64 { return &v }

// setupW9BundledPiEnv creates an isolated dataDir + models.json, instantiates a real
// pirpc.NewClient(dataDir), attaches it via eng.SetPiClient(cli), and verifies that
// Engine.UsePiRPC(cfg) is true so bundled Pi tests can NEVER silently fall back to Direct HTTP.
func setupW9BundledPiEnv(t *testing.T, upstreamURL string) (*wvEnv, string, *pirpc.Client) {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir pi agent dir: %v", err)
	}
	models := map[string]any{
		"providers": map[string]any{
			"qa": map[string]any{
				"baseUrl": upstreamURL + "/v1",
				"api":     "openai-completions",
				"apiKey":  "sk-fixture",
				"models": []map[string]any{
					{"id": "qa-model", "name": "QA Model"},
				},
			},
		},
	}
	mb, err := json.Marshal(models)
	if err != nil {
		t.Fatalf("marshal models.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}

	env, sid := setupW9BudgetEnv(t, upstreamURL, func(cfg *store.AppSettings) {
		cfg.ProviderType = "openai"
		cfg.APIKey = "sk-fixture"
		cfg.DefaultModel = "qa/qa-model"
		cfg.RuntimeMode = "pi_rpc"
		cfg.ContextWindow = 65536
	})

	cli, err := pirpc.NewClient(dataDir)
	if err != nil {
		t.Fatalf("pirpc.NewClient: %v", err)
	}
	t.Cleanup(func() { cli.Close() })
	env.eng.SetPiClient(cli)

	cfg, err := env.st.GetSettings(context.Background(), true)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if env.eng.piClient == nil || !env.eng.UsePiRPC(cfg) {
		t.Fatalf("bundled Pi test must route through pi_rpc (piClient=%v usePiRPC=%v)", env.eng.piClient != nil, env.eng.UsePiRPC(cfg))
	}
	return env, sid, cli
}

func assertW9UpstreamWasPi(t *testing.T, userAgents []string, snap W9AccountingSnapshot, hits int32) {
	t.Helper()
	if snap.ChatAttempts != 0 || snap.ResponsesAttempts != 0 || snap.GeminiAttempts != 0 {
		t.Fatalf("expected strictly Pi path (0 direct attempts), got chat=%d responses=%d gemini=%d",
			snap.ChatAttempts, snap.ResponsesAttempts, snap.GeminiAttempts)
	}
	if snap.PiAttempts <= 0 || snap.PiAttempts != int(hits) {
		t.Fatalf("expected PiAttempts > 0 and equal to upstream hits, got PiAttempts=%d hits=%d", snap.PiAttempts, hits)
	}
	if snap.SenderReservedHTTP != int(hits) {
		t.Fatalf("sender_reserved_http=%d != upstream receiver=%d", snap.SenderReservedHTTP, hits)
	}
	if len(userAgents) != int(hits) {
		t.Fatalf("recorded user-agents=%d != upstream hits=%d", len(userAgents), hits)
	}
	for i, ua := range userAgents {
		if strings.HasPrefix(ua, "Go-http-client") {
			t.Fatalf("packet %d unexpectedly came from Direct Go HTTP client (User-Agent=%q), not bundled Pi", i+1, ua)
		}
	}
}

func newW9ThreeStepPiUpstream(t *testing.T, inputs [3]int, outputs [3]int, omitUsageStep1 bool, onHit func(step int32)) (*httptest.Server, *atomic.Int32, func() []string) {
	t.Helper()
	var hits atomic.Int32
	var uaMu sync.Mutex
	var userAgents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		uaMu.Lock()
		userAgents = append(userAgents, r.UserAgent())
		uaMu.Unlock()
		if onHit != nil {
			onHit(n)
		}
		idx := int(n - 1)
		if idx > 2 {
			idx = 2
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 2 {
			fmt.Fprintf(w, "data: {\"id\":\"pi-%d\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"pi_tc_%d\",\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"北境档案\\\"}\"}}]}}]}\n\n", n, n)
			if omitUsageStep1 && n == 1 {
				fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
			} else {
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n", inputs[idx], outputs[idx])
			}
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"随包 Pi 续轮完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n", inputs[idx], outputs[idx])
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	t.Cleanup(srv.Close)
	getUA := func() []string {
		uaMu.Lock()
		defer uaMu.Unlock()
		return append([]string(nil), userAgents...)
	}
	return srv, &hits, getUA
}

// TestW9BudgetBundledPiContinuationBoundary runs end-to-end bundled Pi turns
// when PI_TAVERN_PI_RUNTIME is provided, using isolated models.json + pirpc.NewClient
// + SetPiClient, verifying:
//   - Genuine Pi RPC execution (never silent Direct HTTP fallback)
//   - Independent HTTP cap vs LogicalSteps cap
//   - Pi tool output byte cap stopping before continuation packet with 0 commit
//   - Cumulative input & output token caps enforced before next continuation packet
//   - Unknown settlement held (never refunded as free)
//   - Context cancellation stopping before extra packet with 0 commit
//
// Explicitly skips when PI_TAVERN_PI_RUNTIME is absent (never fakes bundled Pi).
func TestW9BudgetBundledPiContinuationBoundary(t *testing.T) {
	runtimeDir := strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir))
	if runtimeDir == "" {
		t.Skip("bundled_pi_runtime_not_provided_in_sandbox: set PI_TAVERN_PI_RUNTIME to verify real bundled Pi pre-send continuation cap")
	}

	t.Run("http_cap_2_alone_blocks_3rd_packet", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		// Only MaxQuestionHTTPAttempts is set (MaxLogicalSteps=0 / unlimited).
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 2}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9HTTPCapExceed) {
			t.Fatalf("bundled Pi http cap=2 expected ErrW9HTTPCapExceed, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 2 {
			t.Fatalf("expected 2 upstream packets before 3rd blocked, got %d", hits.Load())
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi http cap breach must not commit partial turn")
		}
	})

	t.Run("logical_step_cap_2_alone_blocks_3rd_packet", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		// Only MaxLogicalSteps is set (MaxQuestionHTTPAttempts=0 / unlimited).
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxLogicalSteps: 2}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9LogicalStepCapExceed) {
			t.Fatalf("bundled Pi logical step cap=2 expected ErrW9LogicalStepCapExceed, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 2 || snap.LogicalSteps != 2 {
			t.Fatalf("expected 2 packets/2 logical steps, got hits=%d logical=%d", hits.Load(), snap.LogicalSteps)
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi logical step cap breach must not commit partial turn")
		}
	})

	t.Run("tool_output_cap_1_byte_stops_before_continuation_no_commit", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxSingleToolOutputBytes:     1,
			MaxCumulativeToolOutputBytes: 1,
			MaxQuestionHTTPAttempts:      4,
			MaxLogicalSteps:              4,
		}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9ToolOutputCapExceed) {
			t.Fatalf("bundled Pi tool output cap=1 expected ErrW9ToolOutputCapExceed, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream packet (stopped before continuation packet), got %d", hits.Load())
		}
		if snap.ToolCalls < 1 || snap.SingleToolOutputMaxBytes <= 1 || snap.CumulativeToolOutputBytes <= 1 {
			t.Fatalf("expected Pi tool output metered (>1 byte), got tool_calls=%d single=%d cum=%d",
				snap.ToolCalls, snap.SingleToolOutputMaxBytes, snap.CumulativeToolOutputBytes)
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi tool output cap breach must not commit partial turn")
		}
	})

	t.Run("input_token_cap_120_bound_120_blocks_2nd_packet_no_commit", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxInputTokens:          120,
			MaxQuestionHTTPAttempts: 4,
			MaxLogicalSteps:         4,
		}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("bundled Pi input token cap=120 expected ErrW9TokenCapExceed, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream packet before 2nd blocked, got %d (reported_in=%d)", hits.Load(), snap.MockReported.InputTokens)
		}
		if snap.MockReported.InputTokens != 100 {
			t.Fatalf("expected reported input tokens=100 after 1st packet, got %d", snap.MockReported.InputTokens)
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi input token cap breach must not commit partial turn")
		}
	})

	t.Run("output_token_cap_20_blocks_2nd_packet_no_commit", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxOutputTokens:         20,
			MaxQuestionHTTPAttempts: 4,
			MaxLogicalSteps:         4,
		}, w9SyntheticPrices(), w9VerifiedBound(200, 20))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("bundled Pi output token cap=20 expected ErrW9TokenCapExceed, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 1 || snap.MockReported.OutputTokens != 15 {
			t.Fatalf("expected 1 packet / 15 output tokens, got hits=%d out=%d", hits.Load(), snap.MockReported.OutputTokens)
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi output token cap breach must not commit partial turn")
		}
	})

	t.Run("unknown_settlement_held_blocks_2nd_packet", func(t *testing.T) {
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, true, nil)
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxInputTokens:          120,
			MaxQuestionHTTPAttempts: 4,
			MaxLogicalSteps:         4,
		}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("bundled Pi unknown settlement expected ErrW9TokenCapExceed on 2nd packet, got %v", err)
		}
		snap := q.Snapshot()
		if hits.Load() != 1 || snap.MockReported.HeldUnknownInputTokens != 120 || snap.MockReported.UnknownSettlementCount < 1 {
			t.Fatalf("expected 1 packet with held_unknown_in=120, got hits=%d held=%d unk=%d",
				hits.Load(), snap.MockReported.HeldUnknownInputTokens, snap.MockReported.UnknownSettlementCount)
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("bundled Pi unknown settlement breach must not commit partial turn")
		}
	})

	t.Run("cancel_mid_turn_no_extra_packet_no_commit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, hits, getUA := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, func(step int32) {
			if step == 1 {
				cancel()
			}
		})
		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxLogicalSteps: 4}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(ctx, q), sid, "", false, func(StreamEvent) {})
		if err == nil {
			t.Fatalf("expected error on mid-turn cancellation")
		}
		snap := q.Snapshot()
		if hits.Load() != 1 {
			t.Fatalf("cancelled bundled Pi turn must not send extra packets, got %d", hits.Load())
		}
		assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("cancelled bundled Pi turn must not commit partial turn")
		}
	})

	t.Run("retry_boundary_cap_1_blocks_retry_before_send", func(t *testing.T) {
		var hits atomic.Int32
		var uaMu sync.Mutex
		var userAgents []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			uaMu.Lock()
			userAgents = append(userAgents, r.UserAgent())
			uaMu.Unlock()
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"重试成功。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":10}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		t.Cleanup(srv.Close)

		env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
		turnsBefore, _ := env.st.ListTurns(context.Background(), sid)
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 1, MaxLogicalSteps: 4}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
		if err == nil {
			t.Fatalf("expected retry cap=1 to fail before 2nd packet")
		}
		snap := q.Snapshot()
		if hits.Load() != 1 {
			t.Fatalf("retry cap=1 must block 2nd attempt before send, got %d hits", hits.Load())
		}
		uaMu.Lock()
		uas := append([]string(nil), userAgents...)
		uaMu.Unlock()
		assertW9UpstreamWasPi(t, uas, snap, hits.Load())
		turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
		if len(turnsAfter) != len(turnsBefore) {
			t.Fatalf("retry cap=1 breach must not commit partial turn")
		}
	})
}

// TestW9BudgetDirectInputTokenCap120Control verifies the Direct HTTP control for the
// 3-step 100/100/120 input token script with MaxInputTokens=120 and verified bound=120.
func TestW9BudgetDirectInputTokenCap120Control(t *testing.T) {
	srv, hits, _ := newW9ThreeStepPiUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, false, nil)
	env, sid := setupW9BudgetEnv(t, srv.URL, nil)
	turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

	q := NewW9QuestionBudget(nil, W9BudgetCaps{
		MaxInputTokens:          120,
		MaxQuestionHTTPAttempts: 4,
		MaxLogicalSteps:         4,
	}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
	err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
	if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
		t.Fatalf("direct cap=120 expected ErrW9TokenCapExceed after 1st packet, got %v", err)
	}
	snap := q.Snapshot()
	if hits.Load() != 1 || snap.SenderReservedHTTP != 1 || snap.MockReported.InputTokens != 100 {
		t.Fatalf("direct control mismatch: hits=%d reserved=%d reported_in=%d",
			hits.Load(), snap.SenderReservedHTTP, snap.MockReported.InputTokens)
	}
	turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
	if len(turnsAfter) != len(turnsBefore) {
		t.Fatalf("direct input token cap breach must commit 0 turns")
	}
}

// TestW9BudgetPiGuardReservationAndMeteringUnit is a pure unit regression for
// W9QuestionBudget's Pi pre-send reservation and metering state machine (NOT a fake Pi E2E).
// It verifies packet-by-packet reservation accounting across pending unsettled requests,
// input/output caps, tool output caps, unknown settlement, cancellation, retry, and
// independent HTTP vs logical step caps.
func TestW9BudgetPiGuardReservationAndMeteringUnit(t *testing.T) {
	t.Run("pending_unsettled_reservation_blocks_2nd_send_before_FinishPiTurn", func(t *testing.T) {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxInputTokens: 120}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
		// Packet 1 reserved but NOT yet settled (neither MeterStageEnd nor FinishPiTurn called).
		if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("packet 1 should reserve: %v", err)
		}
		snap1 := q.Snapshot()
		if snap1.MockReported.PendingReservedInputTokens != 120 || snap1.SenderReservedHTTP != 1 {
			t.Fatalf("expected pending_in=120 reserved=1, got pending=%d reserved=%d",
				snap1.MockReported.PendingReservedInputTokens, snap1.SenderReservedHTTP)
		}
		// Packet 2 MUST be blocked even before packet 1 settles!
		err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("packet 2 must be blocked by pending unsettled reservation, got %v", err)
		}
		if q.Snapshot().SenderReservedHTTP != 1 {
			t.Fatalf("blocked packet 2 must not increment SenderReservedHTTP")
		}
		q.FinishPiTurn(context.Background(), err)
	})

	t.Run("input_token_cap_120_settled_on_MeterStageEnd_blocks_2nd_packet", func(t *testing.T) {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxInputTokens: 120}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
		if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("packet 1 reserve: %v", err)
		}
		q.ObservePiMeter(pirpc.MeterStageStart, meter.Usage{})
		q.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)})

		snap1 := q.Snapshot()
		if snap1.MockReported.InputTokens != 100 || snap1.MockReported.PendingReservedInputTokens != 0 {
			t.Fatalf("expected settled input=100 pending=0, got in=%d pending=%d",
				snap1.MockReported.InputTokens, snap1.MockReported.PendingReservedInputTokens)
		}
		// Packet 2: 100 consumed + 120 bound = 220 > 120 -> blocked before send!
		err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("packet 2 expected ErrW9TokenCapExceed, got %v", err)
		}
		q.FinishPiTurn(context.Background(), err)
		snap2 := q.Snapshot()
		if snap2.SenderReservedHTTP != 1 || snap2.MockReported.InputTokens != 100 || snap2.Failures != 0 {
			t.Fatalf("final accounting mismatch: reserved=%d in=%d failures=%d",
				snap2.SenderReservedHTTP, snap2.MockReported.InputTokens, snap2.Failures)
		}
	})

	t.Run("output_token_cap_enforced_with_pending_and_settled", func(t *testing.T) {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxOutputTokens: 20}, w9SyntheticPrices(), w9VerifiedBound(200, 20))
		if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 20}); err != nil {
			t.Fatalf("packet 1 reserve: %v", err)
		}
		q.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{Input: w9Int64Ptr(50), Output: w9Int64Ptr(15)})
		err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 20})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("packet 2 expected output ErrW9TokenCapExceed, got %v", err)
		}
		q.FinishPiTurn(context.Background(), err)
		if q.Snapshot().SenderReservedHTTP != 1 || q.Snapshot().MockReported.OutputTokens != 15 {
			t.Fatalf("output cap mismatch: %+v", q.Snapshot())
		}
	})

	t.Run("unknown_settlement_holds_tokens_and_usd_blocks_2nd_packet", func(t *testing.T) {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxInputTokens: 120}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
		if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("packet 1 reserve: %v", err)
		}
		// Empty usage at MeterStageEnd = unknown settlement -> full upper bound held, never refunded.
		q.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{})
		snap := q.Snapshot()
		if snap.MockReported.HeldUnknownInputTokens != 120 || snap.MockReported.UnknownSettlementCount != 1 || snap.MockReported.HeldUnknownSyntheticUSD <= 0 {
			t.Fatalf("unknown settlement must hold tokens and USD: %+v", snap.MockReported)
		}
		err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9TokenCapExceed) {
			t.Fatalf("packet 2 must be blocked by held unknown tokens, got %v", err)
		}
		q.FinishPiTurn(context.Background(), err)
	})

	t.Run("tool_output_cap_sticky_blocks_continuation_packet", func(t *testing.T) {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxSingleToolOutputBytes:     1,
			MaxCumulativeToolOutputBytes: 1,
			MaxQuestionHTTPAttempts:      4,
			MaxLogicalSteps:              4,
		}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("packet 1 reserve: %v", err)
		}
		q.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)})
		toolErr := q.RecordToolOutput("card_lore", 42)
		if !errors.Is(toolErr, ErrW9BudgetExceeded) || !errors.Is(toolErr, ErrW9ToolOutputCapExceed) {
			t.Fatalf("expected ErrW9ToolOutputCapExceed, got %v", toolErr)
		}
		if !errors.Is(q.ToolOutputErr(), ErrW9ToolOutputCapExceed) {
			t.Fatalf("ToolOutputErr must be sticky")
		}
		err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
		if !errors.Is(err, ErrW9ToolOutputCapExceed) {
			t.Fatalf("continuation packet 2 must be blocked by sticky tool output error, got %v", err)
		}
		q.FinishPiTurn(context.Background(), err)
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 1 || snap.ToolCalls != 1 || snap.SingleToolOutputMaxBytes != 42 || snap.CumulativeToolOutputBytes != 42 {
			t.Fatalf("tool output accounting mismatch: %+v", snap)
		}
	})

	t.Run("cancel_blocks_next_send_and_preserves_incurred_usage", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := q.ReservePiSend(ctx, pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("packet 1 reserve: %v", err)
		}
		cancel()
		err := q.ReservePiSend(ctx, pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled ctx must reject packet 2 with context.Canceled, got %v", err)
		}
		q.FinishPiTurn(ctx, context.Canceled)
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 1 || snap.Failures != 1 || snap.MockReported.HeldUnknownSyntheticUSD <= 0 {
			t.Fatalf("cancelled turn must preserve incurred reservation as held failure: %+v", snap)
		}
	})

	t.Run("retry_vs_http_and_logical_step_caps_independent", func(t *testing.T) {
		// 1 initial attempt + 1 retry = 2 HTTP attempts, 1 logical step.
		// Case A: MaxLogicalSteps=1, MaxQuestionHTTPAttempts=2 -> retry is ALLOWED.
		qA := NewW9QuestionBudget(nil, W9BudgetCaps{MaxLogicalSteps: 1, MaxQuestionHTTPAttempts: 2}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := qA.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("qA attempt 1: %v", err)
		}
		qA.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{})
		qA.ObservePiFailure()
		if err := qA.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64, IsRetry: true}); err != nil {
			t.Fatalf("qA retry within MaxQuestionHTTPAttempts=2 & MaxLogicalSteps=1 should be allowed: %v", err)
		}
		qA.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{Input: w9Int64Ptr(80), Output: w9Int64Ptr(10)})
		qA.FinishPiTurn(context.Background(), nil)
		snapA := qA.Snapshot()
		if snapA.SenderReservedHTTP != 2 || snapA.LogicalSteps != 1 || snapA.Retries != 1 || snapA.Failures != 1 {
			t.Fatalf("qA accounting mismatch: http=%d logical=%d retries=%d failures=%d",
				snapA.SenderReservedHTTP, snapA.LogicalSteps, snapA.Retries, snapA.Failures)
		}

		// Case B: MaxLogicalSteps=4, MaxQuestionHTTPAttempts=1 -> retry is BLOCKED by HTTP cap.
		qB := NewW9QuestionBudget(nil, W9BudgetCaps{MaxLogicalSteps: 4, MaxQuestionHTTPAttempts: 1}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
		if err := qB.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
			t.Fatalf("qB attempt 1: %v", err)
		}
		qB.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{})
		err := qB.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64, IsRetry: true})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9HTTPCapExceed) {
			t.Fatalf("qB retry must be blocked by HTTP cap=1, got %v", err)
		}
		qB.FinishPiTurn(context.Background(), err)
		if qB.Snapshot().SenderReservedHTTP != 1 {
			t.Fatalf("qB blocked retry must not increment SenderReservedHTTP")
		}
	})
}
