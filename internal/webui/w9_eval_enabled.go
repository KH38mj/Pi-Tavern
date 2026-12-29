//go:build w9eval

package webui

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/agent"
)

const (
	envW9EvalToken       = "PI_TAVERN_W9_EVAL_TOKEN"
	envW9MeterURL        = "PI_TAVERN_W9_METER_URL"
	envW9MeterToken      = "PI_TAVERN_W9_METER_TOKEN"
	envW9PiAPI           = "PI_TAVERN_W9_PI_API"
	headerW9EvalToken    = "X-Pi-Tavern-W9-Eval-Token"
	headerW9EvalGroup    = "X-Pi-Tavern-W9-Eval-Group"
	headerW9EvalControls = "X-Pi-Tavern-W9-Eval-Controls"
	headerW9EvalBudget   = "X-Pi-Tavern-W9-Eval-Budget"
	headerW9EvalView     = "X-Pi-Tavern-W9-Eval-View"
	minW9EvalTokenLen    = 16
	maxW9EvalBatchIDLen  = 128
	maxW9EvalBatches     = 1024
)

var (
	w9PiAPIMu       sync.RWMutex
	w9PiAPIOverride string
)

func isSupportedW9EvalProtocol(proto string) bool {
	switch proto {
	case "openai-completions", "openai-responses", "google-generative-ai", "anthropic-messages":
		return true
	default:
		return false
	}
}

func w9OverridePiAPI(defaultAPI string) string {
	w9PiAPIMu.RLock()
	ov := w9PiAPIOverride
	w9PiAPIMu.RUnlock()
	if isSupportedW9EvalProtocol(ov) {
		return ov
	}
	return defaultAPI
}

type w9EvalViewSpec struct {
	Strict         bool     `json:"strict"`
	Present        []string `json:"present,omitempty"`
	AllowRetrieval bool     `json:"allow_retrieval,omitempty"`
}

type w9EvalBudgetSpec struct {
	BatchID string                      `json:"batch_id,omitempty"`
	TurnID  string                      `json:"turn_id,omitempty"`
	Caps    agent.W9BudgetCaps          `json:"caps"`
	Price   agent.W9SyntheticPriceTable `json:"price"`
	Bound   *agent.W9RequestUpperBound  `json:"bound,omitempty"`
}

type w9EvalBatchEntry struct {
	batch *agent.W9BatchBudget
	spec  w9EvalBudgetSpec
}

// w9EvalGate attaches per-turn RecallExperimentControls and optional W9-5
// pre-send budget guards ONLY in explicit `-tags w9eval` builds, ONLY when
// PI_TAVERN_W9_EVAL_TOKEN is configured at startup, and ONLY for loopback
// requests presenting the matching token.
//
// Batch-scoped budgets are keyed by explicit `batch_id` within this in-memory
// w9EvalGate instance (server/process lifetime, never persisted to disk). All
// authenticated loopback requests presenting the same `batch_id` share atomic
// pre-send reservation and settlement on the same *agent.W9BatchBudget; distinct
// `batch_id` values are strictly isolated.
//
// Unsetting the env var immediately prevents child processes (e.g. bundled Pi)
// from inheriting or reading the token.
type w9EvalGate struct {
	token       string
	mu          *sync.Mutex
	batches     map[string]*w9EvalBatchEntry
	extMeter    *agent.W9HTTPBatchMeterClient
	extMeterErr error
}

