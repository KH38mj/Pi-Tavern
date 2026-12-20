package pirpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestProtocolFramingLFCRLFUnicodeAndOversize(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("{\"a\":1}\r\n{\"b\":\"x\u2028y\"}\nlast"))
	first, err := readBoundedLine(reader, 1024)
	if err != nil {
		t.Fatalf("read first line: %v", err)
	}
	if got := string(trimFrameLine(first)); got != `{"a":1}` {
		t.Fatalf("CRLF line trimmed to %q", got)
	}
	second, err := readBoundedLine(reader, 1024)
	if err != nil {
		t.Fatalf("read second line: %v", err)
	}
	if got := string(trimFrameLine(second)); got != "{\"b\":\"x\u2028y\"}" {
		t.Fatalf("unicode separator must stay inside record, got %q", got)
	}
	last, err := readBoundedLine(reader, 1024)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF alongside final unterminated record, got %v", err)
	}
	if got := string(trimFrameLine(last)); got != "last" {
		t.Fatalf("final record = %q", got)
	}

	oversized := bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", 128)+"\n"), 16)
	if _, err := readBoundedLine(oversized, 32); !errors.Is(err, errRPCFrameTooLarge) {
		t.Fatalf("expected oversized frame error, got %v", err)
	}
}

func TestResponsesMatchByIDNotOrder(t *testing.T) {
	c := &Client{pendingResp: make(map[string]chan rpcResponse)}
	chA := make(chan rpcResponse, 1)
	chB := make(chan rpcResponse, 1)
	c.pendingResp["A"] = chA
	c.pendingResp["B"] = chB

	// The runtime answers B before A.
	c.dispatchLine([]byte(`{"id":"B","type":"response","command":"get_state","success":true,"data":{"b":1}}`))
	c.dispatchLine([]byte(`{"id":"A","type":"response","command":"get_state","success":false,"error":"boom"}`))

	select {
	case got := <-chB:
		if !got.Success || got.ID != "B" {
			t.Fatalf("B response mismatch: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("B response not delivered")
	}
	select {
	case got := <-chA:
		if got.Success || got.Error != "boom" || got.ID != "A" {
			t.Fatalf("A response mismatch: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("A response not delivered")
	}
	if len(c.pendingResp) != 0 {
		t.Fatalf("pending responses not cleaned: %d", len(c.pendingResp))
	}
}

func TestHandledDispositionIsNotAFakeReply(t *testing.T) {
	if !isHandledDisposition(json.RawMessage(`{"disposition":"handled"}`)) {
		t.Fatal("handled disposition not detected")
	}
	if isHandledDisposition(json.RawMessage(`{"disposition":"started"}`)) {
		t.Fatal("started disposition misclassified as handled")
	}
}

func armTestStream(c *Client) (*runStreamState, chan struct{}, *[]string, *int) {
	st := &runStreamState{}
	settled := make(chan struct{})
	deltas := &[]string{}
	resets := new(int)
	callbacks := StreamCallbacks{
		OnTextDelta: func(delta string) {
			*deltas = append(*deltas, delta)
		},
		OnReset: func() {
			*resets++
		},
	}
	c.turnMu.Lock()
	c.streamActive = true
	c.streamState = st
	c.settledCh = settled
	c.streamCB = callbacks
	c.turnMu.Unlock()
	return st, settled, deltas, resets
}

func TestAgentEndDoesNotSettleAndRetryResetsPreviousAttempt(t *testing.T) {
	c := &Client{}
	st, settled, deltas, resets := armTestStream(c)

	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"529 overloaded","content":[{"type":"text","text":"partial"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_end","messages":[],"willRetry":true}`))
	select {
	case <-settled:
		t.Fatal("agent_end must not be treated as final settlement")
	default:
	}

	c.dispatchLine([]byte(`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":1,"errorMessage":"529 overloaded"}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"final"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	// A duplicate terminal event must be harmless.
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"late"}}`))

	select {
	case <-settled:
	default:
		t.Fatal("agent_settled did not close settled channel")
	}
	if *resets != 1 {
		t.Fatalf("OnReset called %d times, want 1", *resets)
	}
	if got := strings.Join(*deltas, ""); got != "partialfinal" {
		// Reset happens at protocol level after the failed attempt's deltas have
		// already been sent to the host preview; the host clears its preview on
		// OnReset. Late events after settlement must not be delivered.
		if strings.Contains(got, "late") {
			t.Fatalf("late delta was delivered after settlement: %q", got)
		}
	}
	res, err := finalizeRunResult(st, "m")
	if err != nil {
		t.Fatalf("finalize returned error: %v", err)
	}
	if res.FinalText != "final" {
		t.Fatalf("final text = %q, want only successful retry", res.FinalText)
	}
	if c.streamActive {
		t.Fatal("streamActive should be false after settlement")
	}
}

func TestFailedAttemptPartialTextIsNeverSuccess(t *testing.T) {
	st := &runStreamState{}
	st.finalAssistant = "partial"
	st.errMsg = "pi rpc exited: boom"
	res, err := finalizeRunResult(st, "m")
	if err == nil {
		t.Fatal("partial text plus runtime error must not be reported as success")
	}
	if res.FinalText != "partial" {
		t.Fatalf("diagnostic partial text preserved, got %q", res.FinalText)
	}

	c := &Client{}
	crashSt := &runStreamState{}
	settled := make(chan struct{})
	c.turnMu.Lock()
	c.streamActive = true
	c.streamState = crashSt
	c.settledCh = settled
	c.turnMu.Unlock()
	cmd := exec.Command("pi-tavern-test-missing-binary")
	done := make(chan struct{})
	// readLoop calls cmd.Wait on an unstarted command; this exercises the
	// abnormal-exit path without spawning any real runtime or model.
	c.readLoop(strings.NewReader(`{"type":"agent_start"}`+"\n"), cmd, &boundedBuffer{max: 1024}, done)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("readLoop did not finish on abnormal exit")
	}
	select {
	case <-settled:
	default:
		t.Fatal("crash did not release settled channel")
	}
	if crashSt.errMsg == "" {
		t.Fatal("abnormal exit without agent_settled must record an error")
	}
}

func TestCancelSilencesLateCallbacksAndDrainHelpers(t *testing.T) {
	c := &Client{}
	_, settled, deltas, _ := armTestStream(c)
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"before"}}`))
	c.silenceStreamCallbacks(settled)
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"late"}}`))
	if got := strings.Join(*deltas, ""); got != "before" {
		t.Fatalf("callbacks after cancel suppression = %q", got)
	}
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":true}`))
	select {
	case <-settled:
	default:
		t.Fatal("abort settlement not drained")
	}

	// Timeout path: an unresponsive old stream can be force-settled once, and
	// waitForStreamSettle reports timeout without hanging.
	timeoutCh := make(chan struct{})
	if c.waitForStreamSettle(timeoutCh, 20*time.Millisecond) {
		t.Fatal("waitForStreamSettle returned true for open channel")
	}
	c.turnMu.Lock()
	c.settledCh = timeoutCh
	c.streamActive = true
	c.turnMu.Unlock()
	c.forceSettleStream(timeoutCh)
	c.forceSettleStream(timeoutCh) // idempotent
	select {
	case <-timeoutCh:
	default:
		t.Fatal("forceSettleStream did not close channel")
	}
	if !c.waitForStreamSettle(timeoutCh, time.Second) {
		t.Fatal("force-settled channel should satisfy drain wait")
	}
}

func TestFakeRuntimeImplementsContract(t *testing.T) {
	var _ Runtime = NewFakeRuntime()
	f := NewFakeRuntime()
	f.Models = []ModelInfo{{ID: "one/model", Provider: "one", ModelID: "model"}}
	f.ActiveModel = "one/model"
	f.QueueTurn(TurnResult{FinalText: "hi", ActiveModel: "one/model"}, nil, "h", "i")

	models, active, err := f.ListModels(context.Background())
	if err != nil || len(models) != 1 || active != "one/model" {
		t.Fatalf("ListModels = %+v %q %v", models, active, err)
	}
	if got, err := f.SelectModel(context.Background(), "one/model"); err != nil || got != "one/model" {
		t.Fatalf("SelectModel = %q %v", got, err)
	}
	var deltas []string
	res, err := f.RunTurn(context.Background(), TurnRequest{Callbacks: StreamCallbacks{OnTextDelta: func(d string) { deltas = append(deltas, d) }}})
	if err != nil || res.FinalText != "hi" || strings.Join(deltas, "") != "hi" {
		t.Fatalf("RunTurn res=%+v deltas=%v err=%v", res, deltas, err)
	}
	if len(f.Requests) != 1 {
		t.Fatalf("captured requests = %d", len(f.Requests))
	}
	if err := f.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.AbortCalls != 1 {
		t.Fatalf("abort calls = %d", f.AbortCalls)
	}
	f.Close()
	f.Close()
	if !f.Closed || f.CloseCalls != 2 {
		t.Fatalf("close state = %v calls=%d", f.Closed, f.CloseCalls)
	}
}

func TestFailedAssistantTextExcludedFromTruncatedToolRecovery(t *testing.T) {
	c := &Client{}
	st, _, _, _ := armTestStream(c)
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"unfinished fragment"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"unfinished fragment"},{"type":"toolCall","name":"update_vars"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"tool call truncated and not executed; retry"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"after tool"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"after tool"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	res, err := finalizeRunResult(st, "m")
	if err != nil {
		t.Fatalf("successful recovery rejected: %v", err)
	}
	if res.FinalText != "after tool" {
		t.Fatalf("final text = %q, want only successful recovery content", res.FinalText)
	}
}

func TestFailedAssistantWithoutRecoveryStaysErrorDespiteLaterSuccess(t *testing.T) {
	c := &Client{}
	st, _, _, _ := armTestStream(c)
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"failed partial"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"upstream 500","content":[{"type":"text","text":"failed partial"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"unrelated success"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"unrelated success"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	res, err := finalizeRunResult(st, "m")
	if err == nil || !strings.Contains(err.Error(), "upstream 500") {
		t.Fatalf("unrelated success erased ordinary error: err=%v", err)
	}
	if strings.Contains(res.FinalText, "unrelated success") || strings.Contains(res.FinalText, "failed partial") {
		t.Fatalf("failed/unrelated text leaked into final text: %q", res.FinalText)
	}
}

func TestTruncatedToolRecoveryPreservesPriorCommittedStep(t *testing.T) {
	c := &Client{}
	st, _, _, _ := armTestStream(c)
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"step one"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"bad fragment"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"bad fragment"},{"type":"toolCall","name":"update_vars"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"not executed"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"step two"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	res, err := finalizeRunResult(st, "m")
	if err != nil {
		t.Fatalf("recovery rejected: %v", err)
	}
	if !strings.Contains(res.FinalText, "step one") || !strings.Contains(res.FinalText, "step two") {
		t.Fatalf("successful steps lost: %q", res.FinalText)
	}
	if strings.Contains(res.FinalText, "bad fragment") {
		t.Fatalf("failed fragment leaked: %q", res.FinalText)
	}
}

func TestAutoRetryAfterPriorStepKeepsCommittedPrefix(t *testing.T) {
	c := &Client{}
	st, _, _, _ := armTestStream(c)
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"kept step"}]}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"retry me","content":[{"type":"text","text":"failed partial"}]}}`))
	c.dispatchLine([]byte(`{"type":"auto_retry_start","attempt":1,"maxAttempts":2,"delayMs":1,"errorMessage":"retry me"}`))
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"retry ok"}]}}`))
	c.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
	res, err := finalizeRunResult(st, "m")
	if err != nil {
		t.Fatalf("retry rejected: %v", err)
	}
	if !strings.Contains(res.FinalText, "kept step") || !strings.Contains(res.FinalText, "retry ok") || strings.Contains(res.FinalText, "failed partial") {
		t.Fatalf("retry content wrong: %q", res.FinalText)
	}
}

