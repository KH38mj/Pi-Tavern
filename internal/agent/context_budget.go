package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/gateway"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// Keep provider retries tied to the selected model, not a per-request override.
func scopeBudget(cfg *store.AppSettings, model string, pi bool) {
	if model == "" || model != resolveRequestedModel(*cfg, "", pi) {
		cfg.ContextWindow = 0
		cfg.ContextRetry = false
	}
}

// scopeBudgetForRoute preserves user context settings for the active route/model
// selection and enforces the resolved model's declared contextWindow as a hard upper bound.
func scopeBudgetForRoute(cfg *store.AppSettings, verified *store.VerifiedOutboundRoute, bareModel, resolvedModel string, pi bool, modelContextWindow int) {
	if verified == nil {
		scopeBudget(cfg, resolvedModel, pi)
	} else {
		isActiveTarget := strings.TrimSpace(verified.RouteID) == strings.TrimSpace(verified.ActiveRouteID) &&
			(strings.TrimSpace(bareModel) == "" || strings.TrimSpace(bareModel) == strings.TrimSpace(verified.ActiveModelID))
		if !isActiveTarget {
			cfg.ContextWindow = 0
			cfg.ContextRetry = false
		}
	}
	if modelContextWindow > 0 {
		if cfg.ContextWindow <= 0 || modelContextWindow < cfg.ContextWindow {
			cfg.ContextWindow = modelContextWindow
		}
	}
}

type estimateKey struct{}
type turnModelMaxOutputKey struct{}

func withTurnModelMaxOutput(ctx context.Context, maxOutput int) context.Context {
	if maxOutput <= 0 {
		return ctx
	}
	return context.WithValue(ctx, turnModelMaxOutputKey{}, maxOutput)
}

func turnModelMaxOutputFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	if v, ok := ctx.Value(turnModelMaxOutputKey{}).(int); ok && v > 0 {
		return v
	}
	return 0
}

// resolveDefaultReplyLimit constrains a non-explicit default output limit (derived
// from model capabilities) by the actual available context window for this request
// without masking genuinely over-window inputs.
func resolveDefaultReplyLimit(window, candidate, payloadBytes int, useTools bool) int {
	if candidate <= 0 {
		return 0
	}
	if window <= 0 {
		return candidate
	}
	out := candidate
	if out >= window {
		if q := window / 4; q > 0 {
			out = q
		}
	}
	est := contextbudget.Measure(window, payloadBytes, 0, useTools)
	available := window - est.Input - est.Tools - est.Margin
	minDefault := min(out, min(2048, window/4))
	if minDefault < 1 && window >= 4 {
		minDefault = 1
	}
	if out > available && available >= minDefault && available > 0 {
		out = available
	}
	return out
}

func checkPayload(ctx context.Context, cfg store.AppSettings, raw []byte, tools bool) error {
	return checkPayloadWithReply(ctx, cfg, raw, tools, 0)
}

func checkPayloadWithReply(ctx context.Context, cfg store.AppSettings, raw []byte, tools bool, replyOverride int) error {
	reply := 0
	if cfg.Sampling != nil && cfg.Sampling.MaxTokens != nil && *cfg.Sampling.MaxTokens > 0 {
		reply = *cfg.Sampling.MaxTokens
	} else if replyOverride > 0 {
		reply = replyOverride
	}
	r := contextbudget.Measure(cfg.ContextWindow, len(raw), reply, tools)
	if f, ok := ctx.Value(estimateKey{}).(func(contextbudget.Estimate)); ok {
		f(r)
	}
	if c, ok := ctx.Value(archiveChargeKey{}).(store.CatchupCharge); ok && (r.Input > c.Input || r.Input <= 0 || tools || reply <= 0 || reply != c.Output) {
		return contextbudget.ErrLocal
	}
	if r.Exceeded() {
		return contextbudget.ErrLocal
	}
	return nil
}

func explicitOverflow(status int, raw []byte) bool {
	if status != 400 && status != 413 && status != 422 {
		return false
	}
	var resp struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return false
	}
	return resp.Error.Code == "context_length_exceeded" || resp.Error.Type == "context_length_exceeded"
}

// Script results are JSON and cannot carry internal origin flags. Preserve
// ownership only if every host tail stayed at the same position unchanged.
// Otherwise use the rewritten messages themselves, never a stale Pi tail.
func retainBudgetTail(before, after []chatMsg) bool {
	for i, m := range before {
		if m.budgetTail && (i >= len(after) || after[i].Role != "system" || m.Content != after[i].Content || after[i].Name != "" || after[i].ToolCallID != "" || len(after[i].ToolCalls) != 0 || len(after[i].Images) != 0) {
			return false
		}
	}
	for i, m := range before {
		if m.budgetTail {
			after[i].budgetTail = true
		}
	}
	return true
}

// Only shrink the exact host-created tail. Provider scripts can re-order,
// duplicate or change arbitrary text: never guess the source from a substring.
type optionalTail struct {
	required, full, post, noFlash, noOptHooks string
	prefixes                                  []string
	encoded                                   bool
}

// Local probes discard optional declarative hooks first, then flashbacks, then
// the lowest-ranked memories. After a provider rejection there is only one paid
// attempt, so use the smallest safe tail directly. No parse of untrusted memory
// text is needed.
func (t *optionalTail) next(local bool) (string, string) {
	if local {
		if t.noOptHooks != "" {
			v := t.noOptHooks
			t.noOptHooks = ""
			return v, "本地预算不足，先移除可选声明式钩子上下文"
		}
		if t.noFlash != "" {
			v := t.noFlash
			t.noFlash = ""
			return v, "本地预算不足，先移除可选闪回，保留自动召回"
		}
		if n := len(t.prefixes); n > 0 {
			v := t.prefixes[n-1]
			t.prefixes = t.prefixes[:n-1]
			return v, fmt.Sprintf("本地预算不足，保留前 %d 条召回", n)
		}
		return t.required, "本地预算不足，移除剩余可选内容"
	}
	return t.required, "上游超窗，按授权移除可选闪回和自动召回后重试一次"
}

func (t optionalTail) shrink(msgs []chatMsg, target string) ([]chatMsg, string, bool) {
	if t.full == target || t.full == "" {
		return nil, "", false
	}
	encode := func(s string) string {
		if t.encoded {
			return gateway.EncodeNaturalText(s)
		}
		return s
	}
	at := -1
	for i, m := range msgs {
		if m.budgetTail && m.Role == "system" && m.Content == encode(t.full) {
			if at != -1 {
				return nil, "", false
			}
			at = i
		}
	}
	if at < 0 {
		return nil, "", false
	}
	out := append([]chatMsg(nil), msgs[:at]...)
	if target != "" {
		out = append(out, chatMsg{Role: "system", Content: encode(target), budgetTail: true})
	}
	out = append(out, msgs[at+1:]...)
	return out, strings.TrimSpace(target + t.post), true
}

func (e *Engine) canReduce(ctx context.Context, cfg store.AppSettings, err error, used bool) bool {
	if used || ctx.Err() != nil || checkTurnApproval(ctx) != nil {
		return false
	}
	if errors.Is(err, contextbudget.ErrLocal) {
		return true
	}
	if !cfg.ContextRetry || !errors.Is(err, contextbudget.ErrProvider) {
		return false
	}
	now, readErr := e.store.GetSettings(ctx, false)
	return readErr == nil && now.ContextRetry && store.SameBudgetScope(now, cfg) && now.ContextWindow == cfg.ContextWindow
}
