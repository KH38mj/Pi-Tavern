//go:build w9eval

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestW9UnifiedEvalControlsNavigationEvidenceAndBudgetGuard verifies that W9-3
// experiment controls, W9-4 turn navigation/D-cue & independent host tool
// return evidence, and W9-5 pre-send budget & tool-output guards work together
// cleanly in the same `-tags w9eval` run with 0 external requests and $0 cost.
func TestW9UnifiedEvalControlsNavigationEvidenceAndBudgetGuard(t *testing.T) {
	ctx := context.Background()
	clueMsg := "我把那枚在北境捡到的银色徽章放在桌上。"

	newTwoStepLoreServer := func(t *testing.T, hits *atomic.Int32, firstBody *string, mu *sync.Mutex) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			step := hits.Add(1)
			if step == 1 && firstBody != nil {
				mu.Lock()
				*firstBody = string(raw)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if step == 1 {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"u_lore_1","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"银色徽章\"}"}}]}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15,"total_tokens":115}}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
				return
			}
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"她认出了那枚来自北境的银色徽章。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":110,"completion_tokens":20,"total_tokens":130}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
	}

	t.Run("group_d_navigation_evidence_and_budget_pass", func(t *testing.T) {
		var hits atomic.Int32
		var bodyMu sync.Mutex
		var firstRaw string
		srv := newTwoStepLoreServer(t, &hits, &firstRaw, &bodyMu)
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		const sid = "w9_unified_group_d_pass"
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", clueMsg, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		beforeTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(before): %v", err)
		}

		ctrlD, ok := ControlsForW9NavigationGroup(RecallGroupD)
		if !ok {
			t.Fatalf("ControlsForW9NavigationGroup(D) failed")
		}
		var obsMu sync.Mutex
		var observed []W9HostToolReturnEvidence
		batch := NewW9BatchBudget(
			W9BudgetCaps{
				MaxQuestionHTTPAttempts: 2,
				MaxLogicalSteps:         2,
				MaxQuestionSyntheticUSD: w9FloatPtr(0.01),
			},
			w9SyntheticPrices(),
			w9VerifiedBound(120, 64),
		)
		q := batch.NewQuestion(nil)

		runCtx := WithRecallExperimentControls(ctx, ctrlD)
		runCtx = WithW9HostToolObserver(runCtx, func(ev W9HostToolReturnEvidence) {
			obsMu.Lock()
			observed = append(observed, ev)
			obsMu.Unlock()
		})
		runCtx = WithW9BudgetGuard(runCtx, q)

		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}

		// Verify W9-4 Group D navigation guide + D-cue present in packet 1.
		bodyMu.Lock()
		raw := firstRaw
		bodyMu.Unlock()
		parsed, ok := parseW9OpenAIPacket(raw)
		if !ok {
			t.Fatalf("failed to parse packet 1 JSON")
		}
		var sb strings.Builder
		for _, m := range parsed.Messages {
			sb.WriteString(m.Content)
			sb.WriteByte('\n')
		}
		if !strings.Contains(sb.String(), "<w9_navigation_guide>") || !strings.Contains(sb.String(), "<w9_visible_cue") {
			t.Fatalf("Group D packet 1 missing W9-4 navigation guide or visible cue")
		}

		// Verify W9-4 independent host tool observer captured exact call_id & output.
		obsMu.Lock()
		obsCopy := append([]W9HostToolReturnEvidence(nil), observed...)
		obsMu.Unlock()
		if len(obsCopy) != 1 || obsCopy[0].CallID != "u_lore_1" || obsCopy[0].ToolName != "card_lore" || strings.TrimSpace(obsCopy[0].Output) == "" {
			t.Fatalf("unexpected W9-4 host tool evidence: %+v", obsCopy)
		}

		// Verify W9-5 budget accounting matches exact 2 HTTP attempts, 1 tool call, settled USD > 0, and 1 committed turn.
		snap := q.Snapshot()
		if hits.Load() != 2 || snap.SenderReservedHTTP != 2 || snap.ToolCalls != 1 || snap.SingleToolOutputMaxBytes <= 0 {
			t.Fatalf("unexpected W9-5 accounting: hits=%d snap=%+v", hits.Load(), snap)
		}
		if snap.MockReported.SettledSyntheticUSD <= 0 || snap.MockReported.HeldUnknownSyntheticUSD != 0 || snap.MockReported.PendingReservedSyntheticUSD != 0 {
			t.Fatalf("unexpected synthetic USD ledger: %+v", snap.MockReported)
		}
		if snap.ActualBilled.ConfirmedUSD != nil || snap.ActualBilled.ConfirmedBillableRequests != nil {
			t.Fatalf("actual billed must remain nil in synthetic loopback: %+v", snap.ActualBilled)
		}
		afterTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(after): %v", err)
		}
		if len(afterTurns) != len(beforeTurns)+1 {
			t.Fatalf("expected 1 committed turn, before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})

	t.Run("group_d_navigation_evidence_preserved_when_budget_blocks_continuation", func(t *testing.T) {
		var hits atomic.Int32
		srv := newTwoStepLoreServer(t, &hits, nil, nil)
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		const sid = "w9_unified_group_d_http_cap"
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", clueMsg, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		beforeTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(before): %v", err)
		}

		ctrlD, _ := ControlsForW9NavigationGroup(RecallGroupD)
		var obsMu sync.Mutex
		var observed []W9HostToolReturnEvidence
		batch := NewW9BatchBudget(
			W9BudgetCaps{
				MaxQuestionHTTPAttempts: 1,
				MaxQuestionSyntheticUSD: w9FloatPtr(0.01),
			},
			w9SyntheticPrices(),
			w9VerifiedBound(120, 64),
		)
		q := batch.NewQuestion(nil)

		runCtx := WithRecallExperimentControls(ctx, ctrlD)
		runCtx = WithW9HostToolObserver(runCtx, func(ev W9HostToolReturnEvidence) {
			obsMu.Lock()
			observed = append(observed, ev)
			obsMu.Unlock()
		})
		runCtx = WithW9BudgetGuard(runCtx, q)

		err = env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9HTTPCapExceed) {
			t.Fatalf("expected ErrW9HTTPCapExceed before step 2, got: %v", err)
		}

		// Zero extra HTTP packets sent after cap refusal.
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 upstream HTTP hit, got %d", hits.Load())
		}
		// W9-4 independent host tool observer still captured Step 1 tool return.
		obsMu.Lock()
		obsCount := len(observed)
		obsMu.Unlock()
		if obsCount != 1 {
			t.Fatalf("expected W9-4 observer to record 1 host tool return before step 2 refusal, got %d", obsCount)
		}
		// 0 partial turn committed, and Step 1 incurred usage is preserved.
		afterTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(after): %v", err)
		}
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("budget refusal must not commit partial turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
		snap := q.Snapshot()
		if snap.SenderReservedHTTP != 1 || snap.InterceptedBeforeSend < 1 || snap.MockReported.SettledSyntheticUSD <= 0 {
			t.Fatalf("expected preserved step-1 usage and pre-send interception, got %+v", snap)
		}
	})

	t.Run("group_d_navigation_evidence_preserved_when_tool_output_cap_blocks_continuation", func(t *testing.T) {
		var hits atomic.Int32
		srv := newTwoStepLoreServer(t, &hits, nil, nil)
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		const sid = "w9_unified_group_d_tool_cap"
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", clueMsg, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		beforeTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(before): %v", err)
		}

		ctrlD, _ := ControlsForW9NavigationGroup(RecallGroupD)
		var obsMu sync.Mutex
		var observed []W9HostToolReturnEvidence
		batch := NewW9BatchBudget(
			W9BudgetCaps{
				MaxQuestionHTTPAttempts:  4,
				MaxSingleToolOutputBytes: 10,
			},
			w9SyntheticPrices(),
			w9VerifiedBound(120, 64),
		)
		q := batch.NewQuestion(nil)

		runCtx := WithRecallExperimentControls(ctx, ctrlD)
		runCtx = WithW9HostToolObserver(runCtx, func(ev W9HostToolReturnEvidence) {
			obsMu.Lock()
			observed = append(observed, ev)
			obsMu.Unlock()
		})
		runCtx = WithW9BudgetGuard(runCtx, q)

		err = env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {})
		if !errors.Is(err, ErrW9BudgetExceeded) || !errors.Is(err, ErrW9ToolOutputCapExceed) {
			t.Fatalf("expected ErrW9ToolOutputCapExceed, got: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("tool output cap must stop before continuation packet, got hits=%d", hits.Load())
		}
		obsMu.Lock()
		obsCount := len(observed)
		obsMu.Unlock()
		if obsCount != 1 {
			t.Fatalf("expected W9-4 observer to capture host tool return even when W9-5 tool output cap trips, got %d", obsCount)
		}
		afterTurns, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns(after): %v", err)
		}
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("tool output cap refusal must not commit partial turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})

	t.Run("group_a_w93_disable_retrieval_tools_with_w95_budget", func(t *testing.T) {
		var hits atomic.Int32
		var bodyMu sync.Mutex
		var firstRaw string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			hits.Add(1)
			bodyMu.Lock()
			firstRaw = string(raw)
			bodyMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"没有查档工具时直接回复。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":10,"total_tokens":90}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		const sid = "w9_unified_group_a_budget"
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", clueMsg, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}

		ctrlA, ok := ControlsForW9NavigationGroup(RecallGroupA)
		if !ok || !ctrlA.DisableRetrievalTools {
			t.Fatalf("ControlsForW9NavigationGroup(A) failed: ok=%v ctrl=%+v", ok, ctrlA)
		}
		batch := NewW9BatchBudget(
			W9BudgetCaps{
				MaxQuestionHTTPAttempts: 1,
				MaxQuestionSyntheticUSD: w9FloatPtr(0.01),
			},
			w9SyntheticPrices(),
			w9VerifiedBound(120, 64),
		)
		q := batch.NewQuestion(nil)
		runCtx := WithW9BudgetGuard(WithRecallExperimentControls(ctx, ctrlA), q)
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn(Group A): %v", err)
		}

		bodyMu.Lock()
		raw := firstRaw
		bodyMu.Unlock()
		if strings.Contains(raw, `"card_lore"`) || strings.Contains(raw, `"recall_history"`) {
			t.Fatalf("Group A must disable retrieval tools in outgoing request")
		}
		snap := q.Snapshot()
		if hits.Load() != 1 || snap.SenderReservedHTTP != 1 || snap.MockReported.SettledSyntheticUSD <= 0 {
			t.Fatalf("unexpected W9-5 accounting for Group A: hits=%d snap=%+v", hits.Load(), snap)
		}
	})
}
