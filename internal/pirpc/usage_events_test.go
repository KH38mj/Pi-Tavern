package pirpc

import (
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/meter"
)

type meterEvent struct {
	stage string
	usage meter.Usage
}

type meterRecorder struct {
	mu         sync.Mutex
	events     []meterEvent
	usageCalls int
	lastUsage  [3]int
	deltas     []string
}

func (r *meterRecorder) onMeter(stage string, u meter.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, meterEvent{stage: stage, usage: u})
}

func (r *meterRecorder) onUsage(prompt, cached, completion int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usageCalls++
	r.lastUsage = [3]int{prompt, cached, completion}
}

func (r *meterRecorder) onDelta(delta string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deltas = append(r.deltas, delta)
}

func (r *meterRecorder) snapshot() []meterEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]meterEvent(nil), r.events...)
}

func (r *meterRecorder) usageCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.usageCalls
}

func (r *meterRecorder) deltaText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.deltas, "")
}

func armMeterStream(c *Client, budgetTurn uint64, window int) (*runStreamState, chan struct{}, *meterRecorder) {
	st := &runStreamState{}
	settled := make(chan struct{})
	rec := &meterRecorder{}
	cb := StreamCallbacks{
		OnTextDelta: rec.onDelta,
		OnMeter:     rec.onMeter,
		OnUsage:     rec.onUsage,
	}
	c.turnMu.Lock()
	c.activeTurn = TurnContext{Active: true, BudgetTurn: budgetTurn, window: window}
	c.streamActive = true
	c.streamState = st
	c.settledCh = settled
	c.streamCB = cb
	c.turnMu.Unlock()
	return st, settled, rec
}

func postBudget(t *testing.T, c *Client, turn uint64, payloadBytes, reply int, tools bool) bool {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"Turn": turn, "Bytes": payloadBytes, "Reply": reply, "Tools": tools,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", c.bridgeURL+"/budget", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.bridgeToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("budget status = %d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Allow bool `json:"allow"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Allow
}

func assertKnownUsage(t *testing.T, stage string, got meter.Usage, in, read, write, output int64) {
	t.Helper()
	for _, f := range []struct {
		name string
		got  *int64
		want int64
	}{
		{"input", got.Input, in},
		{"read", got.Read, read},
		{"write", got.Write, write},
		{"output", got.Output, output},
	} {
		if f.got == nil || *f.got != f.want {
			t.Fatalf("%s %s = %v, want %d (full=%s)", stage, f.name, f.got, f.want, formatUsage(got))
		}
	}
}

func assertUnknownUsage(t *testing.T, stage string, got meter.Usage) {
	t.Helper()
	if got.Input != nil || got.Read != nil || got.Write != nil || got.Output != nil {
		t.Fatalf("%s must stay unknown (nil), not fake zero: %s", stage, formatUsage(got))
	}
}

func formatUsage(u meter.Usage) string {
	raw, _ := json.Marshal(u)
	return string(raw)
}

func assertStages(t *testing.T, events []meterEvent, want ...string) {
	t.Helper()
	got := make([]string, len(events))
	for i, e := range events {
		got[i] = e.stage
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("meter stages = %v, want %v", got, want)
	}
}

func TestMeterBudgetStartBeforeMessageStartAndToolContinuation(t *testing.T) {
	c, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	_, _, rec := armMeterStream(c, 1, 4096)

	// message_start can arrive before the budget gate decides; the budget approval
	// is the authoritative start for this request and must be emitted only once.
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	if events := rec.snapshot(); len(events) != 0 {
		t.Fatalf("message_start must wait for budget gate when budget is enabled, got %v", events)
	}
	if !postBudget(t, c, 1, 600, 100, false) {
		t.Fatal("budget rejected an in-window request")
	}
	events := rec.snapshot()
	assertStages(t, events, "start")
	assertUnknownUsage(t, "start", events[0].usage)

	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	// A second message_start after budget approval must not duplicate start.
	assertStages(t, rec.snapshot(), "start")

	c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":100,"output":5,"cacheRead":40,"cacheWrite":10},"assistantMessageEvent":{"type":"text_delta","delta":"step one"}}`))
	events = rec.snapshot()
	assertStages(t, events, "start", "update")
	assertKnownUsage(t, "update", events[1].usage, 150, 40, 10, 5)
	if rec.usageCount() != 0 {
		t.Fatalf("OnUsage fired before message_end: calls=%d", rec.usageCount())
	}

	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","usage":{"input":100,"output":25,"cacheRead":40,"cacheWrite":10},"content":[{"type":"text","text":"step one"}]}}`))
	events = rec.snapshot()
	assertStages(t, events, "start", "update", "end")
	assertKnownUsage(t, "end", events[2].usage, 150, 40, 10, 25)
	if rec.usageCount() != 1 {
		t.Fatalf("OnUsage calls after first request = %d, want 1", rec.usageCount())
	}

	// Tool-continuation round: a new provider request with identical counters is
	// a distinct request, never merged or coalesced with the previous one.
	c.dispatchLine([]byte(`{"type":"tool_execution_start","toolCallId":"call-1","toolName":"card_lore","args":{}}`))
	c.dispatchLine([]byte(`{"type":"tool_execution_end","toolCallId":"call-1","toolName":"card_lore","result":{"content":[{"type":"text","text":"lore"}]}}`))
	if !postBudget(t, c, 1, 650, 100, true) {
		t.Fatal("budget rejected tool-continuation round")
	}
	assertStages(t, rec.snapshot(), "start", "update", "end", "start")
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":100,"output":5,"cacheRead":40,"cacheWrite":10},"assistantMessageEvent":{"type":"text_delta","delta":"step two"}}`))
	c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":100,"output":25,"cacheRead":40,"cacheWrite":10},"content":[{"type":"text","text":"step two"}]}}`))
	events = rec.snapshot()
	assertStages(t, events, "start", "update", "end", "start", "update", "end")
	for _, i := range []int{2, 5} {
		assertKnownUsage(t, "end", events[i].usage, 150, 40, 10, 25)
	}
	if rec.usageCount() != 2 {
		t.Fatalf("OnUsage calls after two requests = %d, want 2", rec.usageCount())
	}
}

