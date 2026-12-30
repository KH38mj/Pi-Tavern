package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// Sentinel errors returned by the W9-5 pre-send budget guard.
// All of these are distinct from contextbudget.ErrLocal and contextbudget.ErrProvider
// so Direct HTTP and Pi RPC never treat a hard budget stop as a retryable overflow.
var (
	ErrW9BudgetExceeded       = errors.New("w9_budget_exceeded_before_send")
	ErrW9UnknownPriceOrBound  = errors.New("w9_unknown_price_or_cost_bound")
	ErrW9ToolOutputCapExceed  = errors.New("w9_tool_output_cap_exceeded")
	ErrW9LogicalStepCapExceed = errors.New("w9_logical_step_cap_exceeded")
	ErrW9TokenCapExceed       = errors.New("w9_token_cap_exceeded")
	ErrW9HTTPCapExceed        = errors.New("w9_http_attempt_cap_exceeded")
	ErrW9CostCapExceed        = errors.New("w9_synthetic_cost_cap_exceeded")
)

type w9AttemptKind string

const (
	w9AttemptMain     w9AttemptKind = "main"
	w9AttemptFallback w9AttemptKind = "fallback"
	w9AttemptRetry    w9AttemptKind = "retry"
	w9AttemptRollup   w9AttemptKind = "rollup"
)

// W9SyntheticPriceTable defines synthetic per-million-token prices and surcharge bounds
// used ONLY in isolated loopback tests. Nil pointers represent unknown prices and
// cause mock-billed sends to be refused before sending.
type W9SyntheticPriceTable struct {
	Version                 string   `json:"version"`
	PricingMode             string   `json:"pricing_mode,omitempty"`
	MeteringCoverage        string   `json:"metering_coverage,omitempty"`
	InputPerMillionUSD      *float64 `json:"input_per_million_usd,omitempty"`
	OutputPerMillionUSD     *float64 `json:"output_per_million_usd,omitempty"`
	CacheReadPerMillionUSD  *float64 `json:"cache_read_per_million_usd,omitempty"`
	CacheWritePerMillionUSD *float64 `json:"cache_write_per_million_usd,omitempty"`
	ThinkingPerMillionUSD   *float64 `json:"thinking_per_million_usd,omitempty"`
	SurchargeMaxUSD         *float64 `json:"surcharge_max_usd,omitempty"`
	// RequireCostBound enforces fail-closed refusal whenever unit price or
	// per-request cost upper bound is unknown before sending.
	RequireCostBound bool `json:"require_cost_bound"`
}

const (
	W9PricingModeSyntheticRehearsal = "synthetic_rehearsal"
	W9PricingModeLiveAuthorized     = "live_authorized"
)

// W9ExternalReserveRequest is sent to a trusted cross-process batch meter
// before any outbound provider HTTP packet is transmitted.
type W9ExternalReserveRequest struct {
	BatchID           string   `json:"batch_id"`
	TurnID            string   `json:"turn_id,omitempty"`
	PricingMode       string   `json:"pricing_mode"`
	PriceVersion      string   `json:"price_version,omitempty"`
	Protocol          string   `json:"protocol"`
	Model             string   `json:"model,omitempty"`
	Kind              string   `json:"kind"`
	Step              int      `json:"step"`
	IsNewLogicalStep  bool     `json:"is_new_logical_step"`
	RawPayloadBytes   int      `json:"raw_payload_bytes"`
	DeclaredMaxOut    int      `json:"declared_max_out,omitempty"`
	InUpperTokens     int64    `json:"in_upper_tokens"`
	OutUpperTokens    int64    `json:"out_upper_tokens"`
	CostUpperUSD      float64  `json:"cost_upper_usd"`
	HasCost           bool     `json:"has_cost"`
	MaxBatchHTTP      int      `json:"max_batch_http,omitempty"`
	MaxBatchUSD       *float64 `json:"max_batch_usd,omitempty"`
	MaxBatchInTokens  int64    `json:"max_batch_in_tokens,omitempty"`
	MaxBatchOutTokens int64    `json:"max_batch_out_tokens,omitempty"`
}

// W9ExternalToolReturnRecord captures an independent host-side tool execution
// return forwarded to the trusted loopback meter in w9eval mode.
type W9ExternalToolReturnRecord struct {
	BatchID  string `json:"batch_id"`
	TurnID   string `json:"turn_id,omitempty"`
	Step     int    `json:"step"`
	CallID   string `json:"call_id"`
	ToolName string `json:"tool_name"`
	Output   string `json:"output"`
}

// W9ExternalToolReturnReporter is an optional extension implemented by external
// meters that independently collect host tool return evidence.
type W9ExternalToolReturnReporter interface {
	RecordToolReturn(rec W9ExternalToolReturnRecord) error
}

// W9ExternalSettleRequest finalizes a single cross-process reservation once.
type W9ExternalSettleRequest struct {
	BatchID         string  `json:"batch_id"`
	ReservationID   string  `json:"reservation_id"`
	Failed          bool    `json:"failed"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	HeldInputTokens int64   `json:"held_input_tokens"`
	HeldOutputTokens int64  `json:"held_output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	ThinkingTokens   int64   `json:"thinking_tokens,omitempty"`
	HasInput         bool    `json:"has_input"`
	HasOutput        bool    `json:"has_output"`
	HasCacheRead     bool    `json:"has_cache_read"`
	HasCacheWrite    bool    `json:"has_cache_write"`
	HasThinking      bool    `json:"has_thinking,omitempty"`
	SettledUSD       float64 `json:"settled_usd"`
	HeldUSD         float64 `json:"held_usd"`
	HasCost         bool    `json:"has_cost"`
	HasUnknown      bool    `json:"has_unknown"`
}

// W9ExternalBatchMeter is a trusted cross-process atomic reservation & settlement
// coordinator. Implementations must fail closed if the meter is unreachable, the
// batch_id is unknown, revoked, or any batch cap would be exceeded.
type W9ExternalBatchMeter interface {
	Reserve(ctx context.Context, req W9ExternalReserveRequest) (reservationID string, err error)
	Settle(req W9ExternalSettleRequest) error
}

// W9RequestUpperBound carries the verified per-request billing upper bound
// (never derived from contextbudget.TokensForBytes heuristic estimates).
type W9RequestUpperBound struct {
	MaxInputTokens       int64    `json:"max_input_tokens"`
	MaxOutputTokens      int64    `json:"max_output_tokens"`
	MaxPrefixTokens      int64    `json:"max_prefix_tokens,omitempty"`
	MaxThinkingTokens    int64    `json:"max_thinking_tokens,omitempty"`
	HasInlineMedia       bool     `json:"has_inline_media,omitempty"`
	MediaSurcharge       *float64 `json:"media_surcharge_usd,omitempty"`
	EnforcePayloadBounds bool     `json:"enforce_payload_bounds,omitempty"`
	FrozenModel          string   `json:"frozen_model,omitempty"`
	FrozenProtocol       string   `json:"frozen_protocol,omitempty"`
}

// w9CostUpperBreakdown records the per-item provable upper bound in synthetic USD
// reserved before sending so settlement can settle known items once and hold the
// exact reserved upper bound for any unconfirmed/unknown item.
type w9CostUpperBreakdown struct {
	inputUSD      float64
	outputUSD     float64
	thinkingUSD   float64
	cacheWriteUSD float64
	mediaUSD      float64
	surchargeUSD  float64
	totalUSD      float64
}

