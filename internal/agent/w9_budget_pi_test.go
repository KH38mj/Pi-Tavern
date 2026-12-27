package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

type w9Step1UsageMode string

const (
	w9UsageComplete               w9Step1UsageMode = "complete"
	w9UsageOmitAll                w9Step1UsageMode = "omit_all"
	w9UsageMissingOutput          w9Step1UsageMode = "missing_output"
	w9UsageMissingInput           w9Step1UsageMode = "missing_input"
	w9UsageExplicitZeroOutput     w9Step1UsageMode = "explicit_zero_output"
	w9UsageExplicitZeroCache      w9Step1UsageMode = "explicit_zero_cache"
	w9UsageExplicitZeroCacheWrite w9Step1UsageMode = "explicit_zero_cache_write"
	w9UsageNonZeroCacheWrite      w9Step1UsageMode = "nonzero_cache_write"
	w9UsageNonZeroCacheRead       w9Step1UsageMode = "nonzero_cache_read"
)

func newW9ThreeStepPiUpstream(t *testing.T, inputs [3]int, outputs [3]int, omitUsageStep1 bool, onHit func(step int32)) (*httptest.Server, *atomic.Int32, func() []string) {
	mode := w9UsageComplete
	if omitUsageStep1 {
		mode = w9UsageOmitAll
	}
	return newW9ThreeStepUsageModeUpstream(t, inputs, outputs, mode, false, onHit)
}

func newW9ThreeStepUsageModeUpstream(t *testing.T, inputs [3]int, outputs [3]int, step1Mode w9Step1UsageMode, step1EmptyStop bool, onHit func(step int32)) (*httptest.Server, *atomic.Int32, func() []string) {
	return newW9ThreeStepUpstreamWithModes(t, inputs, outputs, [3]w9Step1UsageMode{step1Mode, w9UsageComplete, w9UsageComplete}, step1EmptyStop, onHit)
}

func newW9ThreeStepAllModeUpstream(t *testing.T, inputs [3]int, outputs [3]int, mode w9Step1UsageMode, onHit func(step int32)) (*httptest.Server, *atomic.Int32, func() []string) {
	return newW9ThreeStepUpstreamWithModes(t, inputs, outputs, [3]w9Step1UsageMode{mode, mode, mode}, false, onHit)
}

func newW9ThreeStepUpstreamWithModes(t *testing.T, inputs [3]int, outputs [3]int, modes [3]w9Step1UsageMode, step1EmptyStop bool, onHit func(step int32)) (*httptest.Server, *atomic.Int32, func() []string) {
	t.Helper()
	var hits atomic.Int32
	var uaMu sync.Mutex
	var userAgents []string
	writeUsageChunk := func(w http.ResponseWriter, finishReason string, mode w9Step1UsageMode, inTok, outTok int) {
		switch mode {
		case w9UsageOmitAll:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n", finishReason)
		case w9UsageMissingOutput:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d}}\n", finishReason, inTok)
		case w9UsageMissingInput:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"completion_tokens\":%d}}\n", finishReason, outTok)
		case w9UsageExplicitZeroOutput:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":0}}\n", finishReason, inTok)
		case w9UsageExplicitZeroCache:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n", finishReason, inTok, outTok)
		case w9UsageExplicitZeroCacheWrite:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cache_write_tokens\":0}}}\n", finishReason, inTok, outTok)
		case w9UsageNonZeroCacheWrite:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cache_write_tokens\":10}}}\n", finishReason, inTok, outTok)
		case w9UsageNonZeroCacheRead:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":10}}}\n", finishReason, inTok, outTok)
		default:
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n", finishReason, inTok, outTok)
		}
	}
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
		if n == 1 && step1EmptyStop {
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`)
			fmt.Fprintln(w)
			writeUsageChunk(w, "stop", modes[idx], inputs[idx], outputs[idx])
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		if n <= 2 {
			fmt.Fprintf(w, "data: {\"id\":\"pi-%d\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"pi_tc_%d\",\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"北境档案\\\"}\"}}]}}]}\n\n", n, n)
			writeUsageChunk(w, "tool_calls", modes[idx], inputs[idx], outputs[idx])
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"随包 Pi 续轮完成。"}}]}`)
		fmt.Fprintln(w)
		writeUsageChunk(w, "stop", modes[idx], inputs[idx], outputs[idx])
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

