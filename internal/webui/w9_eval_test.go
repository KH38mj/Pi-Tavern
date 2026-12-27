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
	gotCtx := gateDisabled.attachContext(baseCtx, reqForged)
	if gotCtx != baseCtx {
		t.Fatalf("forged headers must not attach experiment controls when token is unset or !w9eval")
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
	if gate.attachContext(baseCtx, lanReq) != baseCtx {
		t.Fatalf("LAN (non-loopback) request must never activate w9eval controls")
	}

	wrongTokReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	wrongTokReq.RemoteAddr = "127.0.0.1:54321"
	wrongTokReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", "wrong-token-0123456789abcdef")
	wrongTokReq.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	if gate.attachContext(baseCtx, wrongTokReq) != baseCtx {
		t.Fatalf("wrong token must never activate w9eval controls")
	}

	// 3. Valid loopback + token request:
	//    - In !w9eval builds: still no-op (got == baseCtx) and env untouched.
	//    - In w9eval builds: attaches controls (got != baseCtx) and env was unset.
	validReq := httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"sessionId":"s1"}`))
	validReq.RemoteAddr = "127.0.0.1:54321"
	validReq.Header.Set("X-Pi-Tavern-W9-Eval-Token", testTok)
	validReq.Header.Set("X-Pi-Tavern-W9-Eval-Group", "A")
	validCtx := gate.attachContext(baseCtx, validReq)
	if os.Getenv("PI_TAVERN_W9_EVAL_TOKEN") == "" {
		// w9eval build unset the env var and should have attached controls.
		if validCtx == baseCtx {
			t.Fatalf("w9eval build failed to attach controls for valid loopback+token request")
		}
	} else {
		// !w9eval build must never attach controls.
		if validCtx != baseCtx {
			t.Fatalf("!w9eval build unexpectedly attached experiment controls")
		}
	}
}