func (b W9RequestUpperBound) costUpperBreakdown(p W9SyntheticPriceTable) (w9CostUpperBreakdown, error) {
	if p.MeteringCoverage != "" && p.MeteringCoverage != "verified" {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: metering_coverage=%q is not verified", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound, p.MeteringCoverage)
	}
	if b.MaxInputTokens <= 0 || b.MaxOutputTokens <= 0 || b.MaxPrefixTokens < 0 || b.MaxThinkingTokens < 0 {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: verified max input/output tokens must be positive (heuristic TokensForBytes is not a bound)", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if !validNonNegFloat(p.InputPerMillionUSD) || !validNonNegFloat(p.OutputPerMillionUSD) ||
		!validNonNegFloat(p.CacheReadPerMillionUSD) || !validNonNegFloat(p.SurchargeMaxUSD) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: unit price or surcharge upper bound is unknown", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if p.CacheWritePerMillionUSD != nil && !validNonNegFloat(p.CacheWritePerMillionUSD) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: cache write unit price is invalid", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if p.ThinkingPerMillionUSD != nil && !validNonNegFloat(p.ThinkingPerMillionUSD) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: thinking unit price is invalid", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if b.MaxPrefixTokens > 0 && !validNonNegFloat(p.CacheWritePerMillionUSD) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: cache write unit price is unknown for non-zero prefix bound", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if b.MediaSurcharge != nil && !validNonNegFloat(b.MediaSurcharge) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: inline media surcharge upper bound is invalid", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	if b.HasInlineMedia && !validNonNegFloat(b.MediaSurcharge) {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: inline media surcharge upper bound is unknown", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}

	inRate := *p.InputPerMillionUSD
	if *p.CacheReadPerMillionUSD > inRate {
		inRate = *p.CacheReadPerMillionUSD
	}
	outRate := *p.OutputPerMillionUSD
	thinkRate := outRate
	if p.ThinkingPerMillionUSD != nil {
		thinkRate = *p.ThinkingPerMillionUSD
	}
	maxOutRate := outRate
	if thinkRate > maxOutRate {
		maxOutRate = thinkRate
	}
	outputUSD := (float64(b.MaxOutputTokens) / 1e6) * maxOutRate
	var thinkingUSD float64
	if b.FrozenProtocol == "google-generative-ai" {
		thinkingUSD = (float64(b.MaxThinkingTokens) / 1e6) * thinkRate
	}
	bd := w9CostUpperBreakdown{
		inputUSD:     (float64(b.MaxInputTokens) / 1e6) * inRate,
		outputUSD:    outputUSD,
		thinkingUSD:  thinkingUSD,
		surchargeUSD: *p.SurchargeMaxUSD,
	}
	if b.MaxPrefixTokens > 0 {
		bd.cacheWriteUSD = (float64(b.MaxPrefixTokens) / 1e6) * (*p.CacheWritePerMillionUSD)
	}
	if b.HasInlineMedia && b.MediaSurcharge != nil {
		bd.mediaUSD = *b.MediaSurcharge
	}
	bd.totalUSD = bd.inputUSD + bd.outputUSD + bd.thinkingUSD + bd.cacheWriteUSD + bd.mediaUSD + bd.surchargeUSD
	if math.IsNaN(bd.totalUSD) || math.IsInf(bd.totalUSD, 0) || bd.totalUSD < 0 {
		return w9CostUpperBreakdown{}, fmt.Errorf("%w: %w: computed cost upper bound is invalid", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
	}
	return bd, nil
}

// CostUpperUSD computes the provable per-request upper bound in synthetic USD
// following AGENTIC_RECALL_REVIEW.md §3.3.6. Returns ErrW9UnknownPriceOrBound
// whenever any required unit price or token/surcharge bound is unknown.
func (b W9RequestUpperBound) CostUpperUSD(p W9SyntheticPriceTable) (float64, error) {
	bd, err := b.costUpperBreakdown(p)
	if err != nil {
		return 0, err
	}
	return bd.totalUSD, nil
}

func validNonNegFloat(v *float64) bool {
	return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0
}

// W9BudgetCaps configures simultaneous multi-dimensional caps for isolated evals.
// Zero values mean uncapped for that dimension (nil pointers mean uncapped for USD).
type W9BudgetCaps struct {
	MaxLogicalSteps              int      `json:"max_logical_steps,omitempty"`
	MaxSingleToolOutputBytes     int      `json:"max_single_tool_output_bytes,omitempty"`
	MaxCumulativeToolOutputBytes int      `json:"max_cumulative_tool_output_bytes,omitempty"`
	MaxInputTokens               int64    `json:"max_input_tokens,omitempty"`
	MaxOutputTokens              int64    `json:"max_output_tokens,omitempty"`
	MaxQuestionHTTPAttempts      int      `json:"max_question_http_attempts,omitempty"`
	MaxBatchHTTPAttempts         int      `json:"max_batch_http_attempts,omitempty"`
	MaxQuestionSyntheticUSD      *float64 `json:"max_question_synthetic_usd,omitempty"`
	MaxBatchSyntheticUSD         *float64 `json:"max_batch_synthetic_usd,omitempty"`
}

// W9EstimatedAccounting holds heuristic byte-based estimates ONLY.
// Explicitly separated from mock-reported usage and actual billing.
type W9EstimatedAccounting struct {
	HeuristicInputTokens int64  `json:"heuristic_input_tokens"`
	Method               string `json:"method"`
	IsCostUpperBound     bool   `json:"is_cost_upper_bound"`
}

// W9MockReportedAccounting holds synthetic/loopback reported usage and synthetic USD ledger.
type W9MockReportedAccounting struct {
	InputTokens                 int64   `json:"input_tokens"`
	OutputTokens                int64   `json:"output_tokens"`
	HeldUnknownInputTokens      int64   `json:"held_unknown_input_tokens"`
	HeldUnknownOutputTokens     int64   `json:"held_unknown_output_tokens"`
	PendingReservedInputTokens  int64   `json:"pending_reserved_input_tokens"`
	PendingReservedOutputTokens int64   `json:"pending_reserved_output_tokens"`
	CacheReadTokens             int64   `json:"cache_read_tokens"`
	CacheWriteTokens            int64   `json:"cache_write_tokens"`
	ThinkingTokens              int64   `json:"thinking_tokens,omitempty"`
	SyntheticOKResponses        int     `json:"synthetic_ok_responses"`
	SettledSyntheticUSD         float64 `json:"settled_synthetic_usd"`
	HeldUnknownSyntheticUSD     float64 `json:"held_unknown_synthetic_usd"`
	PendingReservedSyntheticUSD float64 `json:"pending_reserved_synthetic_usd"`
	UnknownSettlementCount      int     `json:"unknown_settlement_count"`
}

// W9ActualBilledAccounting represents real external provider billing.
// For isolated synthetic loopback runs, confirmed values MUST stay nil ("unknown").
type W9ActualBilledAccounting struct {
	ConfirmedBillableRequests *int64   `json:"confirmed_billable_requests"`
	ConfirmedUSD              *float64 `json:"confirmed_usd"`
	BillingBoundary           string   `json:"billing_boundary"`
}

// W9InterceptionRecord captures a pre-send refusal before any outbound packet is sent.
type W9InterceptionRecord struct {
	Dimension string `json:"dimension"`
	Protocol  string `json:"protocol"`
	Kind      string `json:"kind"`
	Step      int    `json:"step"`
	Reason    string `json:"reason"`
}

// W9AccountingSnapshot is an immutable, race-safe snapshot of separated counters
// and 3-column accounting (Estimated / MockReported / ActualBilled).
type W9AccountingSnapshot struct {
	LogicalSteps              int                      `json:"logical_steps"`
	SenderReservedHTTP        int                      `json:"sender_reserved_http"`
	ChatAttempts              int                      `json:"chat_attempts"`
	ResponsesAttempts         int                      `json:"responses_attempts"`
	GeminiAttempts            int                      `json:"gemini_attempts"`
	PiAttempts                int                      `json:"pi_attempts"`
	Failures                  int                      `json:"failures"`
	Retries                   int                      `json:"retries"`
	ProtocolFallbacks         int                      `json:"protocol_fallbacks"`
	Rollups                   int                      `json:"rollups"`
	ToolCalls                 int                      `json:"tool_calls"`
	SingleToolOutputMaxBytes  int                      `json:"single_tool_output_max_bytes"`
	CumulativeToolOutputBytes int                      `json:"cumulative_tool_output_bytes"`
	InterceptedBeforeSend     int                      `json:"intercepted_before_send"`
	Interceptions             []W9InterceptionRecord   `json:"interceptions,omitempty"`
	Estimated                 W9EstimatedAccounting    `json:"estimated"`
	MockReported              W9MockReportedAccounting `json:"mock_reported"`
	ActualBilled              W9ActualBilledAccounting `json:"actual_billed"`
}

// W9BatchBudget is the thread-safe batch-level atomic reservation coordinator shared
// across multiple questions or concurrent goroutines.
type W9BatchBudget struct {
	mu    sync.Mutex
	caps  W9BudgetCaps
	price W9SyntheticPriceTable
	bound *W9RequestUpperBound
	snap  W9AccountingSnapshot
}

// NewW9BatchBudget creates a new isolated batch budget guard.
func NewW9BatchBudget(caps W9BudgetCaps, price W9SyntheticPriceTable, bound *W9RequestUpperBound) *W9BatchBudget {
	var boundCopy *W9RequestUpperBound
	if bound != nil {
		c := *bound
		boundCopy = &c
	}
	return &W9BatchBudget{
		caps:  caps,
		price: price,
		bound: boundCopy,
		snap: W9AccountingSnapshot{
			Estimated: W9EstimatedAccounting{
				Method:           "ceil_utf8_bytes_div_3",
				IsCostUpperBound: false,
			},
			ActualBilled: W9ActualBilledAccounting{
				ConfirmedBillableRequests: nil,
				ConfirmedUSD:              nil,
				BillingBoundary:           "synthetic_loopback_zero_external_cost",
			},
		},
	}
}

// NewQuestion creates a per-question budget guard linked to this batch.
func (b *W9BatchBudget) NewQuestion(overrideCaps *W9BudgetCaps) *W9QuestionBudget {
	caps := b.caps
	if overrideCaps != nil {
		caps = *overrideCaps
	}
	return NewW9QuestionBudget(b, caps, b.price, b.bound)
}

// Snapshot returns a race-safe copy of the batch accounting state.
func (b *W9BatchBudget) Snapshot() W9AccountingSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.snap
	if len(b.snap.Interceptions) > 0 {
		out.Interceptions = append([]W9InterceptionRecord(nil), b.snap.Interceptions...)
	}
	return out
}