func assertW9FloatClose(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s = %.9f, want %.9f", label, got, want)
	}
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

	// Reviewer cost-protection matrix on real bundled Pi:
	// w9SyntheticPrices(), w9VerifiedBound(120,64) => single reserve = 0.000752 USD,
	// cap = 0.0011 USD, HTTP/LogicalStep caps = 4.
	t.Run("cost_cap_00011_partial_and_complete_usage_matrix", func(t *testing.T) {
		const singleReserve = 0.000752
		cases := []struct {
			name        string
			mode        w9Step1UsageMode
			wantHits    int32
			wantSettled float64
			wantHeld    float64
			wantHeldIn  int64
			wantHeldOut int64
			wantUnknown int
		}{
			{
				name:        "omit_all_usage_blocks_2nd_packet",
				mode:        w9UsageOmitAll,
				wantHits:    1,
				wantSettled: 0,
				wantHeld:    singleReserve,
				wantHeldIn:  120,
				wantHeldOut: 64,
				wantUnknown: 1,
			},
			{
				name:        "missing_completion_tokens_blocks_2nd_packet",
				mode:        w9UsageMissingOutput,
				wantHits:    1,
				wantSettled: 0.000200,
				wantHeld:    0.000512,
				wantHeldIn:  0,
				wantHeldOut: 64,
				wantUnknown: 1,
			},
			{
				name:        "missing_prompt_tokens_blocks_2nd_packet",
				mode:        w9UsageMissingInput,
				wantHits:    1,
				wantSettled: 0.000120,
				wantHeld:    0.000240,
				wantHeldIn:  120,
				wantHeldOut: 0,
				wantUnknown: 1,
			},
			{
				name:        "complete_usage_allows_2_packets_blocks_3rd",
				mode:        w9UsageComplete,
				wantHits:    2,
				wantSettled: 0.000640,
				wantHeld:    0,
				wantHeldIn:  0,
				wantHeldOut: 0,
				wantUnknown: 0,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, getUA := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, tc.mode, false, nil)
				env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
				turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

				batch := NewW9BatchBudget(W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    8,
					MaxLogicalSteps:         4,
					MaxQuestionSyntheticUSD: w9FloatPtr(0.0011),
					MaxBatchSyntheticUSD:    w9FloatPtr(0.0011),
				}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
				q := batch.NewQuestion(nil)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
					t.Fatalf("bundled Pi %s expected ErrW9CostCapExceed, got %v", tc.name, err)
				}
				snap := q.Snapshot()
				bSnap := batch.Snapshot()
				if hits.Load() != tc.wantHits {
					t.Fatalf("bundled Pi %s hits=%d, want %d", tc.name, hits.Load(), tc.wantHits)
				}
				assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
				assertW9FloatClose(t, "question settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "question held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "question pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				if snap.MockReported.HeldUnknownInputTokens != tc.wantHeldIn || snap.MockReported.HeldUnknownOutputTokens != tc.wantHeldOut || snap.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("bundled Pi %s token/unknown mismatch: heldIn=%d(want %d) heldOut=%d(want %d) unk=%d(want %d)",
						tc.name, snap.MockReported.HeldUnknownInputTokens, tc.wantHeldIn,
						snap.MockReported.HeldUnknownOutputTokens, tc.wantHeldOut,
						snap.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}
				turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
				if len(turnsAfter) != len(turnsBefore) {
					t.Fatalf("bundled Pi %s must commit 0 partial turns", tc.name)
				}
			})
		}

		// Valid explicit zero output (prompt_tokens=100, completion_tokens=0, empty content stop):
		// settles 0.000200 (not held), so a 2nd question in the same 0.0011 batch is allowed!
		t.Run("explicit_zero_output_empty_stop_allows_batch_q2", func(t *testing.T) {
			srv, hits, getUA := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{0, 15, 20}, w9UsageExplicitZeroOutput, true, nil)
			env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
			batch := NewW9BatchBudget(W9BudgetCaps{
				MaxQuestionHTTPAttempts: 4,
				MaxBatchHTTPAttempts:    8,
				MaxLogicalSteps:         4,
				MaxQuestionSyntheticUSD: w9FloatPtr(0.0011),
				MaxBatchSyntheticUSD:    w9FloatPtr(0.0011),
			}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
			q1 := batch.NewQuestion(nil)
			_ = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q1), sid, "", false, func(StreamEvent) {})
			s1 := q1.Snapshot()
			assertW9FloatClose(t, "q1 settled_usd", s1.MockReported.SettledSyntheticUSD, 0.000200)
			assertW9FloatClose(t, "q1 held_usd", s1.MockReported.HeldUnknownSyntheticUSD, 0)
			if s1.MockReported.HeldUnknownOutputTokens != 0 || s1.MockReported.UnknownSettlementCount != 0 {
				t.Fatalf("q1 explicit zero output must not be held as unknown: %+v", s1.MockReported)
			}
			// Q2 reserves 0.000752 -> 0.000200 + 0.000752 = 0.000952 <= 0.0011 -> allowed!
			q2 := batch.NewQuestion(nil)
			_ = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
			if hits.Load() < 2 {
				t.Fatalf("expected Q2 to be allowed after Q1 explicit-zero settlement, got hits=%d", hits.Load())
			}
			assertW9UpstreamWasPi(t, getUA(), batch.Snapshot(), hits.Load())
		})
	})

	t.Run("surcharge_0001_cap_00022_counterexample_and_zero_control", func(t *testing.T) {
		// Reproduces the exact W9-5 surcharge counterexample on real bundled Pi:
		// w9SyntheticPrices() + SurchargeMaxUSD=0.001, w9VerifiedBound(120,64) => singleReserve=0.001752.
		// Per-question cap=0.0022 alone OR batch cap=0.0022 alone, HTTP & logical step cap=4.
		// Pkt 1 reports complete tokens (100 in, 15 out => 0.000320) but unconfirmed surcharge (hold 0.001).
		// Pkt 2 requires 0.000320 + 0.001 + 0.001752 = 0.003072 > 0.0022 -> MUST refuse before send (1 packet, 0 commit).
		// Same cap with SurchargeMaxUSD=0.0 completes all 3 packets (settled=0.001040, held=0, 1 commit).
		surchargeCases := []struct {
			name         string
			surchargeMax float64
			perQuestion  bool
			wantErr      bool
			wantHits     int32
			wantSettled  float64
			wantHeld     float64
			wantUnknown  int
			wantDeltaTrn int
		}{
			{
				name:         "per_question_cap_only_surcharge_0001_blocks_2nd",
				surchargeMax: 0.001,
				perQuestion:  true,
				wantErr:      true,
				wantHits:     1,
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantDeltaTrn: 0,
			},
			{
				name:         "batch_cap_only_surcharge_0001_blocks_2nd",
				surchargeMax: 0.001,
				perQuestion:  false,
				wantErr:      true,
				wantHits:     1,
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantDeltaTrn: 0,
			},
			{
				name:         "per_question_cap_only_zero_surcharge_completes_3",
				surchargeMax: 0.0,
				perQuestion:  true,
				wantErr:      false,
				wantHits:     3,
				wantSettled:  0.001040,
				wantHeld:     0,
				wantUnknown:  0,
				wantDeltaTrn: 1,
			},
			{
				name:         "batch_cap_only_zero_surcharge_completes_3",
				surchargeMax: 0.0,
				perQuestion:  false,
				wantErr:      false,
				wantHits:     3,
				wantSettled:  0.001040,
				wantHeld:     0,
				wantUnknown:  0,
				wantDeltaTrn: 1,
			},
		}
		for _, tc := range surchargeCases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, getUA := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, w9UsageComplete, false, nil)
				env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
				turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

				price := w9SyntheticPrices()
				price.SurchargeMaxUSD = w9FloatPtr(tc.surchargeMax)
				caps := W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    4,
					MaxLogicalSteps:         4,
				}
				if tc.perQuestion {
					caps.MaxQuestionSyntheticUSD = w9FloatPtr(0.0022)
				} else {
					caps.MaxBatchSyntheticUSD = w9FloatPtr(0.0022)
				}

				batch := NewW9BatchBudget(caps, price, w9VerifiedBound(120, 64))
				q := batch.NewQuestion(nil)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
				if tc.wantErr {
					if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
						t.Fatalf("bundled Pi %s expected ErrW9CostCapExceed, got %v", tc.name, err)
					}
				} else if err != nil {
					t.Fatalf("bundled Pi %s unexpected error: %v", tc.name, err)
				}

				snap := q.Snapshot()
				bSnap := batch.Snapshot()
				if hits.Load() != tc.wantHits {
					t.Fatalf("bundled Pi %s hits=%d, want %d", tc.name, hits.Load(), tc.wantHits)
				}
				assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
				assertW9FloatClose(t, "q settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "batch pending_usd", bSnap.MockReported.PendingReservedSyntheticUSD, 0)
				if snap.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("bundled Pi %s unknown count q=%d b=%d want=%d", tc.name, snap.MockReported.UnknownSettlementCount, bSnap.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}
				turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
				if len(turnsAfter)-len(turnsBefore) != tc.wantDeltaTrn {
					t.Fatalf("bundled Pi %s committed turns delta=%d, want %d", tc.name, len(turnsAfter)-len(turnsBefore), tc.wantDeltaTrn)
				}
				if !tc.perQuestion && tc.wantErr {
					q2 := batch.NewQuestion(nil)
					err2 := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("bundled Pi %s batch Q2 expected ErrW9CostCapExceed, got %v", tc.name, err2)
					}
					if hits.Load() != tc.wantHits || q2.Snapshot().SenderReservedHTTP != 0 {
						t.Fatalf("bundled Pi %s batch Q2 must send 0 packets, hits=%d q2Reserved=%d", tc.name, hits.Load(), q2.Snapshot().SenderReservedHTTP)
					}
				}
			})
		}
	})

	// Reviewer cache-write & cache-read-premium matrix on real bundled Pi:
	// Pi's AssistantMessage.usage zero-fills cacheRead=0 and cacheWrite=0 without
	// upstream field-presence provenance, so both omitted and ambiguous zero MUST hold
	// the worst-case upper bound (0.001000) and block packet 2 before sending.
	// Provably reported non-zero cacheRead (>0) settles exact cost and allows packet 2.
	t.Run("cache_write_and_read_premium_matrix", func(t *testing.T) {
		type cacheCase struct {
			name        string
			mode        w9Step1UsageMode
			maxPrefix   int64
			cacheWriteP float64
			cacheReadP  float64
			capUSD      float64
			perQuestion bool
			wantHits    int32
			wantSettled float64
			wantHeld    float64
			wantUnknown int
			wantReadTok int64
		}
		cases := []cacheCase{
			// 1. Cache write omitted (per-question & batch) -> settled=0.000320, held=0.001000, blocks pkt 2.
			{
				name:        "cache_write_omitted_per_question_blocks_2nd",
				mode:        w9UsageComplete,
				maxPrefix:   100,
				cacheWriteP: 10,
				cacheReadP:  0.5,
				capUSD:      0.0022,
				perQuestion: true,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			{
				name:        "cache_write_omitted_batch_blocks_2nd",
				mode:        w9UsageComplete,
				maxPrefix:   100,
				cacheWriteP: 10,
				cacheReadP:  0.5,
				capUSD:      0.0022,
				perQuestion: false,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			// Pi adapter cannot distinguish explicit cache_write_tokens=0 from omitted -> fail-closed hold.
			{
				name:        "cache_write_ambiguous_zero_per_question_holds_unknown",
				mode:        w9UsageExplicitZeroCacheWrite,
				maxPrefix:   100,
				cacheWriteP: 10,
				cacheReadP:  0.5,
				capUSD:      0.0022,
				perQuestion: true,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			// 2. Cache read premium omitted (per-question & batch) -> settled=0.000320, held=0.001000, blocks pkt 2.
			{
				name:        "cache_read_premium_omitted_per_question_blocks_2nd",
				mode:        w9UsageComplete,
				maxPrefix:   0,
				cacheWriteP: 2.5,
				cacheReadP:  12,
				capUSD:      0.0024,
				perQuestion: true,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			{
				name:        "cache_read_premium_omitted_batch_blocks_2nd",
				mode:        w9UsageComplete,
				maxPrefix:   0,
				cacheWriteP: 2.5,
				cacheReadP:  12,
				capUSD:      0.0024,
				perQuestion: false,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			// Pi adapter cannot distinguish explicit cached_tokens=0 from omitted -> fail-closed hold.
			{
				name:        "cache_read_premium_ambiguous_zero_per_question_holds_unknown",
				mode:        w9UsageExplicitZeroCache,
				maxPrefix:   0,
				cacheWriteP: 2.5,
				cacheReadP:  12,
				capUSD:      0.0024,
				perQuestion: true,
				wantHits:    1,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
			},
			// Provably reported non-zero cached_tokens=10 -> settles 0.000420/pkt, allows pkt 2, blocks pkt 3.
			{
				name:        "cache_read_premium_nonzero_per_question_allows_2nd_blocks_3rd",
				mode:        w9UsageNonZeroCacheRead,
				maxPrefix:   0,
				cacheWriteP: 2.5,
				cacheReadP:  12,
				capUSD:      0.0024,
				perQuestion: true,
				wantHits:    2,
				wantSettled: 0.000840,
				wantHeld:    0,
				wantUnknown: 0,
				wantReadTok: 20,
			},
			{
				name:        "cache_read_premium_nonzero_batch_allows_2nd_blocks_3rd",
				mode:        w9UsageNonZeroCacheRead,
				maxPrefix:   0,
				cacheWriteP: 2.5,
				cacheReadP:  12,
				capUSD:      0.0024,
				perQuestion: false,
				wantHits:    2,
				wantSettled: 0.000840,
				wantHeld:    0,
				wantUnknown: 0,
				wantReadTok: 20,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, getUA := newW9ThreeStepAllModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, tc.mode, nil)
				env, sid, _ := setupW9BundledPiEnv(t, srv.URL)
				turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

				price := w9SyntheticPrices()
				price.CacheWritePerMillionUSD = w9FloatPtr(tc.cacheWriteP)
				price.CacheReadPerMillionUSD = w9FloatPtr(tc.cacheReadP)
				bound := w9VerifiedBound(120, 64)
				bound.MaxPrefixTokens = tc.maxPrefix
				caps := W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    4,
					MaxLogicalSteps:         4,
				}
				if tc.perQuestion {
					caps.MaxQuestionSyntheticUSD = w9FloatPtr(tc.capUSD)
				} else {
					caps.MaxBatchSyntheticUSD = w9FloatPtr(tc.capUSD)
				}

				batch := NewW9BatchBudget(caps, price, bound)
				q := batch.NewQuestion(nil)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
					t.Fatalf("bundled Pi %s expected ErrW9CostCapExceed, got %v", tc.name, err)
				}
				snap := q.Snapshot()
				bSnap := batch.Snapshot()
				if hits.Load() != tc.wantHits {
					t.Fatalf("bundled Pi %s hits=%d, want %d", tc.name, hits.Load(), tc.wantHits)
				}
				assertW9UpstreamWasPi(t, getUA(), snap, hits.Load())
				assertW9FloatClose(t, "q settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "batch pending_usd", bSnap.MockReported.PendingReservedSyntheticUSD, 0)
				if snap.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("bundled Pi %s unknown count q=%d b=%d want=%d", tc.name, snap.MockReported.UnknownSettlementCount, bSnap.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}
				if snap.MockReported.CacheReadTokens != tc.wantReadTok {
					t.Fatalf("bundled Pi %s cache_read_tokens=%d want=%d", tc.name, snap.MockReported.CacheReadTokens, tc.wantReadTok)
				}
				turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
				if len(turnsAfter) != len(turnsBefore) {
					t.Fatalf("bundled Pi %s must commit 0 partial turns", tc.name)
				}
				if !tc.perQuestion {
					q2 := batch.NewQuestion(nil)
					err2 := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("bundled Pi %s batch Q2 expected ErrW9CostCapExceed, got %v", tc.name, err2)
					}
					if hits.Load() != tc.wantHits || q2.Snapshot().SenderReservedHTTP != 0 {
						t.Fatalf("bundled Pi %s batch Q2 must send 0 packets, hits=%d q2Reserved=%d", tc.name, hits.Load(), q2.Snapshot().SenderReservedHTTP)
					}
				}
			})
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

// TestW9BudgetPartialUsageSettlementControl verifies the exact synthetic cost-protection
// matrix on Direct HTTP loopback across both per-question and batch budgets:
//   - all usage omitted (全缺) -> holds full 0.000752, blocks 2nd packet
//   - missing output (缺输出: prompt_tokens=100 only) -> holds full 0.000752 & heldOut=64, blocks 2nd packet
//   - missing input (缺输入: completion_tokens=15 only) -> holds full 0.000752 & heldIn=120, blocks 2nd packet
//   - valid explicit zero (合法显式零值: prompt_tokens=100, completion_tokens=0; cached_tokens=0) -> settles 0.000200, allows 2nd packet / Q2
//   - complete usage (完整用量: 100 in, 15 out) -> settles 0.000320, allows 2nd packet, blocks 3rd packet
// Also verifies 0 partial commits, batch-level propagation (Q2 blocked before 1st packet),
// and no double reservation / no double settlement.
func TestW9BudgetPartialUsageSettlementControl(t *testing.T) {
	const singleReserve = 0.000752

	t.Run("per_question_and_batch_matrix", func(t *testing.T) {
		cases := []struct {
			name        string
			mode        w9Step1UsageMode
			wantHits    int32
			wantSettled float64
			wantHeld    float64
			wantIn      int64
			wantOut     int64
			wantHeldIn  int64
			wantHeldOut int64
			wantUnknown int
		}{
			{
				name:        "omit_all_usage_holds_full_reserve_blocks_2nd",
				mode:        w9UsageOmitAll,
				wantHits:    1,
				wantSettled: 0,
				wantHeld:    singleReserve,
				wantIn:      0,
				wantOut:     0,
				wantHeldIn:  120,
				wantHeldOut: 64,
				wantUnknown: 1,
			},
			{
				name:        "missing_completion_tokens_holds_output_upper_blocks_2nd",
				mode:        w9UsageMissingOutput,
				wantHits:    1,
				wantSettled: 0.000200,
				wantHeld:    0.000512,
				wantIn:      100,
				wantOut:     0,
				wantHeldIn:  0,
				wantHeldOut: 64,
				wantUnknown: 1,
			},
			{
				name:        "missing_prompt_tokens_holds_input_upper_blocks_2nd",
				mode:        w9UsageMissingInput,
				wantHits:    1,
				wantSettled: 0.000120,
				wantHeld:    0.000240,
				wantIn:      0,
				wantOut:     15,
				wantHeldIn:  120,
				wantHeldOut: 0,
				wantUnknown: 1,
			},
			{
				name:        "explicit_zero_output_settles_input_only_allows_2nd_blocks_3rd",
				mode:        w9UsageExplicitZeroOutput,
				wantHits:    2,
				wantSettled: 0.000200 + 0.000320,
				wantHeld:    0,
				wantIn:      200,
				wantOut:     15,
				wantHeldIn:  0,
				wantHeldOut: 0,
				wantUnknown: 0,
			},
			{
				name:        "explicit_zero_cache_settles_complete_allows_2nd_blocks_3rd",
				mode:        w9UsageExplicitZeroCache,
				wantHits:    2,
				wantSettled: 0.000640,
				wantHeld:    0,
				wantIn:      200,
				wantOut:     30,
				wantHeldIn:  0,
				wantHeldOut: 0,
				wantUnknown: 0,
			},
			{
				name:        "complete_usage_allows_2_packets_blocks_3rd",
				mode:        w9UsageComplete,
				wantHits:    2,
				wantSettled: 0.000640,
				wantHeld:    0,
				wantIn:      200,
				wantOut:     30,
				wantHeldIn:  0,
				wantHeldOut: 0,
				wantUnknown: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, _ := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, tc.mode, false, nil)
				env, sid := setupW9BudgetEnv(t, srv.URL, nil)
				turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

				batch := NewW9BatchBudget(W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    8,
					MaxLogicalSteps:         4,
					MaxQuestionSyntheticUSD: w9FloatPtr(0.0011),
					MaxBatchSyntheticUSD:    w9FloatPtr(0.0011),
				}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
				q1 := batch.NewQuestion(nil)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q1), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
					t.Fatalf("%s expected ErrW9CostCapExceed, got %v", tc.name, err)
				}
				snap := q1.Snapshot()
				bSnap := batch.Snapshot()
				if hits.Load() != tc.wantHits || snap.SenderReservedHTTP != int(tc.wantHits) || bSnap.SenderReservedHTTP != int(tc.wantHits) {
					t.Fatalf("%s hits/reserved mismatch: hits=%d qReserved=%d bReserved=%d want=%d",
						tc.name, hits.Load(), snap.SenderReservedHTTP, bSnap.SenderReservedHTTP, tc.wantHits)
				}
				assertW9FloatClose(t, "q settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "batch pending_usd", bSnap.MockReported.PendingReservedSyntheticUSD, 0)
				if snap.MockReported.InputTokens != tc.wantIn || snap.MockReported.OutputTokens != tc.wantOut ||
					snap.MockReported.HeldUnknownInputTokens != tc.wantHeldIn || snap.MockReported.HeldUnknownOutputTokens != tc.wantHeldOut ||
					snap.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("%s token/unknown mismatch: in=%d(want %d) out=%d(want %d) heldIn=%d(want %d) heldOut=%d(want %d) unk=%d(want %d)",
						tc.name, snap.MockReported.InputTokens, tc.wantIn, snap.MockReported.OutputTokens, tc.wantOut,
						snap.MockReported.HeldUnknownInputTokens, tc.wantHeldIn, snap.MockReported.HeldUnknownOutputTokens, tc.wantHeldOut,
						snap.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}
				if snap.MockReported.PendingReservedInputTokens != 0 || snap.MockReported.PendingReservedOutputTokens != 0 {
					t.Fatalf("%s pending tokens must be 0 after settlement: %+v", tc.name, snap.MockReported)
				}
				turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
				if len(turnsAfter) != len(turnsBefore) {
					t.Fatalf("%s must commit 0 partial turns", tc.name)
				}

				// Batch-level verification: a 2nd question sharing the 0.0011 batch cap must be
				// blocked BEFORE sending a single packet (0 additional upstream hits).
				hitsBeforeQ2 := hits.Load()
				q2 := batch.NewQuestion(nil)
				err2 := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
					t.Fatalf("%s Q2 expected batch ErrW9CostCapExceed, got %v", tc.name, err2)
				}
				if hits.Load() != hitsBeforeQ2 || q2.Snapshot().SenderReservedHTTP != 0 {
					t.Fatalf("%s Q2 must send 0 packets when batch cap exhausted, got deltaHits=%d q2Reserved=%d",
						tc.name, hits.Load()-hitsBeforeQ2, q2.Snapshot().SenderReservedHTTP)
				}
			})
		}
	})

	t.Run("batch_q1_single_step_controls_q2_admission", func(t *testing.T) {
		// Q1 finishes in 1 packet (step1EmptyStop=true, MaxBatchSyntheticUSD=0.0011):
		// - missing_output / missing_input / omit_all -> Q1 holds 0.000752 -> Q2 blocked before 1st packet (0 hits)!
		// - explicit_zero_output / complete -> Q1 settles 0.000200 / 0.000320 -> Q2 admitted (1 hit)!
		batchCases := []struct {
			name        string
			mode        w9Step1UsageMode
			wantQ2Allow bool
			wantQ1Held  float64
			wantQ1Setl  float64
		}{
			{"omit_all_blocks_q2", w9UsageOmitAll, false, singleReserve, 0},
			{"missing_output_blocks_q2", w9UsageMissingOutput, false, 0.000512, 0.000200},
			{"missing_input_blocks_q2", w9UsageMissingInput, false, 0.000240, 0.000120},
			{"explicit_zero_output_allows_q2", w9UsageExplicitZeroOutput, true, 0, 0.000200},
			{"complete_usage_allows_q2", w9UsageComplete, true, 0, 0.000320},
		}
		for _, tc := range batchCases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, _ := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, tc.mode, true, nil)
				env, sid := setupW9BudgetEnv(t, srv.URL, nil)
				batch := NewW9BatchBudget(W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    8,
					MaxLogicalSteps:         4,
					MaxQuestionSyntheticUSD: w9FloatPtr(0.0011),
					MaxBatchSyntheticUSD:    w9FloatPtr(0.0011),
				}, w9SyntheticPrices(), w9VerifiedBound(120, 64))

				q1 := batch.NewQuestion(nil)
				_ = env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q1), sid, "", false, func(StreamEvent) {})
				if hits.Load() != 1 {
					t.Fatalf("%s Q1 hits=%d, want 1", tc.name, hits.Load())
				}
				assertW9FloatClose(t, "q1 held", q1.Snapshot().MockReported.HeldUnknownSyntheticUSD, tc.wantQ1Held)
				assertW9FloatClose(t, "q1 settled", q1.Snapshot().MockReported.SettledSyntheticUSD, tc.wantQ1Setl)

				// Q2 attempts a single request against the shared batch budget.
				q2 := batch.NewQuestion(nil)
				resv, err := q2.Reserve(context.Background(), W9SendRequest{
					Protocol:         "chat",
					Kind:             w9AttemptMain,
					Step:             0,
					IsNewLogicalStep: true,
					RawPayloadBytes:  300,
					DeclaredMaxOut:   64,
				})
				if tc.wantQ2Allow {
					if err != nil || resv == nil {
						t.Fatalf("%s expected Q2 reserve allowed, got err=%v", tc.name, err)
					}
					resv.Settle(W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}})
					// Double-settle must be a strict no-op.
					resv.Settle(W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}})
					if batch.Snapshot().SenderReservedHTTP != 2 {
						t.Fatalf("%s expected batch reserved=2, got %d", tc.name, batch.Snapshot().SenderReservedHTTP)
					}
					assertW9FloatClose(t, "batch settled after Q2", batch.Snapshot().MockReported.SettledSyntheticUSD, tc.wantQ1Setl+0.000320)
				} else {
					if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
						t.Fatalf("%s expected Q2 blocked by batch cost cap, got err=%v", tc.name, err)
					}
					if q2.Snapshot().SenderReservedHTTP != 0 || batch.Snapshot().SenderReservedHTTP != 1 {
						t.Fatalf("%s blocked Q2 must not reserve: q2=%d batch=%d", tc.name, q2.Snapshot().SenderReservedHTTP, batch.Snapshot().SenderReservedHTTP)
					}
				}
			})
		}
	})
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

	t.Run("partial_usage_and_explicit_zero_no_double_reserve_or_settle", func(t *testing.T) {
		const singleReserve = 0.000752
		cases := []struct {
			name            string
			updateUsage     *meter.Usage
			endUsage        meter.Usage
			wantAllowPkt2   bool
			wantSettledUSD  float64
			wantHeldUSD     float64
			wantIn          int64
			wantOut         int64
			wantHeldIn      int64
			wantHeldOut     int64
			wantUnknownCnt  int
		}{
			{
				name:           "missing_output_even_after_zero_update_holds_output_upper",
				updateUsage:    &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(0)},
				endUsage:       meter.Usage{Input: w9Int64Ptr(100), Output: nil},
				wantAllowPkt2:  false,
				wantSettledUSD: 0.000200,
				wantHeldUSD:    0.000512,
				wantIn:         100,
				wantOut:        0,
				wantHeldIn:     0,
				wantHeldOut:    64,
				wantUnknownCnt: 1,
			},
			{
				name:           "missing_input_holds_input_upper",
				endUsage:       meter.Usage{Input: nil, Output: w9Int64Ptr(15)},
				wantAllowPkt2:  false,
				wantSettledUSD: 0.000120,
				wantHeldUSD:    0.000240,
				wantIn:         0,
				wantOut:        15,
				wantHeldIn:     120,
				wantHeldOut:    0,
				wantUnknownCnt: 1,
			},
			{
				name:           "all_missing_holds_full_reserve",
				endUsage:       meter.Usage{},
				wantAllowPkt2:  false,
				wantSettledUSD: 0,
				wantHeldUSD:    singleReserve,
				wantIn:         0,
				wantOut:        0,
				wantHeldIn:     120,
				wantHeldOut:    64,
				wantUnknownCnt: 1,
			},
			{
				name:           "all_zero_envelope_holds_full_reserve",
				endUsage:       meter.Usage{Input: w9Int64Ptr(0), Output: w9Int64Ptr(0), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				wantAllowPkt2:  false,
				wantSettledUSD: 0,
				wantHeldUSD:    singleReserve,
				wantIn:         0,
				wantOut:        0,
				wantHeldIn:     120,
				wantHeldOut:    64,
				wantUnknownCnt: 1,
			},
			{
				name:           "valid_explicit_zero_output_settles_and_allows_pkt2",
				endUsage:       meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(0)},
				wantAllowPkt2:  true,
				wantSettledUSD: 0.000200,
				wantHeldUSD:    0,
				wantIn:         100,
				wantOut:        0,
				wantHeldIn:     0,
				wantHeldOut:    0,
				wantUnknownCnt: 0,
			},
			{
				name:           "valid_explicit_zero_input_settles_and_allows_pkt2",
				endUsage:       meter.Usage{Input: w9Int64Ptr(0), Output: w9Int64Ptr(15)},
				wantAllowPkt2:  true,
				wantSettledUSD: 0.000120,
				wantHeldUSD:    0,
				wantIn:         0,
				wantOut:        15,
				wantHeldIn:     0,
				wantHeldOut:    0,
				wantUnknownCnt: 0,
			},
			{
				name:           "complete_usage_settles_and_allows_pkt2",
				endUsage:       meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)},
				wantAllowPkt2:  true,
				wantSettledUSD: 0.000320,
				wantHeldUSD:    0,
				wantIn:         100,
				wantOut:        15,
				wantHeldIn:     0,
				wantHeldOut:    0,
				wantUnknownCnt: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				batch := NewW9BatchBudget(W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    8,
					MaxLogicalSteps:         4,
					MaxQuestionSyntheticUSD: w9FloatPtr(0.0011),
					MaxBatchSyntheticUSD:    w9FloatPtr(0.0011),
				}, w9SyntheticPrices(), w9VerifiedBound(120, 64))
				q := batch.NewQuestion(nil)

				if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
					t.Fatalf("pkt1 reserve: %v", err)
				}
				q.ObservePiMeter(pirpc.MeterStageStart, meter.Usage{})
				if tc.updateUsage != nil {
					q.ObservePiMeter(pirpc.MeterStageUpdate, *tc.updateUsage)
				}
				// Calling MeterStageEnd twice must not double-settle.
				q.ObservePiMeter(pirpc.MeterStageEnd, tc.endUsage)
				q.ObservePiMeter(pirpc.MeterStageEnd, tc.endUsage)

				snap1 := q.Snapshot()
				bSnap1 := batch.Snapshot()
				assertW9FloatClose(t, "q settled", snap1.MockReported.SettledSyntheticUSD, tc.wantSettledUSD)
				assertW9FloatClose(t, "q held", snap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeldUSD)
				assertW9FloatClose(t, "q pending", snap1.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled", bSnap1.MockReported.SettledSyntheticUSD, tc.wantSettledUSD)
				assertW9FloatClose(t, "batch held", bSnap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeldUSD)
				if snap1.MockReported.InputTokens != tc.wantIn || snap1.MockReported.OutputTokens != tc.wantOut ||
					snap1.MockReported.HeldUnknownInputTokens != tc.wantHeldIn || snap1.MockReported.HeldUnknownOutputTokens != tc.wantHeldOut ||
					snap1.MockReported.UnknownSettlementCount != tc.wantUnknownCnt || snap1.MockReported.SyntheticOKResponses != 1 {
					t.Fatalf("%s snap1 mismatch: %+v", tc.name, snap1.MockReported)
				}

				err2 := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
				if tc.wantAllowPkt2 {
					if err2 != nil {
						t.Fatalf("%s expected pkt2 allowed, got %v", tc.name, err2)
					}
					q.ObservePiMeter(pirpc.MeterStageEnd, meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)})
				} else {
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("%s expected pkt2 blocked with ErrW9CostCapExceed, got %v", tc.name, err2)
					}
				}
				// FinishPiTurn after MeterStageEnd must not double-settle or double-count.
				q.FinishPiTurn(context.Background(), err2)
				q.FinishPiTurn(context.Background(), err2)

				finalQ := q.Snapshot()
				finalB := batch.Snapshot()
				wantHTTP := 1
				wantSettledFinal := tc.wantSettledUSD
				if tc.wantAllowPkt2 {
					wantHTTP = 2
					wantSettledFinal += 0.000320
				}
				if finalQ.SenderReservedHTTP != wantHTTP || finalB.SenderReservedHTTP != wantHTTP {
					t.Fatalf("%s reserved mismatch: q=%d b=%d want=%d", tc.name, finalQ.SenderReservedHTTP, finalB.SenderReservedHTTP, wantHTTP)
				}
				assertW9FloatClose(t, "final q settled", finalQ.MockReported.SettledSyntheticUSD, wantSettledFinal)
				assertW9FloatClose(t, "final q held", finalQ.MockReported.HeldUnknownSyntheticUSD, tc.wantHeldUSD)
				assertW9FloatClose(t, "final batch settled", finalB.MockReported.SettledSyntheticUSD, wantSettledFinal)
				assertW9FloatClose(t, "final batch held", finalB.MockReported.HeldUnknownSyntheticUSD, tc.wantHeldUSD)
				if finalQ.MockReported.UnknownSettlementCount != tc.wantUnknownCnt || finalB.MockReported.UnknownSettlementCount != tc.wantUnknownCnt {
					t.Fatalf("%s unknown count drifted after FinishPiTurn: q=%d b=%d want=%d",
						tc.name, finalQ.MockReported.UnknownSettlementCount, finalB.MockReported.UnknownSettlementCount, tc.wantUnknownCnt)
				}
			})
		}
	})

	// Direct unit regression of the exact ObservePiMeter -> Settle -> FinishPiTurn chain
	// for Pi's zero-defaulted cacheRead/cacheWrite vs provably reported non-zero counters,
	// across per-question-only and batch-only caps, plus abort-before-end and idempotency.
	t.Run("pi_zero_defaulted_cache_counters_held_as_unknown_and_nonzero_settled", func(t *testing.T) {
		type piCacheCase struct {
			name         string
			maxPrefix    int64
			cacheWriteP  float64
			cacheReadP   float64
			capUSD       float64
			perQuestion  bool
			updateUsage  *meter.Usage
			endUsage     *meter.Usage // nil simulates abort before MeterStageEnd (settled by FinishPiTurn)
			wantSettled  float64
			wantHeld     float64
			wantUnknown  int
			wantAllow2nd bool
		}
		cases := []piCacheCase{
			{
				name:         "cache_write_pi_zero_default_per_question_holds_0001_blocks_2nd",
				maxPrefix:    100,
				cacheWriteP:  10,
				cacheReadP:   0.5,
				capUSD:       0.0022,
				perQuestion:  true,
				updateUsage:  &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(5), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantAllow2nd: false,
			},
			{
				name:         "cache_write_pi_zero_default_batch_holds_0001_blocks_2nd",
				maxPrefix:    100,
				cacheWriteP:  10,
				cacheReadP:   0.5,
				capUSD:       0.0022,
				perQuestion:  false,
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantAllow2nd: false,
			},
			{
				name:         "cache_write_pi_nonzero_per_question_settles_exact_allows_2nd",
				maxPrefix:    100,
				cacheWriteP:  10,
				cacheReadP:   0.5,
				capUSD:       0.0022,
				perQuestion:  true,
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(10)},
				wantSettled:  0.000420,
				wantHeld:     0,
				wantUnknown:  0,
				wantAllow2nd: true,
			},
			{
				name:         "cache_read_premium_pi_zero_default_per_question_holds_0001_blocks_2nd",
				maxPrefix:    0,
				cacheWriteP:  2.5,
				cacheReadP:   12,
				capUSD:       0.0024,
				perQuestion:  true,
				updateUsage:  &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(5), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantAllow2nd: false,
			},
			{
				name:         "cache_read_premium_pi_zero_default_batch_holds_0001_blocks_2nd",
				maxPrefix:    0,
				cacheWriteP:  2.5,
				cacheReadP:   12,
				capUSD:       0.0024,
				perQuestion:  false,
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantAllow2nd: false,
			},
			{
				name:         "cache_read_premium_pi_nonzero_per_question_settles_exact_allows_2nd",
				maxPrefix:    0,
				cacheWriteP:  2.5,
				cacheReadP:   12,
				capUSD:       0.0024,
				perQuestion:  true,
				endUsage:     &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(10), Write: w9Int64Ptr(0)},
				wantSettled:  0.000420,
				wantHeld:     0,
				wantUnknown:  0,
				wantAllow2nd: true,
			},
			{
				name:         "cache_read_premium_pi_abort_after_zero_update_still_holds_0001",
				maxPrefix:    0,
				cacheWriteP:  2.5,
				cacheReadP:   12,
				capUSD:       0.0024,
				perQuestion:  true,
				updateUsage:  &meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0), Write: w9Int64Ptr(0)},
				endUsage:     nil,
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantAllow2nd: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				price := w9SyntheticPrices()
				price.CacheWritePerMillionUSD = w9FloatPtr(tc.cacheWriteP)
				price.CacheReadPerMillionUSD = w9FloatPtr(tc.cacheReadP)
				bound := w9VerifiedBound(120, 64)
				bound.MaxPrefixTokens = tc.maxPrefix
				caps := W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    4,
					MaxLogicalSteps:         4,
				}
				if tc.perQuestion {
					caps.MaxQuestionSyntheticUSD = w9FloatPtr(tc.capUSD)
				} else {
					caps.MaxBatchSyntheticUSD = w9FloatPtr(tc.capUSD)
				}

				batch := NewW9BatchBudget(caps, price, bound)
				q := batch.NewQuestion(nil)
				if err := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64}); err != nil {
					t.Fatalf("%s pkt1 reserve: %v", tc.name, err)
				}
				q.ObservePiMeter(pirpc.MeterStageStart, meter.Usage{})
				if tc.updateUsage != nil {
					q.ObservePiMeter(pirpc.MeterStageUpdate, *tc.updateUsage)
				}
				if tc.endUsage != nil {
					// Duplicate MeterStageEnd must remain strictly idempotent.
					q.ObservePiMeter(pirpc.MeterStageEnd, *tc.endUsage)
					q.ObservePiMeter(pirpc.MeterStageEnd, *tc.endUsage)
				} else {
					q.FinishPiTurn(context.Background(), errors.New("stream aborted"))
					q.FinishPiTurn(context.Background(), errors.New("stream aborted"))
				}

				snap1 := q.Snapshot()
				bSnap1 := batch.Snapshot()
				assertW9FloatClose(t, "q settled", snap1.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held", snap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending", snap1.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled", bSnap1.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held", bSnap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				if snap1.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap1.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("%s unknown count q=%d b=%d want=%d", tc.name, snap1.MockReported.UnknownSettlementCount, bSnap1.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}

				err2 := q.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 2, Bytes: 300, Reply: 64})
				if tc.wantAllow2nd {
					if err2 != nil {
						t.Fatalf("%s expected pkt2 allowed, got %v", tc.name, err2)
					}
					q.ObservePiMeter(pirpc.MeterStageEnd, *tc.endUsage)
				} else {
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("%s expected pkt2 blocked with ErrW9CostCapExceed, got %v", tc.name, err2)
					}
					if q.Snapshot().SenderReservedHTTP != 1 || batch.Snapshot().SenderReservedHTTP != 1 {
						t.Fatalf("%s blocked pkt2 must not increment SenderReservedHTTP", tc.name)
					}
				}
				// FinishPiTurn after MeterStageEnd must not double-settle.
				q.FinishPiTurn(context.Background(), err2)
				q.FinishPiTurn(context.Background(), err2)
				if !tc.perQuestion && !tc.wantAllow2nd {
					q2 := batch.NewQuestion(nil)
					errQ2 := q2.ReservePiSend(context.Background(), pirpc.PreSendBudgetInfo{Attempt: 1, Bytes: 300, Reply: 64})
					if !errors.Is(errQ2, ErrW9BudgetExceeded) || !errors.Is(errQ2, ErrW9CostCapExceed) {
						t.Fatalf("%s batch Q2 expected ErrW9CostCapExceed, got %v", tc.name, errQ2)
					}
					if q2.Snapshot().SenderReservedHTTP != 0 || batch.Snapshot().SenderReservedHTTP != 1 {
						t.Fatalf("%s blocked batch Q2 must not reserve", tc.name)
					}
				}
			})
		}
	})
}