func newW9EvalGate() w9EvalGate {
	tok := strings.TrimSpace(os.Getenv(envW9EvalToken))
	if tok != "" {
		_ = os.Unsetenv(envW9EvalToken)
	}
	meterURL := strings.TrimSpace(os.Getenv(envW9MeterURL))
	if meterURL != "" {
		_ = os.Unsetenv(envW9MeterURL)
	}
	meterTok := strings.TrimSpace(os.Getenv(envW9MeterToken))
	if meterTok != "" {
		_ = os.Unsetenv(envW9MeterToken)
	}
	piAPI := strings.TrimSpace(os.Getenv(envW9PiAPI))
	if piAPI != "" {
		_ = os.Unsetenv(envW9PiAPI)
	}
	if isSupportedW9EvalProtocol(piAPI) {
		w9PiAPIMu.Lock()
		w9PiAPIOverride = piAPI
		w9PiAPIMu.Unlock()
	}
	if len(tok) < minW9EvalTokenLen {
		return w9EvalGate{}
	}
	gate := w9EvalGate{
		token:   tok,
		mu:      &sync.Mutex{},
		batches: make(map[string]*w9EvalBatchEntry),
	}
	if meterURL != "" || meterTok != "" {
		client, err := agent.NewW9HTTPBatchMeterClient(meterURL, meterTok)
		if err != nil {
			gate.extMeterErr = err
		} else {
			gate.extMeter = client
		}
	}
	return gate
}

func (g w9EvalGate) attachContext(ctx context.Context, r *http.Request) (context.Context, error) {
	if g.token == "" || r == nil {
		return ctx, nil
	}
	if !operatorLoopback(r.RemoteAddr) {
		return ctx, nil
	}
	toks := r.Header.Values(headerW9EvalToken)
	if len(toks) != 1 || subtle.ConstantTimeCompare([]byte(toks[0]), []byte(g.token)) != 1 {
		return ctx, nil
	}

	// Process recall experiment controls/group without ever returning early
	// before budget header parsing/enforcement.
	if rawCtrls := r.Header.Values(headerW9EvalControls); len(rawCtrls) > 0 {
		if len(rawCtrls) == 1 && strings.TrimSpace(rawCtrls[0]) != "" {
			var ctrl agent.RecallExperimentControls
			if err := json.Unmarshal([]byte(rawCtrls[0]), &ctrl); err == nil {
				// Never allow external JSON to inject callbacks, trusted turn
				// navigation binding, permissions, cues, or answers.
				ctrl.UseTurnNavigation = false
				ctrl.ShortCue = ""
				ctrl.NeutralNavigationOverride = ""
				ctrl.NeutralToolDescriptionFunc = nil
				ctrl.ShortCueProvider = nil
				ctx = agent.WithRecallExperimentControls(ctx, ctrl)
			}
		}
	} else if groups := r.Header.Values(headerW9EvalGroup); len(groups) == 1 {
		if ctrl, ok := agent.ControlsForW9NavigationGroup(agent.RecallExperimentGroup(groups[0])); ok {
			ctx = agent.WithRecallExperimentControls(ctx, ctrl)
		}
	}

	// Optional w9eval-only strict view header (strictly AllowRetrieval=false;
	// never opens tools restricted under strict view).
	if rawViews := r.Header.Values(headerW9EvalView); len(rawViews) > 0 {
		if len(rawViews) > 1 {
			return ctx, fmt.Errorf("w9_eval_view_invalid: duplicate %s header", headerW9EvalView)
		}
		var viewSpec w9EvalViewSpec
		dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(rawViews[0])))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&viewSpec); err != nil {
			return ctx, fmt.Errorf("w9_eval_view_invalid: %w", err)
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return ctx, fmt.Errorf("w9_eval_view_invalid: trailing data")
		}
		if viewSpec.AllowRetrieval {
			return ctx, fmt.Errorf("w9_eval_view_invalid: allow_retrieval cannot be enabled via eval header")
		}
		if viewSpec.Strict {
			ctx = agent.WithTurnView(ctx, agent.TurnView{
				Strict:         true,
				Present:        append([]string(nil), viewSpec.Present...),
				AllowRetrieval: false,
			})
		}
	}

	rawBudgets := r.Header.Values(headerW9EvalBudget)
	if len(rawBudgets) == 0 {
		if g.extMeter != nil || g.extMeterErr != nil {
			return ctx, fmt.Errorf("w9_eval_budget_invalid: %s header is required when cross-process meter is configured", headerW9EvalBudget)
		}
		return ctx, nil
	}
	if len(rawBudgets) > 1 {
		return ctx, fmt.Errorf("w9_eval_budget_invalid: duplicate %s header", headerW9EvalBudget)
	}
	spec, err := parseW9EvalBudgetSpec(rawBudgets[0])
	if err != nil {
		return ctx, err
	}

	q, err := g.acquireBudgetQuestion(spec)
	if err != nil {
		return ctx, err
	}
	if spec.TurnID != "" {
		q.SetTurnID(spec.TurnID)
	}
	ctx = agent.WithW9BudgetGuard(ctx, q)
	if g.extMeter != nil && spec.BatchID != "" {
		batchID := spec.BatchID
		turnID := spec.TurnID
		extMeter := g.extMeter
		ctx = agent.WithW9HostToolObserver(ctx, func(ev agent.W9HostToolReturnEvidence) {
			tid := turnID
			if tid == "" {
				tid = ev.TurnID
			}
			_ = extMeter.RecordToolReturn(agent.W9ExternalToolReturnRecord{
				BatchID:  batchID,
				TurnID:   tid,
				Step:     ev.Step,
				CallID:   ev.CallID,
				ToolName: ev.ToolName,
				Output:   ev.Output,
			})
		})
	}
	return ctx, nil
}