// W9QuestionBudget tracks per-question multi-dimensional caps and pre-send reservations.
type W9QuestionBudget struct {
	mu    sync.Mutex
	batch *W9BatchBudget
	caps  W9BudgetCaps
	price W9SyntheticPriceTable
	bound *W9RequestUpperBound
	snap  W9AccountingSnapshot

	// Optional cross-process batch meter (w9eval only).
	externalMu      sync.Mutex
	externalMeter   W9ExternalBatchMeter
	externalBatchID string
	externalTurnID  string

	// Pi-specific in-flight reservation tracking (matched with OnMeter / FinishPiTurn).
	piReservations []*W9Reservation
	piCurrentUsage []meter.Usage
	piTurnStarts   int
	toolOutputErr  error
}

// SetExternalBatchMeter binds this per-question guard to a trusted cross-process
// batch metering point. When set, every Reserve atomically reserves against the
// external meter BEFORE sending, and every Settle settles once against it.
func (q *W9QuestionBudget) SetExternalBatchMeter(m W9ExternalBatchMeter, batchID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.externalMeter = m
	q.externalBatchID = batchID
	q.mu.Unlock()
}

// SetTurnID associates this per-question budget guard with a logical turn identifier
// so cross-process reservations and host tool returns align per turn.
func (q *W9QuestionBudget) SetTurnID(turnID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.externalTurnID = turnID
	q.mu.Unlock()
}

// ExternalReservationID returns the cross-process reservation ID for this reservation, if any.
func (r *W9Reservation) ExternalReservationID() string {
	if r == nil {
		return ""
	}
	return r.externalID
}

func w9ForcedProtocol(ctx context.Context) string {
	q := w9BudgetGuardFromContext(ctx)
	if q == nil || q.bound == nil {
		return ""
	}
	return q.bound.FrozenProtocol
}

func w9EnforcedMaxOutputTokens(ctx context.Context, current int) int {
	q := w9BudgetGuardFromContext(ctx)
	if q == nil || q.bound == nil || !q.bound.EnforcePayloadBounds || q.bound.MaxOutputTokens <= 0 {
		return current
	}
	limit := int(q.bound.MaxOutputTokens)
	if current <= 0 || current > limit {
		return limit
	}
	return current
}

// NewW9QuestionBudget creates a per-question budget guard (batch may be nil).
func NewW9QuestionBudget(batch *W9BatchBudget, caps W9BudgetCaps, price W9SyntheticPriceTable, bound *W9RequestUpperBound) *W9QuestionBudget {
	var boundCopy *W9RequestUpperBound
	if bound != nil {
		c := *bound
		boundCopy = &c
	}
	return &W9QuestionBudget{
		batch: batch,
		caps:  caps,
		price: price,
		bound: boundCopy,
		snap: W9AccountingSnapshot{
			Estimated: W9EstimatedAccounting{
				Method:           "ceil_utf8_bytes_div_3",
				IsCostUpperBound: false,
			},
			ActualBilled: W9ActualBilledAccounting{
				ConfirmedBillableRequests: nil,
				ConfirmedUSD:              nil,
				BillingBoundary:           "synthetic_loopback_zero_external_cost",
			},
		},
	}
}

// Snapshot returns a race-safe copy of the question accounting state.
func (q *W9QuestionBudget) Snapshot() W9AccountingSnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.snap
	if len(q.snap.Interceptions) > 0 {
		out.Interceptions = append([]W9InterceptionRecord(nil), q.snap.Interceptions...)
	}
	return out
}

type w9BudgetGuardKey struct{}
type w9AttemptMetaKey struct{}

type w9AttemptMeta struct {
	step int
	kind w9AttemptKind
}

// WithW9BudgetGuard attaches a W9-5 pre-send budget guard to ctx.
// In normal production builds (!w9eval and non-test), this is a no-op.
func WithW9BudgetGuard(ctx context.Context, q *W9QuestionBudget) context.Context {
	if !w9BudgetEnabled || q == nil {
		return ctx
	}
	return context.WithValue(ctx, w9BudgetGuardKey{}, q)
}

func w9BudgetGuardFromContext(ctx context.Context) *W9QuestionBudget {
	if !w9BudgetEnabled || ctx == nil {
		return nil
	}
	q, _ := ctx.Value(w9BudgetGuardKey{}).(*W9QuestionBudget)
	return q
}

func w9WithAttemptMeta(ctx context.Context, step int, kind w9AttemptKind) context.Context {
	if !w9BudgetEnabled || w9BudgetGuardFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, w9AttemptMetaKey{}, w9AttemptMeta{step: step, kind: kind})
}

func w9AttemptMetaFromContext(ctx context.Context) w9AttemptMeta {
	if m, ok := ctx.Value(w9AttemptMetaKey{}).(w9AttemptMeta); ok {
		return m
	}
	return w9AttemptMeta{step: 0, kind: w9AttemptMain}
}

// W9SendRequest describes one outbound provider request right before sending.
type W9SendRequest struct {
	Protocol         string
	Model            string
	Kind             w9AttemptKind
	Step             int
	IsNewLogicalStep bool
	RawPayloadBytes  int
	DeclaredMaxOut   int
}

// W9SendOutcome describes the final result of an outbound provider request.
// Nil surcharge pointers mean the provider did not confirm that fee (unknown),
// whereas a pointer to 0 means the fee was explicitly confirmed as $0.
type W9SendOutcome struct {
	Err               error
	Usage             meter.Usage
	MediaSurchargeUSD *float64
	SurchargeUSD      *float64
}

// W9Reservation represents one atomically reserved outbound request slot.
type W9Reservation struct {
	q             *W9QuestionBudget
	protocol      string
	inUpper       int64
	outUpper      int64
	thinkUpper    int64
	costUpper     float64
	costBound     w9CostUpperBreakdown
	hasCost       bool
	settled       bool
	failed        bool
	externalID    string
	externalMeter W9ExternalBatchMeter
	externalBatch string
}

func (q *W9QuestionBudget) lockBoth() func() {
	if q.batch != nil {
		q.batch.mu.Lock()
	}
	q.mu.Lock()
	return func() {
		q.mu.Unlock()
		if q.batch != nil {
			q.batch.mu.Unlock()
		}
	}
}

func (q *W9QuestionBudget) recordInterceptionLocked(rec W9InterceptionRecord) {
	q.snap.InterceptedBeforeSend++
	q.snap.Interceptions = append(q.snap.Interceptions, rec)
	if q.batch != nil {
		q.batch.snap.InterceptedBeforeSend++
		q.batch.snap.Interceptions = append(q.batch.snap.Interceptions, rec)
	}
}

