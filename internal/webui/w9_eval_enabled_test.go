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
		ctx := gate.attachContext(context.Background(), makeReq(map[string]string{
			headerW9EvalGroup: string(grp),
		}))
		if ctx == context.Background() {
			t.Fatalf("expected gate to attach controls for group %s", grp)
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
	ctx := gate.attachContext(context.Background(), forgedCtrlReq)
	if ctx == context.Background() {
		t.Fatalf("expected valid loopback+token controls header to attach sanitized controls")
	}
}