// TestW9BudgetSurchargeAndMultiItemSettlementControl verifies:
//  1. Direct HTTP loopback reproduction of the SurchargeMaxUSD=0.001 / cap=0.0022
//     counterexample (per-question cap alone AND batch cap alone) plus the matching
//     SurchargeMaxUSD=0.0 zero-surcharge controls (3 packets, 1 commit).
//  2. Unified item-by-item upper-bound & settlement semantics across ALL 6 billing
//     components (input, output, cache read, cache write, inline media surcharge,
//     other surcharge), separating explicit 0 from missing/unconfirmed, refusing
//     unknown bounds before send, and guaranteeing idempotent settlement.
func TestW9BudgetSurchargeAndMultiItemSettlementControl(t *testing.T) {
	t.Run("direct_http_surcharge_0001_cap_00022_counterexample_and_zero_control", func(t *testing.T) {
		cases := []struct {
			name         string
			surchargeMax float64
			perQuestion  bool
			wantErr      bool
			wantHits     int32
			wantSettled  float64
			wantHeld     float64
			wantUnknown  int
			wantDeltaTrn int
		}{
			{
				name:         "per_question_cap_only_surcharge_0001_blocks_2nd",
				surchargeMax: 0.001,
				perQuestion:  true,
				wantErr:      true,
				wantHits:     1,
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantDeltaTrn: 0,
			},
			{
				name:         "batch_cap_only_surcharge_0001_blocks_2nd",
				surchargeMax: 0.001,
				perQuestion:  false,
				wantErr:      true,
				wantHits:     1,
				wantSettled:  0.000320,
				wantHeld:     0.001000,
				wantUnknown:  1,
				wantDeltaTrn: 0,
			},
			{
				name:         "per_question_cap_only_zero_surcharge_completes_3",
				surchargeMax: 0.0,
				perQuestion:  true,
				wantErr:      false,
				wantHits:     3,
				wantSettled:  0.001040,
				wantHeld:     0,
				wantUnknown:  0,
				wantDeltaTrn: 1,
			},
			{
				name:         "batch_cap_only_zero_surcharge_completes_3",
				surchargeMax: 0.0,
				perQuestion:  false,
				wantErr:      false,
				wantHits:     3,
				wantSettled:  0.001040,
				wantHeld:     0,
				wantUnknown:  0,
				wantDeltaTrn: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv, hits, _ := newW9ThreeStepUsageModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, w9UsageComplete, false, nil)
				env, sid := setupW9BudgetEnv(t, srv.URL, nil)
				turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

				price := w9SyntheticPrices()
				price.SurchargeMaxUSD = w9FloatPtr(tc.surchargeMax)
				caps := W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    4,
					MaxLogicalSteps:         4,
				}
				if tc.perQuestion {
					caps.MaxQuestionSyntheticUSD = w9FloatPtr(0.0022)
				} else {
					caps.MaxBatchSyntheticUSD = w9FloatPtr(0.0022)
				}

				batch := NewW9BatchBudget(caps, price, w9VerifiedBound(120, 64))
				q := batch.NewQuestion(nil)
				err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
				if tc.wantErr {
					if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
						t.Fatalf("%s expected ErrW9CostCapExceed, got %v", tc.name, err)
					}
				} else if err != nil {
					t.Fatalf("%s unexpected error: %v", tc.name, err)
				}

				snap := q.Snapshot()
				bSnap := batch.Snapshot()
				if hits.Load() != tc.wantHits || snap.SenderReservedHTTP != int(tc.wantHits) || bSnap.SenderReservedHTTP != int(tc.wantHits) {
					t.Fatalf("%s hits/reserved mismatch: hits=%d q=%d b=%d want=%d",
						tc.name, hits.Load(), snap.SenderReservedHTTP, bSnap.SenderReservedHTTP, tc.wantHits)
				}
				assertW9FloatClose(t, "q settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "batch pending_usd", bSnap.MockReported.PendingReservedSyntheticUSD, 0)
				if snap.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("%s unknown count mismatch: q=%d b=%d want=%d",
						tc.name, snap.MockReported.UnknownSettlementCount, bSnap.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}
				turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
				if len(turnsAfter)-len(turnsBefore) != tc.wantDeltaTrn {
					t.Fatalf("%s committed turns delta=%d, want %d", tc.name, len(turnsAfter)-len(turnsBefore), tc.wantDeltaTrn)
				}

				// For batch cap counterexample, a 2nd question sharing the batch MUST be refused before 1st send.
				if !tc.perQuestion && tc.wantErr {
					q2 := batch.NewQuestion(nil)
					err2 := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("%s batch Q2 expected ErrW9CostCapExceed, got %v", tc.name, err2)
					}
					if hits.Load() != tc.wantHits || q2.Snapshot().SenderReservedHTTP != 0 {
						t.Fatalf("%s batch Q2 must send 0 packets, hits=%d q2Reserved=%d", tc.name, hits.Load(), q2.Snapshot().SenderReservedHTTP)
					}
				}
			})
		}
	})

	t.Run("all_billing_items_upper_bound_and_settlement", func(t *testing.T) {
		type itemCase struct {
			name        string
			price       W9SyntheticPriceTable
			bound       *W9RequestUpperBound
			capUSD      float64
			outcome     W9SendOutcome
			wantReserve float64
			wantSettled float64
			wantHeld    float64
			wantUnknown int
			wantPkt2OK  bool
		}

		priceWithSurcharge := func(s float64) W9SyntheticPriceTable {
			p := w9SyntheticPrices()
			p.SurchargeMaxUSD = w9FloatPtr(s)
			return p
		}
		priceWithHighCacheRead := func() W9SyntheticPriceTable {
			p := w9SyntheticPrices()
			p.CacheReadPerMillionUSD = w9FloatPtr(5.0) // > InputPerMillionUSD (2.0)
			return p
		}
		boundWithPrefix := func(maxIn, maxOut, maxPrefix int64) *W9RequestUpperBound {
			return &W9RequestUpperBound{MaxInputTokens: maxIn, MaxOutputTokens: maxOut, MaxPrefixTokens: maxPrefix}
		}
		boundWithMedia := func(maxIn, maxOut int64, mediaUSD float64) *W9RequestUpperBound {
			return &W9RequestUpperBound{MaxInputTokens: maxIn, MaxOutputTokens: maxOut, HasInlineMedia: true, MediaSurcharge: w9FloatPtr(mediaUSD)}
		}

		cases := []itemCase{
			{
				name:        "surcharge_omitted_holds_0001_blocks_pkt2",
				price:       priceWithSurcharge(0.001),
				bound:       w9VerifiedBound(120, 64),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
				wantPkt2OK:  false, // 0.000320 + 0.001 + 0.001752 = 0.003072 > 0.0022
			},
			{
				name:        "surcharge_explicit_zero_releases_surcharge_allows_pkt2",
				price:       priceWithSurcharge(0.001),
				bound:       w9VerifiedBound(120, 64),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}, SurchargeUSD: w9FloatPtr(0.0)},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true, // 0.000320 + 0.001752 = 0.002072 <= 0.0022
			},
			{
				name:        "surcharge_explicit_nonzero_settles_once",
				price:       priceWithSurcharge(0.001),
				bound:       w9VerifiedBound(120, 64),
				capUSD:      0.0025,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}, SurchargeUSD: w9FloatPtr(0.0004)},
				wantReserve: 0.001752,
				wantSettled: 0.000720,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true, // 0.000720 + 0.001752 = 0.002472 <= 0.0025
			},
			{
				name:        "media_surcharge_omitted_holds_media_upper_blocks_pkt2",
				price:       w9SyntheticPrices(),
				bound:       boundWithMedia(120, 64, 0.001),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
				wantPkt2OK:  false,
			},
			{
				name:        "media_surcharge_explicit_zero_releases_allows_pkt2",
				price:       w9SyntheticPrices(),
				bound:       boundWithMedia(120, 64, 0.001),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}, MediaSurchargeUSD: w9FloatPtr(0.0)},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true,
			},
			{
				name:        "cache_write_omitted_with_prefix_bound_holds_write_upper_blocks_pkt2",
				price:       w9SyntheticPrices(),
				bound:       boundWithPrefix(120, 64, 400), // cacheWriteUpper = 400/1e6 * 2.5 = 0.001000
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0.001000,
				wantUnknown: 1,
				wantPkt2OK:  false,
			},
			{
				name:        "cache_write_explicit_zero_releases_write_upper_allows_pkt2",
				price:       w9SyntheticPrices(),
				bound:       boundWithPrefix(120, 64, 400),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Write: w9Int64Ptr(0)}},
				wantReserve: 0.001752,
				wantSettled: 0.000320,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true,
			},
			{
				name:        "cache_write_explicit_nonzero_settles_once",
				price:       w9SyntheticPrices(),
				bound:       boundWithPrefix(120, 64, 400),
				capUSD:      0.0022,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Write: w9Int64Ptr(40)}}, // 40/1e6*2.5=0.000100
				wantReserve: 0.001752,
				wantSettled: 0.000420,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true, // 0.000420 + 0.001752 = 0.002172 <= 0.0022
			},
			{
				name:        "cache_read_higher_than_input_omitted_holds_premium",
				price:       priceWithHighCacheRead(),
				bound:       w9VerifiedBound(120, 64), // inUpper = 120/1e6 * 5.0 = 0.000600, outUpper = 0.000512 => 0.001112
				capUSD:      0.0016,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15)}},
				wantReserve: 0.001112,
				wantSettled: 0.000320,
				wantHeld:    0.000300, // 100/1e6 * (5.0 - 2.0)
				wantUnknown: 1,
				wantPkt2OK:  false, // 0.000320 + 0.000300 + 0.001112 = 0.001732 > 0.0016
			},
			{
				name:        "cache_read_higher_than_input_explicit_zero_releases_premium",
				price:       priceWithHighCacheRead(),
				bound:       w9VerifiedBound(120, 64),
				capUSD:      0.0016,
				outcome:     W9SendOutcome{Usage: meter.Usage{Input: w9Int64Ptr(100), Output: w9Int64Ptr(15), Read: w9Int64Ptr(0)}},
				wantReserve: 0.001112,
				wantSettled: 0.000320,
				wantHeld:    0,
				wantUnknown: 0,
				wantPkt2OK:  true, // 0.000320 + 0.001112 = 0.001432 <= 0.0016
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotUpper, err := tc.bound.CostUpperUSD(tc.price)
				if err != nil {
					t.Fatalf("%s CostUpperUSD error: %v", tc.name, err)
				}
				assertW9FloatClose(t, "CostUpperUSD", gotUpper, tc.wantReserve)

				batch := NewW9BatchBudget(W9BudgetCaps{
					MaxQuestionHTTPAttempts: 4,
					MaxBatchHTTPAttempts:    4,
					MaxLogicalSteps:         4,
					MaxQuestionSyntheticUSD: w9FloatPtr(tc.capUSD),
					MaxBatchSyntheticUSD:    w9FloatPtr(tc.capUSD),
				}, tc.price, tc.bound)
				q := batch.NewQuestion(nil)
				req := W9SendRequest{
					Protocol:         "chat",
					Kind:             w9AttemptMain,
					Step:             0,
					IsNewLogicalStep: true,
					RawPayloadBytes:  300,
					DeclaredMaxOut:   64,
				}
				resv1, err := q.Reserve(context.Background(), req)
				if err != nil {
					t.Fatalf("%s pkt1 reserve failed: %v", tc.name, err)
				}
				// Settle twice to prove idempotency (no double-charge, no double-release).
				resv1.Settle(tc.outcome)
				resv1.Settle(tc.outcome)

				snap1 := q.Snapshot()
				bSnap1 := batch.Snapshot()
				assertW9FloatClose(t, "q settled", snap1.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "q held", snap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				assertW9FloatClose(t, "q pending", snap1.MockReported.PendingReservedSyntheticUSD, 0)
				assertW9FloatClose(t, "batch settled", bSnap1.MockReported.SettledSyntheticUSD, tc.wantSettled)
				assertW9FloatClose(t, "batch held", bSnap1.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
				if snap1.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap1.MockReported.UnknownSettlementCount != tc.wantUnknown {
					t.Fatalf("%s unknown count q=%d b=%d want=%d", tc.name, snap1.MockReported.UnknownSettlementCount, bSnap1.MockReported.UnknownSettlementCount, tc.wantUnknown)
				}

				resv2, err2 := q.Reserve(context.Background(), req)
				if tc.wantPkt2OK {
					if err2 != nil || resv2 == nil {
						t.Fatalf("%s expected pkt2 allowed, got err=%v", tc.name, err2)
					}
					resv2.Settle(tc.outcome)
				} else {
					if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
						t.Fatalf("%s expected pkt2 blocked by cost cap, got err=%v", tc.name, err2)
					}
					if q.Snapshot().SenderReservedHTTP != 1 || batch.Snapshot().SenderReservedHTTP != 1 {
						t.Fatalf("%s blocked pkt2 must not increment SenderReservedHTTP", tc.name)
					}
				}
			})
		}
	})
}