// Reserve atomically checks all multi-dimensional caps and synthetic cost bounds
// BEFORE an outbound packet is sent. If any check fails, zero counters are incremented
// except InterceptedBeforeSend and an error wrapping ErrW9BudgetExceeded is returned.
func (q *W9QuestionBudget) Reserve(ctx context.Context, req W9SendRequest) (*W9Reservation, error) {
	if q == nil {
		return nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		unlock := q.lockBoth()
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "context_cancelled",
			Protocol:  req.Protocol,
			Kind:      string(req.Kind),
			Step:      req.Step,
			Reason:    ctx.Err().Error(),
		})
		unlock()
		return nil, ctx.Err()
	}

	q.mu.Lock()
	extMeter := q.externalMeter
	extBatchID := q.externalBatchID
	extTurnID := q.externalTurnID
	q.mu.Unlock()
	if extMeter != nil {
		q.externalMu.Lock()
		defer q.externalMu.Unlock()
	}

	unlock := q.lockBoth()
	unlocked := false
	releaseBoth := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseBoth()

	if q.toolOutputErr != nil {
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "tool_output_cap_sticky",
			Protocol:  req.Protocol,
			Kind:      string(req.Kind),
			Step:      req.Step,
			Reason:    q.toolOutputErr.Error(),
		})
		return nil, q.toolOutputErr
	}

	// 0. Frozen payload/model/protocol/output-limit verification (when EnforcePayloadBounds is active).
	// Ensures the actual outgoing request provably fits within the frozen billing upper bound
	// BEFORE any packet leaves the client (UTF-8 byte length is a provable upper bound on
	// byte-level BPE input token count).
	if q.bound != nil && q.bound.EnforcePayloadBounds {
		if q.bound.MaxOutputTokens <= 0 || req.DeclaredMaxOut <= 0 || int64(req.DeclaredMaxOut) > q.bound.MaxOutputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "frozen_output_limit_violation",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("declared_max_out=%d frozen_max_out=%d", req.DeclaredMaxOut, q.bound.MaxOutputTokens),
			})
			return nil, fmt.Errorf("%w: %w: declared_max_out=%d exceeds or missing vs frozen_max_out=%d", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound, req.DeclaredMaxOut, q.bound.MaxOutputTokens)
		}
		if q.bound.MaxInputTokens <= 0 || req.RawPayloadBytes <= 0 || int64(req.RawPayloadBytes) > q.bound.MaxInputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "frozen_input_payload_bound_violation",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("raw_payload_bytes=%d frozen_max_input_tokens=%d", req.RawPayloadBytes, q.bound.MaxInputTokens),
			})
			return nil, fmt.Errorf("%w: %w: raw_payload_bytes=%d exceeds provable frozen_max_input_tokens=%d", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound, req.RawPayloadBytes, q.bound.MaxInputTokens)
		}
		if q.bound.FrozenModel != "" && req.Model != "" && req.Model != q.bound.FrozenModel {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "frozen_model_mismatch",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("model=%s frozen_model=%s", req.Model, q.bound.FrozenModel),
			})
			return nil, fmt.Errorf("%w: %w: model=%s frozen_model=%s", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound, req.Model, q.bound.FrozenModel)
		}
		if q.bound.FrozenProtocol != "" && req.Protocol != "pi" {
			wantProto := ""
			switch q.bound.FrozenProtocol {
			case "openai-completions":
				wantProto = "chat"
			case "openai-responses":
				wantProto = "responses"
			case "google-generative-ai":
				wantProto = "gemini"
			}
			if wantProto == "" || req.Protocol != wantProto {
				q.recordInterceptionLocked(W9InterceptionRecord{
					Dimension: "frozen_protocol_mismatch",
					Protocol:  req.Protocol,
					Kind:      string(req.Kind),
					Step:      req.Step,
					Reason:    fmt.Sprintf("protocol=%s frozen_protocol=%s", req.Protocol, q.bound.FrozenProtocol),
				})
				return nil, fmt.Errorf("%w: %w: protocol=%s frozen_protocol=%s", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound, req.Protocol, q.bound.FrozenProtocol)
			}
		}
	}

	// 1. Logical step cap (only for new logical steps, not same-step fallback/retry/rollup).
	if req.IsNewLogicalStep && q.caps.MaxLogicalSteps > 0 && q.snap.LogicalSteps+1 > q.caps.MaxLogicalSteps {
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "logical_steps",
			Protocol:  req.Protocol,
			Kind:      string(req.Kind),
			Step:      req.Step,
			Reason:    fmt.Sprintf("logical_steps=%d cap=%d", q.snap.LogicalSteps, q.caps.MaxLogicalSteps),
		})
		return nil, fmt.Errorf("%w: %w: logical_steps=%d cap=%d", ErrW9BudgetExceeded, ErrW9LogicalStepCapExceed, q.snap.LogicalSteps, q.caps.MaxLogicalSteps)
	}

	// 2. Per-question HTTP attempt cap.
	if q.caps.MaxQuestionHTTPAttempts > 0 && q.snap.SenderReservedHTTP+1 > q.caps.MaxQuestionHTTPAttempts {
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "question_http_attempts",
			Protocol:  req.Protocol,
			Kind:      string(req.Kind),
			Step:      req.Step,
			Reason:    fmt.Sprintf("question_http=%d cap=%d", q.snap.SenderReservedHTTP, q.caps.MaxQuestionHTTPAttempts),
		})
		return nil, fmt.Errorf("%w: %w: question_http=%d cap=%d", ErrW9BudgetExceeded, ErrW9HTTPCapExceed, q.snap.SenderReservedHTTP, q.caps.MaxQuestionHTTPAttempts)
	}

	// 3. Batch HTTP attempt cap.
	if q.batch != nil && q.batch.caps.MaxBatchHTTPAttempts > 0 && q.batch.snap.SenderReservedHTTP+1 > q.batch.caps.MaxBatchHTTPAttempts {
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "batch_http_attempts",
			Protocol:  req.Protocol,
			Kind:      string(req.Kind),
			Step:      req.Step,
			Reason:    fmt.Sprintf("batch_http=%d cap=%d", q.batch.snap.SenderReservedHTTP, q.batch.caps.MaxBatchHTTPAttempts),
		})
		return nil, fmt.Errorf("%w: %w: batch_http=%d cap=%d", ErrW9BudgetExceeded, ErrW9HTTPCapExceed, q.batch.snap.SenderReservedHTTP, q.batch.caps.MaxBatchHTTPAttempts)
	}

	// 4. Input / output token caps (checked against already-consumed + held-unknown + pending-reserved
	// tokens plus this request's verified bound / declared max_tokens).
	var resvIn, resvOut, resvThink int64
	if q.bound != nil && q.bound.MaxInputTokens > 0 {
		resvIn = q.bound.MaxInputTokens
	}
	if q.bound != nil && q.bound.MaxOutputTokens > 0 {
		resvOut = q.bound.MaxOutputTokens
	} else if req.DeclaredMaxOut > 0 {
		resvOut = int64(req.DeclaredMaxOut)
	}
	if (req.Protocol == "gemini" || (q.bound != nil && q.bound.FrozenProtocol == "google-generative-ai")) && q.bound != nil && q.bound.MaxThinkingTokens > 0 {
		resvThink = q.bound.MaxThinkingTokens
		resvOut += resvThink
	}
	if q.caps.MaxInputTokens > 0 {
		committedIn := q.snap.MockReported.InputTokens + q.snap.MockReported.HeldUnknownInputTokens + q.snap.MockReported.PendingReservedInputTokens
		projectedIn := committedIn + resvIn
		if projectedIn > q.caps.MaxInputTokens || committedIn >= q.caps.MaxInputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "input_tokens",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("projected_in=%d committed_in=%d reported_in=%d held_in=%d pending_in=%d cap=%d", projectedIn, committedIn, q.snap.MockReported.InputTokens, q.snap.MockReported.HeldUnknownInputTokens, q.snap.MockReported.PendingReservedInputTokens, q.caps.MaxInputTokens),
			})
			return nil, fmt.Errorf("%w: %w: input_tokens=%d cap=%d", ErrW9BudgetExceeded, ErrW9TokenCapExceed, projectedIn, q.caps.MaxInputTokens)
		}
	}
	if q.batch != nil && q.batch.caps.MaxInputTokens > 0 {
		committedIn := q.batch.snap.MockReported.InputTokens + q.batch.snap.MockReported.HeldUnknownInputTokens + q.batch.snap.MockReported.PendingReservedInputTokens
		projectedIn := committedIn + resvIn
		if projectedIn > q.batch.caps.MaxInputTokens || committedIn >= q.batch.caps.MaxInputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "batch_input_tokens",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("projected_in=%d committed_in=%d cap=%d", projectedIn, committedIn, q.batch.caps.MaxInputTokens),
			})
			return nil, fmt.Errorf("%w: %w: batch_input_tokens=%d cap=%d", ErrW9BudgetExceeded, ErrW9TokenCapExceed, projectedIn, q.batch.caps.MaxInputTokens)
		}
	}
	if q.caps.MaxOutputTokens > 0 {
		committedOut := q.snap.MockReported.OutputTokens + q.snap.MockReported.HeldUnknownOutputTokens + q.snap.MockReported.PendingReservedOutputTokens
		projectedOut := committedOut + resvOut
		if projectedOut > q.caps.MaxOutputTokens || committedOut >= q.caps.MaxOutputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "output_tokens",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("projected_out=%d committed_out=%d reported_out=%d held_out=%d pending_out=%d cap=%d", projectedOut, committedOut, q.snap.MockReported.OutputTokens, q.snap.MockReported.HeldUnknownOutputTokens, q.snap.MockReported.PendingReservedOutputTokens, q.caps.MaxOutputTokens),
			})
			return nil, fmt.Errorf("%w: %w: output_tokens=%d cap=%d", ErrW9BudgetExceeded, ErrW9TokenCapExceed, projectedOut, q.caps.MaxOutputTokens)
		}
	}
	if q.batch != nil && q.batch.caps.MaxOutputTokens > 0 {
		committedOut := q.batch.snap.MockReported.OutputTokens + q.batch.snap.MockReported.HeldUnknownOutputTokens + q.batch.snap.MockReported.PendingReservedOutputTokens
		projectedOut := committedOut + resvOut
		if projectedOut > q.batch.caps.MaxOutputTokens || committedOut >= q.batch.caps.MaxOutputTokens {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "batch_output_tokens",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    fmt.Sprintf("projected_out=%d committed_out=%d cap=%d", projectedOut, committedOut, q.batch.caps.MaxOutputTokens),
			})
			return nil, fmt.Errorf("%w: %w: batch_output_tokens=%d cap=%d", ErrW9BudgetExceeded, ErrW9TokenCapExceed, projectedOut, q.batch.caps.MaxOutputTokens)
		}
	}

	// 5. Synthetic/live cost upper-bound reservation (refuse if price/bound is unknown when cost control is active).
	needCostCheck := q.price.RequireCostBound || q.caps.MaxQuestionSyntheticUSD != nil ||
		(q.batch != nil && q.batch.caps.MaxBatchSyntheticUSD != nil) ||
		(extMeter != nil && q.caps.MaxBatchSyntheticUSD != nil)
	var costUpper float64
	var costBound w9CostUpperBreakdown
	if needCostCheck {
		if q.bound == nil {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "unknown_cost_bound",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    "missing verified per-request upper bound (heuristic estimate is not a cost bound)",
			})
			return nil, fmt.Errorf("%w: %w: missing verified per-request upper bound", ErrW9BudgetExceeded, ErrW9UnknownPriceOrBound)
		}
		var err error
		costBound, err = q.bound.costUpperBreakdown(q.price)
		if err != nil {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "unknown_price_or_bound",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    err.Error(),
			})
			return nil, err
		}
		costUpper = costBound.totalUSD
		const eps = 1e-12
		if q.caps.MaxQuestionSyntheticUSD != nil {
			qCommitted := q.snap.MockReported.SettledSyntheticUSD + q.snap.MockReported.HeldUnknownSyntheticUSD + q.snap.MockReported.PendingReservedSyntheticUSD
			if qCommitted+costUpper > *q.caps.MaxQuestionSyntheticUSD+eps {
				q.recordInterceptionLocked(W9InterceptionRecord{
					Dimension: "question_synthetic_usd",
					Protocol:  req.Protocol,
					Kind:      string(req.Kind),
					Step:      req.Step,
					Reason:    fmt.Sprintf("committed=%.6f reserve=%.6f cap=%.6f", qCommitted, costUpper, *q.caps.MaxQuestionSyntheticUSD),
				})
				return nil, fmt.Errorf("%w: %w: question_usd=%.6f+%.6f cap=%.6f", ErrW9BudgetExceeded, ErrW9CostCapExceed, qCommitted, costUpper, *q.caps.MaxQuestionSyntheticUSD)
			}
		}
		if q.batch != nil && q.batch.caps.MaxBatchSyntheticUSD != nil {
			bCommitted := q.batch.snap.MockReported.SettledSyntheticUSD + q.batch.snap.MockReported.HeldUnknownSyntheticUSD + q.batch.snap.MockReported.PendingReservedSyntheticUSD
			if bCommitted+costUpper > *q.batch.caps.MaxBatchSyntheticUSD+eps {
				q.recordInterceptionLocked(W9InterceptionRecord{
					Dimension: "batch_synthetic_usd",
					Protocol:  req.Protocol,
					Kind:      string(req.Kind),
					Step:      req.Step,
					Reason:    fmt.Sprintf("committed=%.6f reserve=%.6f cap=%.6f", bCommitted, costUpper, *q.batch.caps.MaxBatchSyntheticUSD),
				})
				return nil, fmt.Errorf("%w: %w: batch_usd=%.6f+%.6f cap=%.6f", ErrW9BudgetExceeded, ErrW9CostCapExceed, bCommitted, costUpper, *q.batch.caps.MaxBatchSyntheticUSD)
			}
		}
	}

	// 6. Cross-process batch meter atomic reservation (fail-closed if unreachable,
	// unknown batch, revoked, pricing mode mismatch, or cap exhausted).
	var extID string
	if extMeter != nil {
		pricingMode := q.price.PricingMode
		if pricingMode == "" {
			pricingMode = W9PricingModeSyntheticRehearsal
		}
		extReq := W9ExternalReserveRequest{
			BatchID:           extBatchID,
			TurnID:            extTurnID,
			PricingMode:       pricingMode,
			PriceVersion:      q.price.Version,
			Protocol:          req.Protocol,
			Model:             req.Model,
			Kind:              string(req.Kind),
			Step:              req.Step,
			IsNewLogicalStep:  req.IsNewLogicalStep,
			RawPayloadBytes:   req.RawPayloadBytes,
			DeclaredMaxOut:    req.DeclaredMaxOut,
			InUpperTokens:     resvIn,
			OutUpperTokens:    resvOut,
			CostUpperUSD:      costUpper,
			HasCost:           needCostCheck,
			MaxBatchHTTP:      q.caps.MaxBatchHTTPAttempts,
			MaxBatchUSD:       q.caps.MaxBatchSyntheticUSD,
			MaxBatchInTokens:  q.caps.MaxInputTokens,
			MaxBatchOutTokens: q.caps.MaxOutputTokens,
		}
		releaseBoth()
		id, err := extMeter.Reserve(ctx, extReq)
		unlock = q.lockBoth()
		unlocked = false
		if err != nil {
			q.recordInterceptionLocked(W9InterceptionRecord{
				Dimension: "external_batch_meter",
				Protocol:  req.Protocol,
				Kind:      string(req.Kind),
				Step:      req.Step,
				Reason:    err.Error(),
			})
			return nil, fmt.Errorf("%w: %w", ErrW9BudgetExceeded, err)
		}
		extID = id
	}

	// All checks passed: atomically commit reservation.
	heurTok := int64(contextbudget.TokensForBytes(req.RawPayloadBytes))
	applyReserve := func(s *W9AccountingSnapshot) {
		s.SenderReservedHTTP++
		if req.IsNewLogicalStep {
			s.LogicalSteps++
		}
		switch req.Protocol {
		case "chat":
			s.ChatAttempts++
		case "responses":
			s.ResponsesAttempts++
		case "gemini":
			s.GeminiAttempts++
		case "pi":
			s.PiAttempts++
		}
		switch req.Kind {
		case w9AttemptFallback:
			s.ProtocolFallbacks++
		case w9AttemptRetry:
			s.Retries++
		case w9AttemptRollup:
			s.Rollups++
		}
		s.Estimated.HeuristicInputTokens += heurTok
		s.MockReported.PendingReservedInputTokens += resvIn
		s.MockReported.PendingReservedOutputTokens += resvOut
		if needCostCheck {
			s.MockReported.PendingReservedSyntheticUSD += costUpper
		}
	}
	applyReserve(&q.snap)
	if q.batch != nil {
		applyReserve(&q.batch.snap)
	}

	return &W9Reservation{
		q:             q,
		protocol:      req.Protocol,
		inUpper:       resvIn,
		outUpper:      resvOut,
		thinkUpper:    resvThink,
		costUpper:     costUpper,
		costBound:     costBound,
		hasCost:       needCostCheck,
		externalID:    extID,
		externalMeter: extMeter,
		externalBatch: extBatchID,
	}, nil
}