func TestMeterRejectedBudgetOpensNoRequest(t *testing.T) {
	c, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	st, _, rec := armMeterStream(c, 1, 1024)

	if postBudget(t, c, 1, 300000, 0, false) {
		t.Fatal("oversized request unexpectedly allowed")
	}
	if events := rec.snapshot(); len(events) != 0 {
		t.Fatalf("rejected budget must not open a usage attempt: %v", events)
	}
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":10,"output":1,"cacheRead":0,"cacheWrite":0},"assistantMessageEvent":{"type":"text_delta","delta":"should not run"}}`))
	if events := rec.snapshot(); len(events) != 0 {
		t.Fatalf("blocked request must stay un-metered: %v", events)
	}
	st.mu.Lock()
	over := st.overBudget
	st.mu.Unlock()
	if !over {
		t.Fatal("budget estimate did not latch overBudget")
	}
}

func TestMeterExternalFallbackAndDuplicateMessageEndIdempotent(t *testing.T) {
	c := &Client{}
	_, _, rec := armMeterStream(c, 0, 0)

	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":12,"output":3,"cacheRead":4,"cacheWrite":0},"assistantMessageEvent":{"type":"text_delta","delta":"hi"}}`))
	endLine := []byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":12,"output":3,"cacheRead":4,"cacheWrite":0},"content":[{"type":"text","text":"hi"}]}}`)
	for i := 0; i < 4; i++ {
		c.dispatchLine(endLine)
	}
	events := rec.snapshot()
	assertStages(t, events, "start", "update", "end")
	assertKnownUsage(t, "update", events[1].usage, 16, 4, 0, 3)
	assertKnownUsage(t, "end", events[2].usage, 16, 4, 0, 3)
	if rec.usageCount() != 1 {
		t.Fatalf("duplicate message_end fired OnUsage %d times, want 1", rec.usageCount())
	}

	// A second distinct request reporting the exact same token counters must
	// still produce its own start/update/end sequence.
	c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
	c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":12,"output":3,"cacheRead":4,"cacheWrite":0},"assistantMessageEvent":{"type":"text_delta","delta":"again"}}`))
	c.dispatchLine(endLine)
	events = rec.snapshot()
	assertStages(t, events, "start", "update", "end", "start", "update", "end")
	for _, i := range []int{2, 5} {
		assertKnownUsage(t, "end", events[i].usage, 16, 4, 0, 3)
	}
	if rec.usageCount() != 2 {
		t.Fatalf("OnUsage calls across two identical-usage requests = %d, want 2", rec.usageCount())
	}
}

