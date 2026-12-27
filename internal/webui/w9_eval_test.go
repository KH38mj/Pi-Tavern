package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestW9EvalGateForgedHeadersAndIsolation(t *testing.T) {
	// 1. When PI_TAVERN_W9_EVAL_TOKEN is unset, forged headers MUST NEVER activate controls
	// in either !w9eval or w9eval builds.
	t.Setenv("PI_TAVERN_W9_EVAL_TOKEN", "")
	gateDisabled := newW9EvalGate()
	reqForged := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1","w9EvalGroup":"A","experimentGroup":"C"}`))
	reqForged.RemoteAddr = "127.0.0.1:54321"
	reqForged.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	reqForged.Header.Set("X-Pi-Tavern-W9-Eval-Token", "forged-token-1234567890")
	reqForged.Header.Set("X-Pi-Tavern-W9-Eval-Controls", `{"disableRetrievalTools":true}`)

	baseCtx := context.Background()
	gotCtx, err := gateDisabled.attachContext(baseCtx, reqForged)
	if err != nil || gotCtx != baseCtx {
		t.Fatalf("forged headers must not attach experiment controls when token is unset or !w9eval (err=%v)", err)
	}

	// 2. When token is configured at startup:
	//    - Non-loopback remote address MUST be ignored.
	//    - Wrong token MUST be ignored.
	//    - Env var MUST be unset after gate initialization in w9eval builds.
	const testTok = "w9-unit-test-secret-token-0123456789"
	t.Setenv("PI_TAVERN_W9_EVAL_TOKEN", testTok)
	gate := newW9EvalGate()

	lanReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	lanReq.RemoteAddr = "192.168.1.42:54321"
	lanReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
	lanReq.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	if c, err := gate.attachContext(baseCtx, lanReq); err != nil || c != baseCtx {
		t.Fatalf("LAN (non-loopback) request must never activate w9eval controls (err=%v)", err)
	}

	wrongTokReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	wrongTokReq.RemoteAddr = "127.0.0.1:54321"
	wrongTokReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", "wrong-token-0123456789abcdef")
	wrongTokReq.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	if c, err := gate.attachContext(baseCtx, wrongTokReq); err != nil || c != baseCtx {
		t.Fatalf("wrong token must never activate w9eval controls (err=%v)", err)
	}

	// 3. Valid loopback + token request:
	//    - In !w9eval builds: still no-op (got == baseCtx) and env untouched.
	//    - In w9eval builds: attaches controls (got != baseCtx) and env was unset.
	validReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	validReq.RemoteAddr = "127.0.0.1:54321"
	validReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
	validReq.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	validCtx, err := gate.attachContext(baseCtx, validReq)
	if err != nil {
		t.Fatalf("valid loopback+token request returned unexpected error: %v", err)
	}
	if os.Getenv("PI_TAVERN_W9_EVAL_TOKEN") == "" {
		// w9eval build unset the env var and should have attached controls.
		if validCtx == baseCtx {
			t.Fatalf("w9eval build failed to attach controls for valid loopback+token request")
		}
		// Explicitly invalid budget header on authenticated loopback request must fail closed in w9eval builds.
		badBudgetReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
		badBudgetReq.RemoteAddr = "127.0.0.1:54321"
		badBudgetReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
		badBudgetReq.Header.Set("X-Pi-Tavern-W9-Eval-Budget", `{"caps":{"max_question_http_attempts":1},"price":{"input_per_million_usd":"unknown"}}`)
		if _, bErr := gate.attachContext(baseCtx, badBudgetReq); bErr == nil {
			t.Fatalf("w9eval build must reject explicitly invalid budget header")
		}
	} else {
		// !w9eval build must never attach controls or reject requests based on w9eval headers.
		if validCtx != baseCtx {
			t.Fatalf("!w9eval build unexpectedly attached experiment controls")
		}
		badBudgetReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
		badBudgetReq.RemoteAddr = "127.0.0.1:54321"
		badBudgetReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
		badBudgetReq.Header.Set("X-Pi-Tavern-W9-Eval-Budget", `{"caps":{"max_question_http_attempts":1},"price":{"input_per_million_usd":"unknown"}}`)
		if c, bErr := gate.attachContext(baseCtx, badBudgetReq); bErr != nil || c != baseCtx {
			t.Fatalf("!w9eval build must remain a no-op for budget headers (err=%v)", bErr)
		}
	}
}