// Settle finalizes a previously reserved outbound request.
// It is idempotent and NEVER rolls back SenderReservedHTTP or already-incurred usage.
// Each billing component (input, output, cache read, cache write, inline media surcharge,
// other surcharge) is reconciled item-by-item: confirmed items settle once into
// SettledSyntheticUSD, while unconfirmed/unknown items keep their reserved upper bound
// held in HeldUnknownSyntheticUSD (never refunded as free).
func (r *W9Reservation) Settle(outcome W9SendOutcome) {
	if r == nil || r.q == nil {
		return
	}
	q := r.q
	unlock := q.lockBoth()
	if r.settled {
		unlock()
		return
	}
	r.settled = true

	thinkingSeparate := r.protocol == "gemini"
	eu := extractKnownUsage(outcome.Usage)
	var costSettlement w9SyntheticCostSettlement
	if r.hasCost {
		costSettlement = computeSyntheticCost(q.price, r.costBound, eu, outcome, thinkingSeparate)
	}

	billableOutTok := eu.outTok
	heldOutTok := int64(0)
	if !eu.hasOutput {
		heldOutTok = r.outUpper
	} else if thinkingSeparate {
		if eu.hasThinking {
			billableOutTok += eu.thinkTok
		} else if r.thinkUpper > 0 {
			heldOutTok = r.thinkUpper
		}
	} else if !eu.hasThinking && r.thinkUpper > 0 {
		heldOutTok = r.thinkUpper
	}

	applySettle := func(s *W9AccountingSnapshot) {
		if outcome.Err != nil {
			s.Failures++
		} else {
			s.MockReported.SyntheticOKResponses++
		}
		s.MockReported.PendingReservedInputTokens -= r.inUpper
		if s.MockReported.PendingReservedInputTokens < 0 {
			s.MockReported.PendingReservedInputTokens = 0
		}
		s.MockReported.PendingReservedOutputTokens -= r.outUpper
		if s.MockReported.PendingReservedOutputTokens < 0 {
			s.MockReported.PendingReservedOutputTokens = 0
		}
		if eu.hasInput {
			s.MockReported.InputTokens += eu.inTok
		} else {
			s.MockReported.HeldUnknownInputTokens += r.inUpper
		}
		if eu.hasOutput {
			s.MockReported.OutputTokens += billableOutTok
		}
		if heldOutTok > 0 {
			s.MockReported.HeldUnknownOutputTokens += heldOutTok
		}
		if eu.hasRead && eu.readTok > 0 {
			s.MockReported.CacheReadTokens += eu.readTok
		}
		if eu.hasWrite && eu.writeTok > 0 {
			s.MockReported.CacheWriteTokens += eu.writeTok
		}
		if eu.hasThinking && eu.thinkTok > 0 {
			s.MockReported.ThinkingTokens += eu.thinkTok
		}
		if r.hasCost {
			s.MockReported.PendingReservedSyntheticUSD -= r.costUpper
			if s.MockReported.PendingReservedSyntheticUSD < 0 && s.MockReported.PendingReservedSyntheticUSD > -1e-12 {
				s.MockReported.PendingReservedSyntheticUSD = 0
			}
			if costSettlement.settledUSD > 0 {
				s.MockReported.SettledSyntheticUSD += costSettlement.settledUSD
			}
			if costSettlement.heldUSD > 0 {
				s.MockReported.HeldUnknownSyntheticUSD += costSettlement.heldUSD
			}
			if costSettlement.hasUnknown {
				s.MockReported.UnknownSettlementCount++
			}
		} else if !eu.complete {
			s.MockReported.UnknownSettlementCount++
		}
	}
	if outcome.Err != nil {
		r.failed = true
	}
	applySettle(&q.snap)
	if q.batch != nil {
		applySettle(&q.batch.snap)
	}
	extMeter := r.externalMeter
	extID := r.externalID
	extBatch := r.externalBatch
	unlock()

	if extMeter != nil && extID != "" {
		var heldIn int64
		if !eu.hasInput {
			heldIn = r.inUpper
		}
		_ = extMeter.Settle(W9ExternalSettleRequest{
			BatchID:          extBatch,
			ReservationID:    extID,
			Failed:           outcome.Err != nil,
			InputTokens:      eu.inTok,
			OutputTokens:     billableOutTok,
			HeldInputTokens:  heldIn,
			HeldOutputTokens: heldOutTok,
			CacheReadTokens:  eu.readTok,
			CacheWriteTokens: eu.writeTok,
			ThinkingTokens:   eu.thinkTok,
			HasInput:         eu.hasInput,
			HasOutput:        eu.hasOutput,
			HasCacheRead:     eu.hasRead,
			HasCacheWrite:    eu.hasWrite,
			HasThinking:      eu.hasThinking,
			SettledUSD:       costSettlement.settledUSD,
			HeldUSD:          costSettlement.heldUSD,
			HasCost:          r.hasCost,
			HasUnknown:       costSettlement.hasUnknown || !eu.complete,
		})
	}
}

