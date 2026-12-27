package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// TestW9BudgetBundledPiContinuationBoundary runs an end-to-end bundled Pi turn
// when PI_TAVERN_PI_RUNTIME is provided, verifying that handleBudget + PreSendBudget
// intercepts continuation steps before sending to upstream without modifying
// production bridge permissions. Skips explicitly when bundled Pi is absent.
func TestW9BudgetBundledPiContinuationBoundary(t *testing.T) {
	runtimeDir := strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir))
	if runtimeDir == "" {
		t.Skip("bundled_pi_runtime_not_provided_in_sandbox: set PI_TAVERN_PI_RUNTIME to verify real bundled Pi pre-send continuation cap")
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 2 {
			fmt.Fprintf(w, "data: {\"id\":\"pi-%d\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"pi_tc_%d\",\"type\":\"function\",\"function\":{\"name\":\"card_lore\",\"arguments\":\"{\\\"query\\\":\\\"北境档案\\\"}\"}}]}}]}\n\n", n, n)
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"随包 Pi 续轮完成。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":20}}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	env, sid := setupW9BudgetEnv(t, srv.URL, func(cfg *store.AppSettings) {
		cfg.RuntimeMode = "pi_rpc"
		cfg.ContextWindow = 65536
	})
	turnsBefore, _ := env.st.ListTurns(context.Background(), sid)

	q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 2, MaxLogicalSteps: 2}, w9SyntheticPrices(), w9VerifiedBound(4000, 512))
	err := env.eng.RunTurn(WithW9BudgetGuard(context.Background(), q), sid, "", false, func(StreamEvent) {})
	if !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("bundled Pi cap=2 expected ErrW9BudgetExceeded before 3rd packet, got %v", err)
	}
	if hits.Load() != 2 || q.Snapshot().SenderReservedHTTP != 2 {
		t.Fatalf("bundled Pi sender/receiver mismatch: receiver=%d sender_reserved=%d", hits.Load(), q.Snapshot().SenderReservedHTTP)
	}
	turnsAfter, _ := env.st.ListTurns(context.Background(), sid)
	if len(turnsAfter) != len(turnsBefore) {
		t.Fatalf("bundled Pi cap breach must not commit partial turn")
	}
}
