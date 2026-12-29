package agent

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type archiveChargeKey struct{}

// Never infer that a failed transport did not send. Reserve only once the
// serialized request has passed its final local checks, before handing it off.
func (e *Engine) reserveArchive(ctx context.Context) error {
	c, ok := ctx.Value(archiveChargeKey{}).(store.CatchupCharge)
	if !ok {
		return nil
	}
	// Pi may have waited for an earlier run to finish before this gate.
	_, proto, scope := e.CatchupScope(ctx, c.SessionID)
	if scope == "" || scope != c.Scope || proto != c.Protocol || ctx.Err() != nil || e.store.ReserveCatchup(ctx, c) != nil {
		return store.ErrCatchupDenied
	}
	return nil
}

// Exactly one transport, no fallback, tool loop, redirects or protocol retry.
func (e *Engine) dispatchArchive(ctx context.Context, c store.CatchupCharge, sys, user string) (string, error) {
	cfg, err := e.store.GetSettings(ctx, true)
	if err != nil {
		return "", err
	}
	if _, sumErr := e.store.ResolveSummaryTarget(ctx); sumErr != nil {
		if errors.Is(sumErr, store.ErrSummaryRouteUnresolved) {
			return "", sumErr
		}
		rs, rErr := e.store.GetRoutesState(ctx)
		if rErr != nil {
			return "", rErr
		}
		if rs.ConfigVersion > 1 || len(rs.Routes) > 0 {
			return "", sumErr
		}
	}
	fresh, proto, scope := e.CatchupScope(ctx, c.SessionID)
	if scope == "" || scope != c.Scope || proto != c.Protocol || !store.SameBudgetScope(fresh, cfg) || fresh.ContextWindow != cfg.ContextWindow {
		return "", store.ErrCatchupDenied
	}
	usePi := proto == "pi"
	if usePi {
		if err := e.checkProjectionGate(ctx); err != nil {
			return "", err
		}
	}
	verifiedRoute, routeSnap, model, routeErr := e.resolveTurnOutboundRoute(ctx, &cfg, "", usePi, true)
	if routeErr != nil {
		return "", routeErr
	}
	if model == "" {
		return "", store.ErrCatchupDenied
	}
	if err := e.validateRuntimeOutboundURL(cfg.BaseURL, usePi); err != nil {
		return "", err
	}
	outboundGuard := newTurnOutboundGuard(e, routeSnap, model, !usePi)
	if err := outboundGuard.Verify(ctx, &cfg); err != nil {
		return "", err
	}
	ctx = withAccounting(ctx, e.store, c.SessionID, c.RunID, "rollup")
	ledger := account(ctx)
	ctx = context.WithValue(ctx, estimateKey{}, ledger.setEstimate)
	ctx = context.WithValue(ctx, archiveChargeKey{}, c)
	var raw string
	if usePi {
		var result pirpc.TurnResult
		result, err = e.piClient.RunTurn(ctx, pirpc.TurnRequest{ContextWindow: cfg.ContextWindow, Model: model, SingleBatchInput: c.Input, ProviderParams: &pirpc.ProviderParams{MaxTokens: &c.Output}, SystemPrompt: sys, UserMessage: user, OnEstimate: ledger.setEstimate, Callbacks: pirpc.StreamCallbacks{
			ReserveBatch: func() error {
				if err := outboundGuard.Verify(ctx, &cfg); err != nil {
					return err
				}
				return e.reserveArchive(ctx)
			},
			PreSendBudget: func(pirpc.PreSendBudgetInfo) error { return outboundGuard.Verify(ctx, &cfg) },
			OnMeter:       ledger.piEvent,
		}})
		ledger.piFinish(ctx, err)
		raw = result.FinalText
	} else {
		directAPI, apiErr := resolveDirectAPI(verifiedRoute, cfg)
		if apiErr != nil {
			return "", apiErr
		}
		cfg.Sampling = &card.PresetSampling{MaxTokens: &c.Output}
		cfg.EnableZhuyinCodec = false
		client := *e.httpClient
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		single := &Engine{httpClient: &client, store: e.store}
		single.allowLoopback.Store(e.allowLoopback.Load())
		send := single.streamOpenAIOnce
		if directAPI == "google-generative-ai" || proto == "gemini" {
			send = single.streamGeminiOnce
		} else if directAPI == "openai-responses" {
			send = single.streamOpenAIResponsesOnce
		}
		var out strings.Builder
		var calls []toolCall
		calls, _, _, err = send(ctx, cfg, model, []chatMsg{{Role: "system", Content: sys}, {Role: "user", Content: user}}, false, func(s string) {
			if out.Len() <= catchupMaxRawBytes {
				out.WriteString(s)
			}
		}, nil)
		if len(calls) > 0 {
			err = store.ErrCatchupDenied
		}
		raw = out.String()
	}
	if err != nil || ctx.Err() != nil || ledger.attempt != 1 {
		return "", errors.New("本批未正常完成，已停止且不会自动重发")
	}
	if textCost(raw) > c.Output {
		return "", errors.New("本批摘要超出输出限制")
	}
	return raw, nil
}