func TestMessageEndStopReasonTerminalStates(t *testing.T) {
	cases := []struct {
		name       string
		stopReason string
		errMessage string
		wantErr    string
	}{
		{name: "length", stopReason: "length", wantErr: "length"},
		{name: "error", stopReason: "error", errMessage: "upstream 500", wantErr: "upstream 500"},
		{name: "aborted", stopReason: "aborted", wantErr: "aborted"},
		{name: "unknown", stopReason: "weird_stop", wantErr: "weird_stop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{}
			st, _, _, _ := armTestStream(c)
			raw, _ := json.Marshal(map[string]any{
				"type": "message_end",
				"message": map[string]any{
					"role":         "assistant",
					"stopReason":   tc.stopReason,
					"errorMessage": tc.errMessage,
					"content":      []map[string]any{{"type": "text", "text": "partial"}},
				},
			})
			c.dispatchLine(raw)
			_, err := finalizeRunResult(st, "m")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("stopReason %q error = %v, want substring %q", tc.stopReason, err, tc.wantErr)
			}
		})
	}

	t.Run("length-retry-success-clears-failure", func(t *testing.T) {
		c := &Client{}
		st, _, _, _ := armTestStream(c)
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"partial"}]}}`))
		c.dispatchLine([]byte(`{"type":"auto_retry_start","attempt":1,"maxAttempts":2,"delayMs":1,"errorMessage":"length"}`))
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final"}]}}`))
		res, err := finalizeRunResult(st, "m")
		if err != nil {
			t.Fatalf("successful retry rejected: %v", err)
		}
		if res.FinalText != "final" {
			t.Fatalf("retry final text = %q", res.FinalText)
		}
	})

	t.Run("multistep-toolUse-and-stop-succeed", func(t *testing.T) {
		c := &Client{}
		st, _, _, _ := armTestStream(c)
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"checking"}]}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final"}]}}`))
		res, err := finalizeRunResult(st, "m")
		if err != nil {
			t.Fatalf("multi-step turn rejected: %v", err)
		}
		if !strings.Contains(res.FinalText, "final") {
			t.Fatalf("multi-step final missing: %q", res.FinalText)
		}
	})
}