func parseW9EvalBudgetSpec(rawHeader string) (w9EvalBudgetSpec, error) {
	raw := strings.TrimSpace(rawHeader)
	if raw == "" {
		return w9EvalBudgetSpec{}, fmt.Errorf("w9_eval_budget_invalid: empty %s header", headerW9EvalBudget)
	}
	if !strings.HasPrefix(raw, "{") {
		return w9EvalBudgetSpec{}, fmt.Errorf("w9_eval_budget_invalid: budget header must be a JSON object")
	}
	if err := validateStrictW9BudgetJSON(raw); err != nil {
		return w9EvalBudgetSpec{}, err
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec w9EvalBudgetSpec
	if err := dec.Decode(&spec); err != nil {
		return w9EvalBudgetSpec{}, fmt.Errorf("w9_eval_budget_invalid: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return w9EvalBudgetSpec{}, fmt.Errorf("w9_eval_budget_invalid: trailing data after JSON object")
	}

	if err := validateW9EvalBudgetSpec(&spec); err != nil {
		return w9EvalBudgetSpec{}, err
	}
	return spec, nil
}

const maxW9EvalBudgetJSONDepth = 16

// validateStrictW9BudgetJSON validates the raw JSON token stream before struct
// binding. It rejects:
//   - duplicate keys at any nesting depth (including JSON escape-equivalent keys
//     such as "\u0063aps" and "caps", which json.Decoder.Token unescapes before
//     comparison),
//   - case-insensitive or Unicode case-fold aliases (such as "CAPS",
//     "Max_Question_Http_Attempts", or "cap\u017f") that encoding/json would
//     otherwise bind via strings.EqualFold,
//   - unknown fields and trailing tokens.
func validateStrictW9BudgetJSON(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("w9_eval_budget_invalid: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return fmt.Errorf("w9_eval_budget_invalid: budget header must be a JSON object")
	}
	if err := validateStrictJSONObject(dec, reflect.TypeOf(w9EvalBudgetSpec{}), 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("w9_eval_budget_invalid: trailing data after JSON object")
	}
	return nil
}

func strictStructJSONFields(typ reflect.Type) map[string]reflect.Type {
	if typ == nil {
		return nil
	}
	for typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return nil
	}
	fields := make(map[string]reflect.Type, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

func validateStrictJSONObject(dec *json.Decoder, typ reflect.Type, depth int) error {
	if depth > maxW9EvalBudgetJSONDepth {
		return fmt.Errorf("w9_eval_budget_invalid: JSON nesting depth exceeds %d", maxW9EvalBudgetJSONDepth)
	}
	allowed := strictStructJSONFields(typ)
	seenExact := make(map[string]struct{})
	seenKeys := make([]string, 0)

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("w9_eval_budget_invalid: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("w9_eval_budget_invalid: expected JSON object key string")
		}
		if _, dup := seenExact[key]; dup {
			return fmt.Errorf("w9_eval_budget_invalid: duplicate JSON key %q", key)
		}
		for _, prev := range seenKeys {
			if strings.EqualFold(prev, key) {
				return fmt.Errorf("w9_eval_budget_invalid: ambiguous duplicate JSON key %q conflicts with %q", key, prev)
			}
		}
		seenExact[key] = struct{}{}
		seenKeys = append(seenKeys, key)

		var fieldType reflect.Type
		if allowed != nil {
			ft, exists := allowed[key]
			if !exists {
				for canonical := range allowed {
					if strings.EqualFold(canonical, key) {
						return fmt.Errorf("w9_eval_budget_invalid: non-canonical JSON key %q (must match %q exactly)", key, canonical)
					}
				}
				return fmt.Errorf("w9_eval_budget_invalid: unknown JSON field %q", key)
			}
			fieldType = ft
		}

		valTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("w9_eval_budget_invalid: %w", err)
		}
		if err := validateStrictJSONValue(dec, valTok, fieldType, depth+1); err != nil {
			return err
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("w9_eval_budget_invalid: %w", err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return fmt.Errorf("w9_eval_budget_invalid: expected closing object delimiter")
	}
	return nil
}

func validateStrictJSONValue(dec *json.Decoder, tok json.Token, typ reflect.Type, depth int) error {
	if depth > maxW9EvalBudgetJSONDepth {
		return fmt.Errorf("w9_eval_budget_invalid: JSON nesting depth exceeds %d", maxW9EvalBudgetJSONDepth)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		return validateStrictJSONObject(dec, typ, depth)
	case '[':
		for dec.More() {
			elemTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("w9_eval_budget_invalid: %w", err)
			}
			if err := validateStrictJSONValue(dec, elemTok, nil, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("w9_eval_budget_invalid: %w", err)
		}
		if ed, ok := endTok.(json.Delim); !ok || ed != ']' {
			return fmt.Errorf("w9_eval_budget_invalid: expected closing array delimiter")
		}
		return nil
	default:
		return fmt.Errorf("w9_eval_budget_invalid: unexpected JSON delimiter %q", d)
	}
}

func validOptionalNonNegFloat(v *float64) bool {
	if v == nil {
		return true
	}
	return !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0
}

func validateW9EvalBudgetSpec(spec *w9EvalBudgetSpec) error {
	if spec.BatchID != "" {
		trimmed := strings.TrimSpace(spec.BatchID)
		if trimmed == "" || trimmed != spec.BatchID {
			return fmt.Errorf("w9_eval_budget_invalid: batch_id must not have leading/trailing whitespace or be blank")
		}
		if len(trimmed) > maxW9EvalBatchIDLen {
			return fmt.Errorf("w9_eval_budget_invalid: batch_id exceeds max length %d", maxW9EvalBatchIDLen)
		}
	}

	c := spec.Caps
	if c.MaxLogicalSteps < 0 ||
		c.MaxSingleToolOutputBytes < 0 ||
		c.MaxCumulativeToolOutputBytes < 0 ||
		c.MaxInputTokens < 0 ||
		c.MaxOutputTokens < 0 ||
		c.MaxQuestionHTTPAttempts < 0 ||
		c.MaxBatchHTTPAttempts < 0 {
		return fmt.Errorf("w9_eval_budget_invalid: cap values must be non-negative")
	}
	if !validOptionalNonNegFloat(c.MaxQuestionSyntheticUSD) || !validOptionalNonNegFloat(c.MaxBatchSyntheticUSD) {
		return fmt.Errorf("w9_eval_budget_invalid: USD cap values must be finite and non-negative")
	}

	p := spec.Price
	if p.PricingMode != "" &&
		p.PricingMode != agent.W9PricingModeSyntheticRehearsal &&
		p.PricingMode != agent.W9PricingModeLiveAuthorized {
		return fmt.Errorf("w9_eval_budget_invalid: unsupported pricing_mode %q", p.PricingMode)
	}
	if !validOptionalNonNegFloat(p.InputPerMillionUSD) ||
		!validOptionalNonNegFloat(p.OutputPerMillionUSD) ||
		!validOptionalNonNegFloat(p.CacheReadPerMillionUSD) ||
		!validOptionalNonNegFloat(p.CacheWritePerMillionUSD) ||
		!validOptionalNonNegFloat(p.ThinkingPerMillionUSD) ||
		!validOptionalNonNegFloat(p.SurchargeMaxUSD) {
		return fmt.Errorf("w9_eval_budget_invalid: price table values must be finite and non-negative")
	}

	if spec.Bound != nil {
		b := spec.Bound
		if b.MaxInputTokens < 0 || b.MaxOutputTokens < 0 || b.MaxPrefixTokens < 0 || b.MaxThinkingTokens < 0 {
			return fmt.Errorf("w9_eval_budget_invalid: bound token values must be non-negative")
		}
		if !validOptionalNonNegFloat(b.MediaSurcharge) {
			return fmt.Errorf("w9_eval_budget_invalid: bound media_surcharge_usd must be finite and non-negative")
		}
		if b.FrozenProtocol != "" && !isSupportedW9EvalProtocol(b.FrozenProtocol) {
			return fmt.Errorf("w9_eval_budget_invalid: unsupported bound frozen_protocol %q", b.FrozenProtocol)
		}
	}

	hasBatchCap := c.MaxBatchHTTPAttempts > 0 || c.MaxBatchSyntheticUSD != nil
	if hasBatchCap && spec.BatchID == "" {
		return fmt.Errorf("w9_eval_budget_invalid: batch_id is required when max_batch_http_attempts or max_batch_synthetic_usd is configured")
	}

	hasAnyConstraint := c.MaxLogicalSteps > 0 ||
		c.MaxSingleToolOutputBytes > 0 ||
		c.MaxCumulativeToolOutputBytes > 0 ||
		c.MaxInputTokens > 0 ||
		c.MaxOutputTokens > 0 ||
		c.MaxQuestionHTTPAttempts > 0 ||
		c.MaxBatchHTTPAttempts > 0 ||
		c.MaxQuestionSyntheticUSD != nil ||
		c.MaxBatchSyntheticUSD != nil ||
		p.RequireCostBound
	if !hasAnyConstraint {
		return fmt.Errorf("w9_eval_budget_invalid: budget header must configure at least one cap or require_cost_bound")
	}
	return nil
}

func (g w9EvalGate) acquireBudgetQuestion(spec w9EvalBudgetSpec) (*agent.W9QuestionBudget, error) {
	if g.extMeterErr != nil {
		return nil, fmt.Errorf("w9_eval_meter_invalid: %w", g.extMeterErr)
	}
	if g.extMeter != nil {
		if spec.BatchID == "" {
			return nil, fmt.Errorf("w9_eval_budget_invalid: batch_id is required when cross-process meter is configured")
		}
		q := agent.NewW9QuestionBudget(nil, spec.Caps, spec.Price, spec.Bound)
		q.SetExternalBatchMeter(g.extMeter, spec.BatchID)
		return q, nil
	}
	if spec.BatchID == "" {
		return agent.NewW9QuestionBudget(nil, spec.Caps, spec.Price, spec.Bound), nil
	}
	if g.mu == nil || g.batches == nil {
		return nil, fmt.Errorf("w9_eval_budget_invalid: batch registry not initialized")
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if entry, ok := g.batches[spec.BatchID]; ok {
		if !sameW9EvalBatchSpec(entry.spec, spec) {
			return nil, fmt.Errorf("w9_eval_budget_invalid: conflicting batch budget specification for batch_id %q", spec.BatchID)
		}
		capsCopy := spec.Caps
		return entry.batch.NewQuestion(&capsCopy), nil
	}

	if len(g.batches) >= maxW9EvalBatches {
		return nil, fmt.Errorf("w9_eval_budget_invalid: in-process batch budget limit (%d) reached", maxW9EvalBatches)
	}
	batch := agent.NewW9BatchBudget(spec.Caps, spec.Price, spec.Bound)
	g.batches[spec.BatchID] = &w9EvalBatchEntry{
		batch: batch,
		spec:  cloneW9EvalBudgetSpec(spec),
	}
	capsCopy := spec.Caps
	return batch.NewQuestion(&capsCopy), nil
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func equalFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneW9EvalBudgetSpec(s w9EvalBudgetSpec) w9EvalBudgetSpec {
	out := s
	out.Caps.MaxQuestionSyntheticUSD = cloneFloatPtr(s.Caps.MaxQuestionSyntheticUSD)
	out.Caps.MaxBatchSyntheticUSD = cloneFloatPtr(s.Caps.MaxBatchSyntheticUSD)
	out.Price.InputPerMillionUSD = cloneFloatPtr(s.Price.InputPerMillionUSD)
	out.Price.OutputPerMillionUSD = cloneFloatPtr(s.Price.OutputPerMillionUSD)
	out.Price.CacheReadPerMillionUSD = cloneFloatPtr(s.Price.CacheReadPerMillionUSD)
	out.Price.CacheWritePerMillionUSD = cloneFloatPtr(s.Price.CacheWritePerMillionUSD)
	out.Price.ThinkingPerMillionUSD = cloneFloatPtr(s.Price.ThinkingPerMillionUSD)
	out.Price.SurchargeMaxUSD = cloneFloatPtr(s.Price.SurchargeMaxUSD)
	if s.Bound != nil {
		b := *s.Bound
		b.MediaSurcharge = cloneFloatPtr(s.Bound.MediaSurcharge)
		out.Bound = &b
	}
	return out
}

func sameW9EvalBatchSpec(a, b w9EvalBudgetSpec) bool {
	if a.Caps.MaxBatchHTTPAttempts != b.Caps.MaxBatchHTTPAttempts ||
		!equalFloatPtr(a.Caps.MaxBatchSyntheticUSD, b.Caps.MaxBatchSyntheticUSD) ||
		a.Caps.MaxInputTokens != b.Caps.MaxInputTokens ||
		a.Caps.MaxOutputTokens != b.Caps.MaxOutputTokens {
		return false
	}
	if a.Price.Version != b.Price.Version ||
		a.Price.MeteringCoverage != b.Price.MeteringCoverage ||
		a.Price.RequireCostBound != b.Price.RequireCostBound ||
		!equalFloatPtr(a.Price.InputPerMillionUSD, b.Price.InputPerMillionUSD) ||
		!equalFloatPtr(a.Price.OutputPerMillionUSD, b.Price.OutputPerMillionUSD) ||
		!equalFloatPtr(a.Price.CacheReadPerMillionUSD, b.Price.CacheReadPerMillionUSD) ||
		!equalFloatPtr(a.Price.CacheWritePerMillionUSD, b.Price.CacheWritePerMillionUSD) ||
		!equalFloatPtr(a.Price.ThinkingPerMillionUSD, b.Price.ThinkingPerMillionUSD) ||
		!equalFloatPtr(a.Price.SurchargeMaxUSD, b.Price.SurchargeMaxUSD) {
		return false
	}
	if (a.Bound == nil) != (b.Bound == nil) {
		return false
	}
	if a.Bound != nil {
		if a.Bound.MaxInputTokens != b.Bound.MaxInputTokens ||
			a.Bound.MaxOutputTokens != b.Bound.MaxOutputTokens ||
			a.Bound.MaxPrefixTokens != b.Bound.MaxPrefixTokens ||
			a.Bound.MaxThinkingTokens != b.Bound.MaxThinkingTokens ||
			a.Bound.HasInlineMedia != b.Bound.HasInlineMedia ||
			a.Bound.EnforcePayloadBounds != b.Bound.EnforcePayloadBounds ||
			a.Bound.FrozenModel != b.Bound.FrozenModel ||
			a.Bound.FrozenProtocol != b.Bound.FrozenProtocol ||
			!equalFloatPtr(a.Bound.MediaSurcharge, b.Bound.MediaSurcharge) {
			return false
		}
	}
	return true
}