// MarkFailed idempotently reclassifies an already-settled reservation as a failure
// when an asynchronous rollback/error signal arrives after MeterStageEnd.
func (r *W9Reservation) MarkFailed() {
	if r == nil || r.q == nil {
		return
	}
	q := r.q
	unlock := q.lockBoth()
	defer unlock()
	if !r.settled || r.failed {
		return
	}
	r.failed = true
	mark := func(s *W9AccountingSnapshot) {
		if s.MockReported.SyntheticOKResponses > 0 {
			s.MockReported.SyntheticOKResponses--
		}
		s.Failures++
	}
	mark(&q.snap)
	if q.batch != nil {
		mark(&q.batch.snap)
	}
}

type w9ExtractedUsage struct {
	inTok       int64
	outTok      int64
	readTok     int64
	writeTok    int64
	thinkTok    int64
	hasInput    bool
	hasOutput   bool
	hasRead     bool
	hasWrite    bool
	hasThinking bool
	complete    bool
}

func extractKnownUsage(u meter.Usage) w9ExtractedUsage {
	if u.Input == nil && u.Output == nil && u.Read == nil && u.Write == nil && u.Thinking == nil {
		return w9ExtractedUsage{}
	}
	var out w9ExtractedUsage
	if u.Input != nil && *u.Input >= 0 {
		out.inTok = *u.Input
		out.hasInput = true
	}
	if u.Output != nil && *u.Output >= 0 {
		out.outTok = *u.Output
		out.hasOutput = true
	}
	if u.Read != nil {
		out.readTok = *u.Read
		out.hasRead = true
	}
	if u.Write != nil {
		out.writeTok = *u.Write
		out.hasWrite = true
	}
	if u.Thinking != nil {
		out.thinkTok = *u.Thinking
		out.hasThinking = true
	}
	// All-zero envelope is not evidence that a request was free.
	if out.inTok == 0 && out.outTok == 0 && out.readTok == 0 && out.writeTok == 0 && out.thinkTok == 0 {
		return w9ExtractedUsage{}
	}
	out.complete = out.hasInput && out.hasOutput
	return out
}

type w9SyntheticCostSettlement struct {
	settledUSD float64
	heldUSD    float64
	hasUnknown bool
}