func TestMeterFailureAbortAndRetryKeepUnknownNotZero(t *testing.T) {
	t.Run("error-without-usage", func(t *testing.T) {
		c := &Client{}
		_, _, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"upstream 500","content":[{"type":"text","text":"partial"}]}}`))
		events := rec.snapshot()
		assertStages(t, events, "start", "end")
		assertUnknownUsage(t, "end", events[1].usage)
	})

	t.Run("agent-settled-aborted-closes-open-attempt-once", func(t *testing.T) {
		c := &Client{}
		_, _, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"agent_settled","aborted":true}`))
		c.dispatchLine([]byte(`{"type":"agent_settled","aborted":true}`))
		events := rec.snapshot()
		assertStages(t, events, "start", "end")
		assertUnknownUsage(t, "end", events[1].usage)
	})

	t.Run("auto-retry-does-not-duplicate-end", func(t *testing.T) {
		c := &Client{}
		_, _, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"retry me","content":[{"type":"text","text":"partial"}]}}`))
		c.dispatchLine([]byte(`{"type":"auto_retry_start","attempt":1,"maxAttempts":2,"delayMs":1,"errorMessage":"retry me"}`))
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":20,"output":4,"cacheRead":5,"cacheWrite":0},"content":[{"type":"text","text":"final"}]}}`))
		events := rec.snapshot()
		assertStages(t, events, "start", "end", "start", "end")
		assertUnknownUsage(t, "end", events[1].usage)
		assertKnownUsage(t, "end", events[3].usage, 25, 5, 0, 4)
	})

	t.Run("failed-request-without-usage-does-not-reuse-previous-counters", func(t *testing.T) {
		c := &Client{}
		_, _, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":20,"output":4,"cacheRead":5,"cacheWrite":0},"content":[{"type":"text","text":"ok"}]}}`))
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"upstream 502","content":[{"type":"text","text":"failed"}]}}`))
		events := rec.snapshot()
		assertStages(t, events, "start", "end", "start", "end")
		assertKnownUsage(t, "end", events[1].usage, 25, 5, 0, 4)
		assertUnknownUsage(t, "end", events[3].usage)
		if rec.usageCount() != 1 || rec.lastUsage != [3]int{25, 5, 4} {
			t.Fatalf("OnUsage after failed second request = calls=%d last=%v, want one call with first usage", rec.usageCount(), rec.lastUsage)
		}
	})

	t.Run("cancel-silences-text-but-still-closes-meter", func(t *testing.T) {
		c := &Client{}
		_, settled, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"before"}}`))
		c.silenceStreamCallbacks(settled)
		c.dispatchLine([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"late"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"aborted","errorMessage":"aborted by client","content":[{"type":"text","text":"partial"}]}}`))
		c.dispatchLine([]byte(`{"type":"agent_settled","aborted":true}`))
		if got := rec.deltaText(); got != "before" {
			t.Fatalf("text after cancel suppression = %q, want %q", got, "before")
		}
		events := rec.snapshot()
		assertStages(t, events, "start", "end")
		assertUnknownUsage(t, "end", events[1].usage)
	})

	t.Run("process-exit-closes-open-attempt", func(t *testing.T) {
		c := &Client{}
		_, settled, rec := armMeterStream(c, 0, 0)
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":9,"output":2,"cacheRead":1,"cacheWrite":0},"assistantMessageEvent":{"type":"text_delta","delta":"partial"}}`))
		cmd := exec.Command("pi-tavern-test-missing-binary")
		done := make(chan struct{})
		c.readLoop(strings.NewReader(`{"type":"agent_start"}`+"\n"), cmd, &boundedBuffer{max: 1024}, done)
		select {
		case <-done:
		default:
			t.Fatal("readLoop did not finish on abnormal exit")
		}
		select {
		case <-settled:
		default:
			t.Fatal("settled channel not closed on process exit")
		}
		events := rec.snapshot()
		assertStages(t, events, "start", "update", "end")
		assertKnownUsage(t, "end", events[2].usage, 10, 1, 0, 2)
	})
}

