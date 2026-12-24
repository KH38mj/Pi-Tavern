package pirpc

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/meter"
)

func singleBatchBudgetClient(t *testing.T, singleBatch int, maxTokens *int) (*Client, *runStreamState) {
	t.Helper()
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	st := &runStreamState{}
	c.turnMu.Lock()
	c.activeTurn = TurnContext{
		Active:           true,
		BudgetTurn:       7,
		window:           8192,
		SingleBatchInput: singleBatch,
	}
	if maxTokens != nil {
		c.activeTurn.ProviderParams = &ProviderParams{MaxTokens: maxTokens}
	}
	c.streamCB.ReserveBatch = func() error { return nil }
	c.streamActive = true
	c.streamState = st
	c.turnMu.Unlock()
	return c, st
}

func postBudgetGate(t *testing.T, c *Client, payload map[string]any) (int, bool) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, c.bridgeURL+"/budget", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.bridgeToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Allow bool `json:"allow"`
	}
	_ = json.Unmarshal(body, &out)
	return resp.StatusCode, out.Allow
}

func budgetRejected(status int, allow bool) bool {
	return status != http.StatusOK || !allow
}

func intPtr(v int) *int { return &v }

func TestSingleBatchBudgetAllowsOnlyFirstUnderCapAttempt(t *testing.T) {
	c, _ := singleBatchBudgetClient(t, 1000, intPtr(200))
	status, allow := postBudgetGate(t, c, map[string]any{
		"Turn": 7, "Bytes": 900, "Reply": 200, "Tools": false,
	})
	if budgetRejected(status, allow) {
		t.Fatalf("first single-batch request rejected: status=%d allow=%v", status, allow)
	}
	status, allow = postBudgetGate(t, c, map[string]any{
		"Turn": 7, "Bytes": 900, "Reply": 200, "Tools": false,
	})
	if !budgetRejected(status, allow) {
		t.Fatalf("second provider dispatch allowed: status=%d allow=%v", status, allow)
	}
}

func TestSingleBatchBudgetRejectsOverCapToolsMissingOrMismatchedMetering(t *testing.T) {
	cases := []struct {
		name      string
		single    int
		maxTokens *int
		bytes     int
		reply     int
		tools     bool
	}{
		{"no-authorized-output", 1000, nil, 900, 200, false},
		{"over-input-cap", 300, intPtr(200), 3000, 200, false},
		{"tools-enabled", 1000, intPtr(200), 900, 200, true},
		{"missing-reply", 1000, intPtr(200), 900, 0, false},
		{"max-tokens-mismatch", 1000, intPtr(200), 900, 100, false},
		{"max-tokens-oversize", 1000, intPtr(200), 900, 400, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := singleBatchBudgetClient(t, tc.single, tc.maxTokens)
			status, allow := postBudgetGate(t, c, map[string]any{
				"Turn": 7, "Bytes": tc.bytes, "Reply": tc.reply, "Tools": tc.tools,
			})
			if !budgetRejected(status, allow) {
				t.Fatalf("%s unexpectedly allowed: status=%d allow=%v", tc.name, status, allow)
			}
		})
	}
}

func TestNormalTurnBudgetGateUnchangedBySingleBatchField(t *testing.T) {
	c, _ := singleBatchBudgetClient(t, 0, nil)
	for i := 0; i < 2; i++ {
		status, allow := postBudgetGate(t, c, map[string]any{
			"Turn": 7, "Bytes": 900, "Reply": 0, "Tools": true,
		})
		if budgetRejected(status, allow) {
			t.Fatalf("normal turn budget call %d rejected: status=%d allow=%v", i, status, allow)
		}
	}
}

func TestSingleBatchRejectsToolApprovalAndIsSerializedToBridge(t *testing.T) {
	c, _ := singleBatchBudgetClient(t, 1000, intPtr(200))
	allowed, _, _ := postToolApproval(t, c, map[string]any{
		"toolName": "external_tool", "toolCallId": "call-1", "input": map[string]any{},
	})
	if allowed {
		t.Fatal("single-batch turn allowed a tool call")
	}

	if got := (TurnRequest{SingleBatchInput: 2048}).SingleBatchInput; got != 2048 {
		t.Fatalf("TurnRequest.SingleBatchInput = %d, want 2048", got)
	}
	raw, err := json.Marshal(TurnContext{Active: true, SingleBatchInput: 2048})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"singleBatchInput":2048`) {
		t.Fatalf("TurnContext missing singleBatchInput: %s", raw)
	}
	if !strings.Contains(BridgeExtensionTS, "singleBatchInput") {
		t.Fatal("bridge extension does not enforce single-batch mode")
	}
}

func TestSingleBatchRequiresReservationAfterBudget(t *testing.T) {
	for _, mode := range []string{"absent", "refused", "oversize", "ok"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := singleBatchBudgetClient(t, 1000, intPtr(200))
			var reserved, started atomic.Int32
			c.turnMu.Lock()
			c.streamCB.ReserveBatch = nil
			if mode != "absent" {
				c.streamCB.ReserveBatch = func() error {
					reserved.Add(1)
					if mode == "refused" {
						return io.ErrClosedPipe
					}
					return nil
				}
			}
			c.streamCB.OnMeter = func(stage string, _ meter.Usage) {
				if stage == MeterStageStart {
					if reserved.Load() != 1 {
						t.Error("meter started before quota")
					}
					started.Add(1)
				}
			}
			c.turnMu.Unlock()
			for i := 0; i < 2; i++ {
				size := 900
				if mode == "oversize" && i == 0 {
					size = 3001
				}
				status, allow := postBudgetGate(t, c, map[string]any{"Turn": 7, "Bytes": size, "Reply": 200})
				if status != http.StatusOK || allow != (mode == "ok" && i == 0) {
					t.Fatalf("gate %d status %d allowed %t", i, status, allow)
				}
			}
			if reserved.Load() > 1 || (reserved.Load() == 1) != (mode == "ok" || mode == "refused") || started.Load() > 1 || (started.Load() == 1) != (mode == "ok") {
				t.Fatalf("reserved %d started %d", reserved.Load(), started.Load())
			}
		})
	}
}