// computeSyntheticCost reconciles every billing item against the reserved upper-bound
// breakdown: known items settle once into settledUSD; any missing/unconfirmed or invalid
// item keeps its reserved upper bound in heldUSD (never treated as free).
func computeSyntheticCost(p W9SyntheticPriceTable, reserved w9CostUpperBreakdown, eu w9ExtractedUsage, outcome W9SendOutcome, thinkingSeparate bool) w9SyntheticCostSettlement {
	var res w9SyntheticCostSettlement

	// 1. Input + Cache Read tokens.
	if !eu.hasInput || !validNonNegFloat(p.InputPerMillionUSD) || !validNonNegFloat(p.CacheReadPerMillionUSD) {
		res.heldUSD += reserved.inputUSD
		res.hasUnknown = true
	} else {
		inRate := *p.InputPerMillionUSD
		readRate := *p.CacheReadPerMillionUSD
		if eu.hasRead {
			if eu.readTok < 0 || eu.readTok > eu.inTok {
				res.heldUSD += reserved.inputUSD
				res.hasUnknown = true
			} else {
				uncachedIn := eu.inTok - eu.readTok
				res.settledUSD += (float64(uncachedIn)/1e6)*inRate + (float64(eu.readTok)/1e6)*readRate
			}
		} else if readRate <= inRate {
			// Cache read is cheaper than or equal to uncached input, so charging all
			// reported input tokens at inRate is a provable upper bound.
			res.settledUSD += (float64(eu.inTok) / 1e6) * inRate
		} else {
			// Cache read costs more than uncached input and read count was omitted:
			// settle known base input cost and hold the worst-case cache-read premium.
			res.settledUSD += (float64(eu.inTok) / 1e6) * inRate
			if eu.inTok > 0 {
				res.heldUSD += (float64(eu.inTok) / 1e6) * (readRate - inRate)
				res.hasUnknown = true
			}
		}
	}

	// 2. Output + Thinking tokens.
	if !validNonNegFloat(p.OutputPerMillionUSD) || (p.ThinkingPerMillionUSD != nil && !validNonNegFloat(p.ThinkingPerMillionUSD)) {
		res.heldUSD += reserved.outputUSD + reserved.thinkingUSD
		res.hasUnknown = true
	} else {
		outRate := *p.OutputPerMillionUSD
		thinkRate := outRate
		if p.ThinkingPerMillionUSD != nil {
			thinkRate = *p.ThinkingPerMillionUSD
		}
		if thinkingSeparate {
			// Protocol reports candidate output and thinking tokens separately (e.g. Direct Gemini).
			if !eu.hasOutput {
				res.heldUSD += reserved.outputUSD
				res.hasUnknown = true
			} else {
				res.settledUSD += (float64(eu.outTok) / 1e6) * outRate
			}
			if eu.hasThinking {
				if eu.thinkTok < 0 {
					res.heldUSD += reserved.thinkingUSD
					res.hasUnknown = true
				} else if eu.thinkTok > 0 {
					res.settledUSD += (float64(eu.thinkTok) / 1e6) * thinkRate
				}
				// Explicit thinkTok == 0 settles as $0 (reserved thinkingUSD released).
			} else if reserved.thinkingUSD > 0 {
				// Omitted thoughtsTokenCount must never be treated as free when thinking was budgeted.
				res.heldUSD += reserved.thinkingUSD
				res.hasUnknown = true
			}
		} else {
			// Protocol includes thinking tokens inside Output (OpenAI Chat/Responses, Anthropic, Pi RPC).
			if !eu.hasOutput {
				res.heldUSD += reserved.outputUSD + reserved.thinkingUSD
				res.hasUnknown = true
			} else if eu.hasThinking {
				if eu.thinkTok < 0 || eu.thinkTok > eu.outTok {
					res.heldUSD += reserved.outputUSD + reserved.thinkingUSD
					res.hasUnknown = true
				} else {
					visibleOut := eu.outTok - eu.thinkTok
					res.settledUSD += (float64(visibleOut)/1e6)*outRate + (float64(eu.thinkTok)/1e6)*thinkRate
				}
			} else if thinkRate <= outRate {
				// Thinking is cheaper than or equal to visible output, so charging all
				// reported output tokens at outRate covers any thinking already included in outTok.
				res.settledUSD += (float64(eu.outTok) / 1e6) * outRate
				// If thinking was separately budgeted (e.g. Pi RPC under google-generative-ai)
				// and the breakdown is unavailable, conservatively hold reserved.thinkingUSD
				// instead of releasing it early.
				if reserved.thinkingUSD > 0 {
					res.heldUSD += reserved.thinkingUSD
					res.hasUnknown = true
				}
			} else {
				// Thinking costs more than visible output and breakdown was omitted/indistinguishable:
				// settle base output cost and hold worst-case thinking premium (plus any separately
				// budgeted thinking reserve, capped at the combined reserved output+thinking bound).
				settledOut := (float64(eu.outTok) / 1e6) * outRate
				res.settledUSD += settledOut
				extraHeld := 0.0
				if eu.outTok > 0 {
					extraHeld += (float64(eu.outTok) / 1e6) * (thinkRate - outRate)
				}
				if reserved.thinkingUSD > 0 {
					extraHeld += reserved.thinkingUSD
					maxHold := reserved.outputUSD + reserved.thinkingUSD - settledOut
					if maxHold < 0 {
						maxHold = 0
					}
					if extraHeld > maxHold {
						extraHeld = maxHold
					}
				}
				if extraHeld > 0 {
					res.heldUSD += extraHeld
					res.hasUnknown = true
				}
			}
		}
	}

	// 3. Cache Write tokens.
	if eu.hasWrite {
		if eu.writeTok < 0 {
			res.heldUSD += reserved.cacheWriteUSD
			res.hasUnknown = true
		} else if eu.writeTok > 0 {
			if validNonNegFloat(p.CacheWritePerMillionUSD) {
				res.settledUSD += (float64(eu.writeTok) / 1e6) * (*p.CacheWritePerMillionUSD)
			} else {
				res.heldUSD += reserved.cacheWriteUSD
				res.hasUnknown = true
			}
		}
		// Explicit writeTok == 0 settles as $0 (reserved cacheWriteUSD released).
	} else if reserved.cacheWriteUSD > 0 {
		res.heldUSD += reserved.cacheWriteUSD
		res.hasUnknown = true
	}

	// 4. Inline media surcharge.
	if outcome.MediaSurchargeUSD != nil {
		if validNonNegFloat(outcome.MediaSurchargeUSD) {
			res.settledUSD += *outcome.MediaSurchargeUSD
		} else {
			res.heldUSD += reserved.mediaUSD
			res.hasUnknown = true
		}
	} else if reserved.mediaUSD > 0 {
		res.heldUSD += reserved.mediaUSD
		res.hasUnknown = true
	}

	// 5. Other surcharges (SurchargeMaxUSD).
	if outcome.SurchargeUSD != nil {
		if validNonNegFloat(outcome.SurchargeUSD) {
			res.settledUSD += *outcome.SurchargeUSD
		} else {
			res.heldUSD += reserved.surchargeUSD
			res.hasUnknown = true
		}
	} else if reserved.surchargeUSD > 0 {
		res.heldUSD += reserved.surchargeUSD
		res.hasUnknown = true
	}

	if math.IsNaN(res.settledUSD) || math.IsInf(res.settledUSD, 0) || res.settledUSD < 0 ||
		math.IsNaN(res.heldUSD) || math.IsInf(res.heldUSD, 0) || res.heldUSD < 0 {
		return w9SyntheticCostSettlement{
			settledUSD: 0,
			heldUSD:    reserved.totalUSD,
			hasUnknown: true,
		}
	}
	return res
}