func TestMeterPiNormalizedZeroDefaultsBecomeUnknown(t *testing.T) {
	t.Run("missing-completion-normalized-to-zero-with-toolCall-becomes-nil", func(t *testing.T) {
		c, err := NewClient(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		_, _, rec := armMeterStream(c, 1, 4096)
		if !postBudget(t, c, 1, 600, 64, true) {
			t.Fatal("budget rejected in-window request")
		}
		// Simulate bundled Pi emitting placeholder output=0 during update and end when
		// upstream reported prompt_tokens=100 and omitted completion_tokens.
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_update","usage":{"input":100,"output":0,"cacheRead":0,"cacheWrite":0},"assistantMessageEvent":{"type":"text_delta","delta":""}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","usage":{"input":100,"output":0,"cacheRead":0,"cacheWrite":0},"content":[{"type":"toolCall","id":"tc-1","name":"card_lore","arguments":{"query":"北境档案"}}]}}`))
		events := rec.snapshot()
		endEv := events[len(events)-1]
		if endEv.stage != MeterStageEnd {
			t.Fatalf("last stage = %s, want end", endEv.stage)
		}
		if endEv.usage.Input == nil || *endEv.usage.Input != 100 {
			t.Fatalf("end input = %v, want 100", endEv.usage.Input)
		}
		if endEv.usage.Output != nil {
			t.Fatalf("end output must be nil (unknown) when toolCall produced output=0, got %d", *endEv.usage.Output)
		}
	})

	t.Run("missing-prompt-normalized-to-zero-becomes-nil", func(t *testing.T) {
		c, err := NewClient(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		_, _, rec := armMeterStream(c, 1, 4096)
		if !postBudget(t, c, 1, 600, 64, false) {
			t.Fatal("budget rejected in-window request")
		}
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":0,"output":15,"cacheRead":0,"cacheWrite":0},"content":[{"type":"text","text":"ok"}]}}`))
		events := rec.snapshot()
		endEv := events[len(events)-1]
		if endEv.usage.Input != nil {
			t.Fatalf("end input must be nil (unknown) when non-empty prompt reported input=0, got %d", *endEv.usage.Input)
		}
		if endEv.usage.Output == nil || *endEv.usage.Output != 15 {
			t.Fatalf("end output = %v, want 15", endEv.usage.Output)
		}
	})

	t.Run("all-zero-default-envelope-with-content-becomes-completely-unknown", func(t *testing.T) {
		c, err := NewClient(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		_, _, rec := armMeterStream(c, 1, 4096)
		if !postBudget(t, c, 1, 600, 64, false) {
			t.Fatal("budget rejected in-window request")
		}
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"content":[{"type":"text","text":"reply"}]}}`))
		events := rec.snapshot()
		endEv := events[len(events)-1]
		assertUnknownUsage(t, "end", endEv.usage)
	})

	t.Run("explicit-zero-output-with-empty-content-stays-known-zero", func(t *testing.T) {
		c, err := NewClient(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		_, _, rec := armMeterStream(c, 1, 4096)
		if !postBudget(t, c, 1, 600, 64, false) {
			t.Fatal("budget rejected in-window request")
		}
		c.dispatchLine([]byte(`{"type":"message_start","message":{"role":"assistant"}}`))
		c.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":100,"output":0,"cacheRead":0,"cacheWrite":0},"content":[]}}`))
		events := rec.snapshot()
		endEv := events[len(events)-1]
		assertKnownUsage(t, "end", endEv.usage, 100, 0, 0, 0)
	})
}
