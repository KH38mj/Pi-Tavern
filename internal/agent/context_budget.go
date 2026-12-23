package agent

import (
	"context"
	"encoding/json"
	"errors"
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

type estimateKey struct{}

func checkPayload(ctx context.Context, cfg store.AppSettings, raw []byte, tools bool) error {
	reply := 0
	if cfg.Sampling != nil && cfg.Sampling.MaxTokens != nil {
		reply = *cfg.Sampling.MaxTokens
	}
	r := contextbudget.Measure(cfg.ContextWindow, len(raw), reply, tools)
	if f, ok := ctx.Value(estimateKey{}).(func(contextbudget.Estimate)); ok {
		f(r)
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

// Only shrink the exact host-created tail. Provider scripts can re-order,
// duplicate or change arbitrary text: never guess the source from a substring.
type optionalTail struct {
	required, full, post, noFlash string
	encoded                       bool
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
	return readErr == nil && now.ContextRetry && now.DefaultModel == cfg.DefaultModel && now.BaseURL == cfg.BaseURL && now.ProviderType == cfg.ProviderType && now.RuntimeMode == cfg.RuntimeMode && now.RuntimeSource == cfg.RuntimeSource && now.ModelsSource == cfg.ModelsSource && now.ContextWindow == cfg.ContextWindow
}