// TestW9BudgetCacheWriteAndReadPremiumControl verifies Direct HTTP loopback controls for
// cache-write (MaxPrefixTokens=100, CacheWritePerMillionUSD=10, cap=0.0022) and
// cache-read-premium (CacheReadPerMillionUSD=12, cap=0.0024) across per-question-only
// and batch-only caps, comparing:
//   - omitted cache fields -> settled=0.000320, held=0.001000, blocks 2nd packet & batch Q2
//   - provable explicit zero (prompt_tokens_details.cache_write_tokens=0 / cached_tokens=0)
//     -> settles 0.000320/pkt, held=0, allows 2nd packet, blocks 3rd packet
//   - non-zero reported (cache_write_tokens=10 / cached_tokens=10)
//     -> settles 0.000420/pkt, held=0, allows 2nd packet, blocks 3rd packet
func TestW9BudgetCacheWriteAndReadPremiumControl(t *testing.T) {
	type directCacheCase struct {
		name         string
		mode         w9Step1UsageMode
		maxPrefix    int64
		cacheWriteP  float64
		cacheReadP   float64
		capUSD       float64
		perQuestion  bool
		wantHits     int32
		wantSettled  float64
		wantHeld     float64
		wantUnknown  int
		wantReadTok  int64
		wantWriteTok int64
	}
	cases := []directCacheCase{
		// Cache write: omitted vs provable explicit zero vs non-zero (per-question & batch).
		{
			name:        "cache_write_omitted_per_question_blocks_2nd",
			mode:        w9UsageComplete,
			maxPrefix:   100,
			cacheWriteP: 10,
			cacheReadP:  0.5,
			capUSD:      0.0022,
			perQuestion: true,
			wantHits:    1,
			wantSettled: 0.000320,
			wantHeld:    0.001000,
			wantUnknown: 1,
		},
		{
			name:        "cache_write_omitted_batch_blocks_2nd",
			mode:        w9UsageComplete,
			maxPrefix:   100,
			cacheWriteP: 10,
			cacheReadP:  0.5,
			capUSD:      0.0022,
			perQuestion: false,
			wantHits:    1,
			wantSettled: 0.000320,
			wantHeld:    0.001000,
			wantUnknown: 1,
		},
		{
			name:        "cache_write_explicit_zero_per_question_allows_2nd_blocks_3rd",
			mode:        w9UsageExplicitZeroCacheWrite,
			maxPrefix:   100,
			cacheWriteP: 10,
			cacheReadP:  0.5,
			capUSD:      0.0022,
			perQuestion: true,
			wantHits:    2,
			wantSettled: 0.000640,
			wantHeld:    0,
			wantUnknown: 0,
		},
		{
			name:        "cache_write_explicit_zero_batch_allows_2nd_blocks_3rd",
			mode:        w9UsageExplicitZeroCacheWrite,
			maxPrefix:   100,
			cacheWriteP: 10,
			cacheReadP:  0.5,
			capUSD:      0.0022,
			perQuestion: false,
			wantHits:    2,
			wantSettled: 0.000640,
			wantHeld:    0,
			wantUnknown: 0,
		},
		{
			name:         "cache_write_nonzero_per_question_allows_2nd_blocks_3rd",
			mode:         w9UsageNonZeroCacheWrite,
			maxPrefix:    100,
			cacheWriteP:  10,
			cacheReadP:   0.5,
			capUSD:       0.0022,
			perQuestion:  true,
			wantHits:     2,
			wantSettled:  0.000840,
			wantHeld:     0,
			wantUnknown:  0,
			wantWriteTok: 20,
		},
		{
			name:         "cache_write_nonzero_batch_allows_2nd_blocks_3rd",
			mode:         w9UsageNonZeroCacheWrite,
			maxPrefix:    100,
			cacheWriteP:  10,
			cacheReadP:   0.5,
			capUSD:       0.0022,
			perQuestion:  false,
			wantHits:     2,
			wantSettled:  0.000840,
			wantHeld:     0,
			wantUnknown:  0,
			wantWriteTok: 20,
		},
		// Cache read premium: omitted vs provable explicit zero vs non-zero (per-question & batch).
		{
			name:        "cache_read_premium_omitted_per_question_blocks_2nd",
			mode:        w9UsageComplete,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: true,
			wantHits:    1,
			wantSettled: 0.000320,
			wantHeld:    0.001000,
			wantUnknown: 1,
		},
		{
			name:        "cache_read_premium_omitted_batch_blocks_2nd",
			mode:        w9UsageComplete,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: false,
			wantHits:    1,
			wantSettled: 0.000320,
			wantHeld:    0.001000,
			wantUnknown: 1,
		},
		{
			name:        "cache_read_premium_explicit_zero_per_question_allows_2nd_blocks_3rd",
			mode:        w9UsageExplicitZeroCache,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: true,
			wantHits:    2,
			wantSettled: 0.000640,
			wantHeld:    0,
			wantUnknown: 0,
		},
		{
			name:        "cache_read_premium_explicit_zero_batch_allows_2nd_blocks_3rd",
			mode:        w9UsageExplicitZeroCache,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: false,
			wantHits:    2,
			wantSettled: 0.000640,
			wantHeld:    0,
			wantUnknown: 0,
		},
		{
			name:        "cache_read_premium_nonzero_per_question_allows_2nd_blocks_3rd",
			mode:        w9UsageNonZeroCacheRead,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: true,
			wantHits:    2,
			wantSettled: 0.000840,
			wantHeld:    0,
			wantUnknown: 0,
			wantReadTok: 20,
		},
		{
			name:        "cache_read_premium_nonzero_batch_allows_2nd_blocks_3rd",
			mode:        w9UsageNonZeroCacheRead,
			maxPrefix:   0,
			cacheWriteP: 2.5,
			cacheReadP:  12,
			capUSD:      0.0024,
			perQuestion: false,
			wantHits:    2,
			wantSettled: 0.000840,
			wantHeld:    0,
			wantUnknown: 0,
			wantReadTok: 20,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits, _ := newW9ThreeStepAllModeUpstream(t, [3]int{100, 100, 120}, [3]int{15, 15, 20}, tc.mode, nil)
			env, sid := setupW9BudgetEnv(t, srv.URL, nil)
			turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

			price := w9SyntheticPrices()
			price.CacheWritePerMillionUSD = w9FloatPtr(tc.cacheWriteP)
			price.CacheReadPerMillionUSD = w9FloatPtr(tc.cacheReadP)
			bound := w9VerifiedBound(120, 64)
			bound.MaxPrefixTokens = tc.maxPrefix
			caps := W9BudgetCaps{
				MaxQuestionHTTPAttempts: 4,
				MaxBatchHTTPAttempts:    4,
				MaxLogicalSteps:         4,
			}
			if tc.perQuestion {
				caps.MaxQuestionSyntheticUSD = w9FloatPtr(tc.capUSD)
			} else {
				caps.MaxBatchSyntheticUSD = w9FloatPtr(tc.capUSD)
			}

			batch := NewW9BatchBudget(caps, price, bound)
			q := batch.NewQuestion(nil)
			err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
			if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9CostCapExceed) {
				t.Fatalf("direct %s expected ErrW9CostCapExceed, got %v", tc.name, err)
			}
			snap := q.Snapshot()
			bSnap := batch.Snapshot()
			if hits.Load() != tc.wantHits || snap.SenderReservedHTTP != int(tc.wantHits) || bSnap.SenderReservedHTTP != int(tc.wantHits) {
				t.Fatalf("direct %s hits/reserved mismatch: hits=%d q=%d b=%d want=%d",
					tc.name, hits.Load(), snap.SenderReservedHTTP, bSnap.SenderReservedHTTP, tc.wantHits)
			}
			assertW9FloatClose(t, "q settled_usd", snap.MockReported.SettledSyntheticUSD, tc.wantSettled)
			assertW9FloatClose(t, "q held_usd", snap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
			assertW9FloatClose(t, "q pending_usd", snap.MockReported.PendingReservedSyntheticUSD, 0)
			assertW9FloatClose(t, "batch settled_usd", bSnap.MockReported.SettledSyntheticUSD, tc.wantSettled)
			assertW9FloatClose(t, "batch held_usd", bSnap.MockReported.HeldUnknownSyntheticUSD, tc.wantHeld)
			assertW9FloatClose(t, "batch pending_usd", bSnap.MockReported.PendingReservedSyntheticUSD, 0)
			if snap.MockReported.UnknownSettlementCount != tc.wantUnknown || bSnap.MockReported.UnknownSettlementCount != tc.wantUnknown {
				t.Fatalf("direct %s unknown count q=%d b=%d want=%d", tc.name, snap.MockReported.UnknownSettlementCount, bSnap.MockReported.UnknownSettlementCount, tc.wantUnknown)
			}
			if snap.MockReported.CacheReadTokens != tc.wantReadTok || snap.MockReported.CacheWriteTokens != tc.wantWriteTok {
				t.Fatalf("direct %s cache tokens read=%d(want %d) write=%d(want %d)",
					tc.name, snap.MockReported.CacheReadTokens, tc.wantReadTok, snap.MockReported.CacheWriteTokens, tc.wantWriteTok)
			}
			turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
			if len(turnsAfter) != len(turnsBefore) {
				t.Fatalf("direct %s must commit 0 partial turns", tc.name)
			}
			if !tc.perQuestion {
				q2 := batch.NewQuestion(nil)
				err2 := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q2), sid, "", false, func(StreamEvent) {})
				if !errors.Is(err2, ErrW9BudgetExceeded) || !errors.Is(err2, ErrW9CostCapExceed) {
					t.Fatalf("direct %s batch Q2 expected ErrW9CostCapExceed, got %v", tc.name, err2)
				}
				if hits.Load() != tc.wantHits || q2.Snapshot().SenderReservedHTTP != 0 {
					t.Fatalf("direct %s batch Q2 must send 0 packets, hits=%d q2Reserved=%d", tc.name, hits.Load(), q2.Snapshot().SenderReservedHTTP)
				}
			}
		})
	}
}
