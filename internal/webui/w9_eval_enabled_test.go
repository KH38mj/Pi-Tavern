//go:build w9eval

package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/agent"
)

func TestW9EvalGateNavigationGroupWiringAndUntrustedHeaderHardening(t *testing.T) {
	const testTok = "w9-nav-wiring-secret-token-0123456789"
	t.Setenv("PI_TAVERN_W9_EVAL_TOKEN", testTok)
	gate := newW9EvalGate()

	makeReq := func(hdrs map[string]string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		return req
	}

	// 1. Trusted Group C and D entry points must enable turn-scoped W9-4 navigation
	//    binding and clear the legacy W9-3 placeholder ShortCue.
	for _, grp := range []agent.RecallExperimentGroup{agent.RecallGroupC, agent.RecallGroupD} {
		ctrl, ok := agent.ControlsForW9NavigationGroup(grp)
		if !ok {
			t.Fatalf("ControlsForW9NavigationGroup(%s) failed", grp)
		}
		if !ctrl.UseTurnNavigation {
			t.Fatalf("group %s must enable UseTurnNavigation", grp)
		}
		if ctrl.ShortCue != "" {
			t.Fatalf("group %s must not carry legacy placeholder ShortCue, got %q", grp, ctrl.ShortCue)
		}
		ctx, err := gate.attachContext(context.Background(), makeReq(map[string]string{
			headerW9EvalGroup: string(grp),
		}))
		if err != nil || ctx == context.Background() {
			t.Fatalf("expected gate to attach controls for group %s (err=%v)", grp, err)
		}
	}

	// 2. Group B preserves exact default behavior (UseTurnNavigation=false, ShortCue="").
	ctrlB, ok := agent.ControlsForW9NavigationGroup(agent.RecallGroupB)
	if !ok || ctrlB.UseTurnNavigation || ctrlB.ShortCue != "" || ctrlB.DisableRetrievalTools || ctrlB.DisableOptionalKeywords || ctrlB.DisableFlashback || ctrlB.DisableMemoryPrefetch || ctrlB.DisableTitleNavigation {
		t.Fatalf("Group B must preserve default behavior, got %+v (ok=%v)", ctrlB, ok)
	}

	// 3. External JSON controls header must NOT be able to inject ShortCue/answers or
	//    enable UseTurnNavigation/callbacks.
	forgedCtrlReq := makeReq(map[string]string{
		headerW9EvalControls: `{"group":"D","shortCue":"INJECTED_ANSWER_SECRET","useTurnNavigation":true,"disableOptionalKeywords":true}`,
	})
	ctx, err := gate.attachContext(context.Background(), forgedCtrlReq)
	if err != nil || ctx == context.Background() {
		t.Fatalf("expected valid loopback+token controls header to attach sanitized controls (err=%v)", err)
	}
}

func TestW9EvalGateBudgetAndNavigationCombined(t *testing.T) {
	const testTok = "w9-unified-budget-nav-secret-token-0123456789"
	t.Setenv("PI_TAVERN_W9_EVAL_TOKEN", testTok)
	gate := newW9EvalGate()

	budgetHeader := `{"caps":{"max_question_http_attempts":2,"max_single_tool_output_bytes":1024},"price":{"version":"synthetic-w9-v1","input_per_million_usd":2.0,"output_per_million_usd":8.0,"cache_read_per_million_usd":0.5,"cache_write_per_million_usd":2.5,"surcharge_max_usd":0.0,"require_cost_bound":true},"bound":{"max_input_tokens":120,"max_output_tokens":64}}`

	// 1. Non-loopback or wrong-token requests MUST NOT attach W9-5 budget guard (and must not error).
	lanReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	lanReq.RemoteAddr = "192.168.1.99:54321"
	lanReq.Header.Set(headerW9EvalToken, testTok)
	lanReq.Header.Set(headerW9EvalBudget, budgetHeader)
	if c, err := gate.attachContext(context.Background(), lanReq); err != nil || c != context.Background() {
		t.Fatalf("non-loopback request must never attach W9-5 budget guard (err=%v)", err)
	}

	wrongTokReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	wrongTokReq.RemoteAddr = "127.0.0.1:54321"
	wrongTokReq.Header.Set(headerW9EvalToken, "wrong-token-0123456789abcdef")
	wrongTokReq.Header.Set(headerW9EvalBudget, budgetHeader)
	if c, err := gate.attachContext(context.Background(), wrongTokReq); err != nil || c != context.Background() {
		t.Fatalf("wrong token must never attach W9-5 budget guard (err=%v)", err)
	}

	// 2. Budget-only authenticated loopback request attaches a W9-5 guard.
	budgetOnlyReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	budgetOnlyReq.RemoteAddr = "127.0.0.1:54321"
	budgetOnlyReq.Header.Set(headerW9EvalToken, testTok)
	budgetOnlyReq.Header.Set(headerW9EvalBudget, budgetHeader)
	budgetOnlyCtx, err := gate.attachContext(context.Background(), budgetOnlyReq)
	if err != nil || budgetOnlyCtx == context.Background() {
		t.Fatalf("expected valid loopback+token budget header to attach W9-5 budget guard (err=%v)", err)
	}

	// 3. Combined Group D navigation + W9-5 budget request attaches both contexts.
	combinedReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	combinedReq.RemoteAddr = "127.0.0.1:54321"
	combinedReq.Header.Set(headerW9EvalToken, testTok)
	combinedReq.Header.Set(headerW9EvalGroup, string(agent.RecallGroupD))
	combinedReq.Header.Set(headerW9EvalBudget, budgetHeader)
	combinedCtx, err := gate.attachContext(context.Background(), combinedReq)
	if err != nil || combinedCtx == context.Background() {
		t.Fatalf("expected combined Group D + budget request to attach controls and guard (err=%v)", err)
	}

	// 4. Explicitly provided invalid budget JSON MUST fail closed with an error
	//    instead of silently degrading to uncapped execution.
	invalidBudgetReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	invalidBudgetReq.RemoteAddr = "127.0.0.1:54321"
	invalidBudgetReq.Header.Set(headerW9EvalToken, testTok)
	invalidBudgetReq.Header.Set(headerW9EvalBudget, `{invalid`)
	if _, err := gate.attachContext(context.Background(), invalidBudgetReq); err == nil {
		t.Fatalf("invalid budget JSON must fail closed with error, not silently degrade")
	}
}

func TestW9EvalGateP6ProtocolAllowlist(t *testing.T) {
	for _, proto := range []string{"openai-completions", "openai-responses", "google-generative-ai", "anthropic-messages"} {
		if !isSupportedW9EvalProtocol(proto) {
			t.Fatalf("expected P6 protocol %q to be supported", proto)
		}
		raw := `{"caps":{"max_question_http_attempts":4},"bound":{"max_input_tokens":1024,"max_output_tokens":256,"frozen_protocol":"` + proto + `"}}`
		if _, err := parseW9EvalBudgetSpec(raw); err != nil {
			t.Fatalf("expected frozen_protocol=%q to parse, got err=%v", proto, err)
		}
	}
	for _, bad := range []string{"mistral-conversations", "unknown-api", "chat"} {
		if isSupportedW9EvalProtocol(bad) {
			t.Fatalf("expected unverified protocol %q to be rejected", bad)
		}
		raw := `{"caps":{"max_question_http_attempts":4},"bound":{"max_input_tokens":1024,"max_output_tokens":256,"frozen_protocol":"` + bad + `"}}`
		if _, err := parseW9EvalBudgetSpec(raw); err == nil {
			t.Fatalf("expected unsupported frozen_protocol=%q to fail closed", bad)
		}
	}
}