// RecordToolOutput enforces single-tool and cumulative tool output byte caps.
func (q *W9QuestionBudget) RecordToolOutput(toolName string, outputBytes int) error {
	if q == nil {
		return nil
	}
	if outputBytes < 0 {
		outputBytes = 0
	}
	unlock := q.lockBoth()
	defer unlock()

	record := func(s *W9AccountingSnapshot) {
		s.ToolCalls++
		if outputBytes > s.SingleToolOutputMaxBytes {
			s.SingleToolOutputMaxBytes = outputBytes
		}
		s.CumulativeToolOutputBytes += outputBytes
	}
	record(&q.snap)
	if q.batch != nil {
		record(&q.batch.snap)
	}

	if q.caps.MaxSingleToolOutputBytes > 0 && outputBytes > q.caps.MaxSingleToolOutputBytes {
		err := fmt.Errorf("%w: %w: tool=%s bytes=%d cap=%d", ErrW9BudgetExceeded, ErrW9ToolOutputCapExceed, toolName, outputBytes, q.caps.MaxSingleToolOutputBytes)
		q.toolOutputErr = err
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "single_tool_output_bytes",
			Protocol:  "tool",
			Kind:      toolName,
			Reason:    fmt.Sprintf("tool=%s bytes=%d cap=%d", toolName, outputBytes, q.caps.MaxSingleToolOutputBytes),
		})
		return err
	}
	if q.caps.MaxCumulativeToolOutputBytes > 0 && q.snap.CumulativeToolOutputBytes > q.caps.MaxCumulativeToolOutputBytes {
		err := fmt.Errorf("%w: %w: cumulative_bytes=%d cap=%d", ErrW9BudgetExceeded, ErrW9ToolOutputCapExceed, q.snap.CumulativeToolOutputBytes, q.caps.MaxCumulativeToolOutputBytes)
		q.toolOutputErr = err
		q.recordInterceptionLocked(W9InterceptionRecord{
			Dimension: "cumulative_tool_output_bytes",
			Protocol:  "tool",
			Kind:      toolName,
			Reason:    fmt.Sprintf("cumulative_bytes=%d cap=%d", q.snap.CumulativeToolOutputBytes, q.caps.MaxCumulativeToolOutputBytes),
		})
		return err
	}
	return nil
}

// ToolOutputErr returns any sticky tool-output cap error recorded during the turn.
func (q *W9QuestionBudget) ToolOutputErr() error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.toolOutputErr
}

// ReservePiSend is invoked by pirpc handleBudget before approving each bundled Pi provider request.
func (q *W9QuestionBudget) ReservePiSend(ctx context.Context, info pirpc.PreSendBudgetInfo) error {
	if q == nil {
		return nil
	}
	kind := w9AttemptMain
	isNewStep := true
	if info.SingleBatch {
		kind = w9AttemptRollup
		isNewStep = false
	} else if info.IsRetry {
		kind = w9AttemptRetry
		isNewStep = false
	} else {
		meta := w9AttemptMetaFromContext(ctx)
		if meta.kind == w9AttemptRetry && info.Attempt == 1 {
			kind = w9AttemptRetry
			isNewStep = false
		} else if meta.kind == w9AttemptRollup {
			kind = w9AttemptRollup
			isNewStep = false
		}
	}
	resv, err := q.Reserve(ctx, W9SendRequest{
		Protocol:         "pi",
		Kind:             kind,
		Step:             info.Attempt - 1,
		IsNewLogicalStep: isNewStep,
		RawPayloadBytes:  info.Bytes,
		DeclaredMaxOut:   info.Reply,
	})
	if err != nil {
		return err
	}
	q.mu.Lock()
	q.piReservations = append(q.piReservations, resv)
	q.piCurrentUsage = append(q.piCurrentUsage, meter.Usage{})
	q.mu.Unlock()
	return nil
}

// w9SanitizePiMeterUsage converts Pi adapter-defaulted zero cache counters to unknown (nil)
// before W9-5 budget settlement. Pi's AssistantMessage.usage wire format always populates
// numeric cacheRead=0 and cacheWrite=0 even when the upstream omits all cache fields,
// without carrying upstream field-presence provenance. Because adapter zero-fill cannot
// be distinguished from a provider-explicit zero, zero cacheRead/cacheWrite from Pi must
// be treated as unknown so Settle holds any applicable cache-write or cache-read-premium
// upper bound instead of treating it as free. Non-zero (>0) values are provably reported
// and preserved; negative values are preserved so Settle treats them as invalid/unknown.
func w9SanitizePiMeterUsage(u meter.Usage) meter.Usage {
	var out meter.Usage
	out.Merge(u)
	if out.Read != nil && *out.Read == 0 {
		out.Read = nil
	}
	if out.Write != nil && *out.Write == 0 {
		out.Write = nil
	}
	return out
}

// ObservePiMeter merges Pi meter usage updates into the corresponding Pi reservation
// and settles each request immediately upon MeterStageEnd so subsequent continuation
// requests see both consumed and pending-reserved usage before sending.
func (q *W9QuestionBudget) ObservePiMeter(stage string, u meter.Usage) {
	if q == nil {
		return
	}
	sanitized := w9SanitizePiMeterUsage(u)
	var toSettle *W9Reservation
	var finalUsage meter.Usage
	q.mu.Lock()
	if stage == pirpc.MeterStageStart {
		q.piTurnStarts++
	}
	idx := len(q.piCurrentUsage) - 1
	if idx >= 0 {
		if stage == pirpc.MeterStageEnd {
			// MeterStageEnd carries the authoritative normalized usage from streamMeter.finish;
			// overwrite instead of Merge so a normalized nil cannot be shadowed by an earlier
			// streaming placeholder 0 from MeterStageUpdate.
			q.piCurrentUsage[idx] = sanitized
			if idx < len(q.piReservations) {
				toSettle = q.piReservations[idx]
				finalUsage = sanitized
			}
		} else {
			q.piCurrentUsage[idx].Merge(sanitized)
		}
	}
	q.mu.Unlock()
	if toSettle != nil {
		toSettle.Settle(W9SendOutcome{Usage: finalUsage})
	}
}

// ObservePiFailure marks the latest Pi reservation as failed when Pi rolls back an assistant step.
func (q *W9QuestionBudget) ObservePiFailure() {
	if q == nil {
		return
	}
	q.mu.Lock()
	var last *W9Reservation
	if n := len(q.piReservations); n > 0 {
		last = q.piReservations[n-1]
	}
	q.mu.Unlock()
	if last != nil {
		last.MarkFailed()
	}
}

// FinishPiTurn settles any remaining unsettled Pi reservations accumulated during a Client.RunTurn call.
func (q *W9QuestionBudget) FinishPiTurn(ctx context.Context, runErr error) {
	if q == nil {
		return
	}
	q.mu.Lock()
	resvs := append([]*W9Reservation(nil), q.piReservations...)
	usages := append([]meter.Usage(nil), q.piCurrentUsage...)
	q.piReservations = nil
	q.piCurrentUsage = nil
	q.piTurnStarts = 0
	q.mu.Unlock()

	for i, resv := range resvs {
		var err error
		if i == len(resvs)-1 {
			if ctx != nil && ctx.Err() != nil {
				err = ctx.Err()
			} else if runErr != nil && !errors.Is(runErr, ErrW9BudgetExceeded) {
				err = runErr
			}
		}
		var u meter.Usage
		if i < len(usages) {
			u = w9SanitizePiMeterUsage(usages[i])
		}
		resv.Settle(W9SendOutcome{Err: err, Usage: u})
		if err != nil {
			resv.MarkFailed()
		}
	}
}

// w9ReserveBeforeSend is the surgical Direct HTTP pre-send hook invoked right before httpClient.Do.
func w9ReserveBeforeSend(ctx context.Context, protocol, model string, rawBody []byte, maxOut int) (*W9Reservation, error) {
	q := w9BudgetGuardFromContext(ctx)
	if q == nil {
		return nil, nil
	}
	meta := w9AttemptMetaFromContext(ctx)
	if _, isArchive := ctx.Value(archiveChargeKey{}).(store.CatchupCharge); isArchive {
		meta.kind = w9AttemptRollup
	}
	return q.Reserve(ctx, W9SendRequest{
		Protocol:         protocol,
		Model:            model,
		Kind:             meta.kind,
		Step:             meta.step,
		IsNewLogicalStep: meta.kind == w9AttemptMain,
		RawPayloadBytes:  len(rawBody),
		DeclaredMaxOut:   maxOut,
	})
}

func w9RecordToolOutput(ctx context.Context, toolName string, outputBytes int) error {
	q := w9BudgetGuardFromContext(ctx)
	if q == nil {
		return nil
	}
	return q.RecordToolOutput(toolName, outputBytes)
}

func (a *accounting) currentUsageSnapshot() meter.Usage {
	if a == nil {
		return meter.Usage{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == nil {
		return meter.Usage{}
	}
	return a.current.Usage
}
