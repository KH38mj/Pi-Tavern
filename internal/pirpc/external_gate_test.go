package pirpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func postToolApproval(t *testing.T, c *Client, body any) (bool, string, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, c.bridgeURL+"/tool/approval", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.bridgeToken)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST /tool/approval: %v", err)
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, respRaw)
	}
	var out struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(respRaw, &out); err != nil {
		t.Fatalf("decode response %q: %v", respRaw, err)
	}
	return out.Allowed, out.Reason, respRaw
}

func newGateTestClient(t *testing.T, cb StreamCallbacks) *Client {
	t.Helper()
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatalf("startBridgeHTTP: %v", err)
	}
	t.Cleanup(c.Close)
	c.turnMu.Lock()
	c.activeTurn = TurnContext{Active: true}
	c.streamCB = cb
	c.turnMu.Unlock()
	return c
}

func TestToolApprovalHookRunsAndSanitizesRejection(t *testing.T) {
	secret := "C:/private/secret-card.txt"
	var gotCall, gotName string
	var gotArgs map[string]any
	var gotLock bool
	var c *Client
	c = newGateTestClient(t, StreamCallbacks{OnBeforeTool: func(callID, name string, args map[string]any) error {
		// The gate must not hold the client mutex while invoking host code.
		c.turnMu.Lock()
		gotLock = true
		c.turnMu.Unlock()
		gotCall, gotName, gotArgs = callID, name, args
		return nil
	}})
	allowed, reason, _ := postToolApproval(t, c, map[string]any{
		"toolName":   "external_tool",
		"toolCallId": "call-1",
		"input":      map[string]any{"target": secret, "amount": 3},
	})
	if !allowed || reason != "" {
		t.Fatalf("approved call rejected: allowed=%v reason=%q", allowed, reason)
	}
	if !gotLock || gotCall != "call-1" || gotName != "external_tool" || gotArgs["target"] != secret || gotArgs["amount"] != float64(3) {
		t.Fatalf("hook dispatch mismatch: lock=%v call=%q name=%q args=%v", gotLock, gotCall, gotName, gotArgs)
	}

	c2 := newGateTestClient(t, StreamCallbacks{OnBeforeTool: func(callID, name string, args map[string]any) error {
		return errors.New("denied target=" + secret + " amount=3 raw-arg-sentinel")
	}})
	allowed, reason, respRaw := postToolApproval(t, c2, map[string]any{
		"toolName":   "external_tool",
		"toolCallId": "call-2",
		"input":      map[string]any{"target": secret, "amount": 3},
	})
	if allowed {
		t.Fatalf("hook rejection was allowed")
	}
	if strings.TrimSpace(reason) == "" {
		t.Fatalf("hook rejection must carry a stable, non-empty reason")
	}
	for _, leak := range []string{secret, "raw-arg-sentinel", "amount", "target"} {
		if strings.Contains(reason, leak) || strings.Contains(string(respRaw), leak) {
			t.Fatalf("rejection leaked %q: reason=%q body=%s", leak, reason, respRaw)
		}
	}
}

func TestToolApprovalHookRejectsMissingIDAndInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"missing id", map[string]any{"toolName": "external_tool", "input": map[string]any{}}},
		{"blank id", map[string]any{"toolName": "external_tool", "toolCallId": "   ", "input": map[string]any{}}},
		{"missing input", map[string]any{"toolName": "external_tool", "toolCallId": "call-1"}},
		{"null input", map[string]any{"toolName": "external_tool", "toolCallId": "call-1", "input": nil}},
		{"array input", map[string]any{"toolName": "external_tool", "toolCallId": "call-1", "input": []any{"secret-input-sentinel"}}},
		{"string input", map[string]any{"toolName": "external_tool", "toolCallId": "call-1", "input": "secret-input-sentinel"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			c := newGateTestClient(t, StreamCallbacks{OnBeforeTool: func(string, string, map[string]any) error {
				called++
				return nil
			}})
			allowed, reason, respRaw := postToolApproval(t, c, tc.body)
			if allowed || called != 0 {
				t.Fatalf("invalid request allowed=%v hookCalls=%d reason=%q", allowed, called, reason)
			}
			if strings.TrimSpace(reason) == "" || strings.Contains(string(respRaw), "secret-input-sentinel") {
				t.Fatalf("invalid request reason=%q body=%s", reason, respRaw)
			}
		})
	}
}

func TestToolApprovalHookRunsOnlyAfterExistingApproval(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "isolated-agent")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("skill body"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(agentDir, runtimeResourcesFile)
	if err := os.WriteFile(manifest, []byte(`{"skills":["skills/settlement"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	approval := newTestResourceApproval(t, agentDir)
	if err := os.WriteFile(manifest, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	calls := 0
	hook := StreamCallbacks{OnBeforeTool: func(string, string, map[string]any) error {
		calls++
		return nil
	}}
	c := newGateTestClient(t, hook)
	c.turnMu.Lock()
	c.activeApproval = approval
	c.turnMu.Unlock()
	allowed, reason, _ := postToolApproval(t, c, validGateBody())
	if allowed || calls != 0 || strings.TrimSpace(reason) == "" {
		t.Fatalf("revoked approval must stop before hook: allowed=%v calls=%d reason=%q", allowed, calls, reason)
	}

	inactive := newGateTestClient(t, hook)
	inactive.turnMu.Lock()
	inactive.activeTurn = TurnContext{}
	inactive.turnMu.Unlock()
	calls = 0
	allowed, _, _ = postToolApproval(t, inactive, validGateBody())
	if allowed || calls != 0 {
		t.Fatalf("inactive turn must stop before hook: allowed=%v calls=%d", allowed, calls)
	}
}

func validGateBody() map[string]any {
	return map[string]any{"toolName": "external_tool", "toolCallId": "call-1", "input": map[string]any{"x": 1}}
}

func TestToolApprovalHookSurvivesCancelSilencing(t *testing.T) {
	called := 0
	c := newGateTestClient(t, StreamCallbacks{OnBeforeTool: func(string, string, map[string]any) error {
		called++
		return errors.New("late tool denied")
	}})
	settled := make(chan struct{})
	c.turnMu.Lock()
	c.settledCh = settled
	c.turnMu.Unlock()
	c.silenceStreamCallbacks(settled)
	allowed, _, _ := postToolApproval(t, c, validGateBody())
	if allowed || called != 1 {
		t.Fatalf("hook bypassed after cancel: allowed=%v called=%d", allowed, called)
	}
}

func TestToolApprovalNilHookKeepsLegacyBehavior(t *testing.T) {
	c := newGateTestClient(t, StreamCallbacks{})
	allowed, reason, _ := postToolApproval(t, c, map[string]any{})
	if !allowed || reason != "" {
		t.Fatalf("legacy approval without hook failed: allowed=%v reason=%q", allowed, reason)
	}
}

func TestBridgeExtensionForwardsToolCallIDAndInput(t *testing.T) {
	start := strings.Index(bridgeExtensionTemplate, `pi.on("tool_call"`)
	if start < 0 {
		t.Fatalf("bridge extension missing tool_call handler")
	}
	end := strings.Index(bridgeExtensionTemplate[start:], "// 1b.")
	if end < 0 {
		t.Fatalf("bridge extension missing tool_call boundary")
	}
	block := bridgeExtensionTemplate[start : start+end]
	for _, want := range []string{
		`/tool/approval`,
		`toolCallId: String(event?.toolCallId ?? "")`,
		`input: event?.input`,
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("tool_call handler missing %q", want)
		}
	}
}
