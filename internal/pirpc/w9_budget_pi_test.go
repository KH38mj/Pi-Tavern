package pirpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
)

func sanitizeW9NodeDiag(raw, tempDir, token, bridgeURL, upstreamURL string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	homeDir, _ := os.UserHomeDir()
	repls := [][2]string{
		{token, "[redacted_token]"},
		{bridgeURL, "[redacted_bridge_url]"},
		{upstreamURL, "[redacted_upstream_url]"},
		{tempDir, "[redacted_tmpdir]"},
		{filepath.ToSlash(tempDir), "[redacted_tmpdir]"},
		{homeDir, "[redacted_home]"},
		{filepath.ToSlash(homeDir), "[redacted_home]"},
	}
	for _, kv := range repls {
		if kv[0] != "" {
			s = strings.ReplaceAll(s, kv[0], kv[1])
		}
	}
	for _, envKey := range []string{"USERNAME", "USER"} {
		if u := strings.TrimSpace(os.Getenv(envKey)); len(u) >= 2 {
			s = strings.ReplaceAll(s, u, "[redacted_user]")
		}
	}
	const maxDiag = 1024
	if len(s) > maxDiag {
		s = s[:maxDiag] + "...(truncated)"
	}
	return s
}

// TestW9BudgetPiBridgeContinuationAndRetryBoundaries exercises the REAL production
// BridgeExtensionTS (in Node) talking to a REAL Go pirpc.Client bridge (/turn-context,
// /budget) and a REAL loopback httptest.Server upstream, WITHOUT modifying production
// bridge permissions. It independently tests:
//   - Pi continuation step boundaries (cap=2 vs cap=3 on a 3-step loop, NOT Direct's 5)
//   - Pi retry boundary (cap=1 vs cap=2)
//   - Exact match between sender-side PreSendBudget reservations and receiver-side actual hits
//   - Non-retryable PreSendBudget errors (preserved on st.preSendErr, not masked as ErrLocal)
//   - Separation of stdout/stderr so Node warnings (e.g. MODULE_TYPELESS_PACKAGE_JSON on
//     Windows Node 22.21.0) never corrupt JSON parsing without globally silencing warnings.
func TestW9BudgetPiBridgeContinuationAndRetryBoundaries(t *testing.T) {
	node := requireNode(t)

	runBridgeLoop := func(t *testing.T, totalSteps, capAttempts int, emitStderrWarning bool) (senderReserved, senderIntercepted, receiverActual int32, preSendErr error, sanitizedStderr string) {
		t.Helper()
		var upstreamHits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()

		c := &Client{bridgeToken: "w9-pi-bridge-token"}
		if err := c.startBridgeHTTP(); err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		var reserved, intercepted atomic.Int32
		errCap := errors.New("w9_pi_presend_cap_exceeded")
		st := &runStreamState{}
		c.turnMu.Lock()
		c.activeTurn = TurnContext{
			Active:     true,
			BudgetTurn: 11,
			window:     65536,
		}
		c.streamActive = true
		c.streamState = st
		c.streamCB = StreamCallbacks{
			PreSendBudget: func(info PreSendBudgetInfo) error {
				for {
					cur := reserved.Load()
					if int(cur) >= capAttempts {
						intercepted.Add(1)
						return fmt.Errorf("%w: attempt=%d cap=%d", errCap, info.Attempt, capAttempts)
					}
					if reserved.CompareAndSwap(cur, cur+1) {
						return nil
					}
				}
			},
		}
		c.turnMu.Unlock()

		dir := t.TempDir()
		bridgePath := filepath.Join(dir, "bridge.ts")
		if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o644); err != nil {
			t.Fatal(err)
		}
		harnessPath := filepath.Join(dir, "harness_w9_budget.mjs")
		warningStmt := ""
		if emitStderrWarning {
			warningStmt = `process.stderr.write("(node:1) [MODULE_TYPELESS_PACKAGE_JSON] Warning: Module type of " + pathToFileURL(bridgePath).href + " is not specified\\n");`
		}
		harness := fmt.Sprintf(`import { pathToFileURL } from "node:url";
const bridgePath = process.argv[2];
const upstreamURL = process.argv[3];
const totalSteps = Number(process.argv[4]);
%s

const handlers = {};
const pi = {
  registerTool() {},
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return ["card_lore"]; },
  setActiveTools() {},
};
const mod = await import(pathToFileURL(bridgePath).href);
mod.default(pi);
const on = (name) => handlers[name][0];

let sent = 0;
let abortedAt = -1;
for (let step = 0; step < totalSteps; step++) {
  let aborted = false;
  const payload = {
    model: "w9-synth",
    messages: [{ role: "user", content: "step-" + step }],
    max_tokens: 256,
    tools: [{ type: "function", function: { name: "card_lore" } }],
  };
  await on("before_provider_request")({ payload }, { abort() { aborted = true; } });
  if (aborted) {
    abortedAt = step;
    break;
  }
  const res = await fetch(upstreamURL + "/v1/chat/completions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw new Error("upstream status " + res.status);
  sent++;
}
console.log(JSON.stringify({ sent, abortedAt }));
`, warningStmt)
		if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command(node, "--experimental-strip-types", harnessPath, bridgePath, upstream.URL, fmt.Sprint(totalSteps))
		cmd.Env = append(os.Environ(),
			"PI_TAVERN_BRIDGE_URL="+c.bridgeURL,
			"PI_TAVERN_BRIDGE_TOKEN="+c.bridgeToken,
		)
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Run()
		diag := sanitizeW9NodeDiag(stderrBuf.String(), dir, c.bridgeToken, c.bridgeURL, upstream.URL)
		if err != nil {
			t.Fatalf("node bridge harness failed: %v\nstdout=%q\nstderr_sanitized=%q", err, strings.TrimSpace(stdoutBuf.String()), diag)
		}
		var res struct {
			Sent      int `json:"sent"`
			AbortedAt int `json:"abortedAt"`
		}
		rawOut := bytes.TrimSpace(stdoutBuf.Bytes())
		if err := json.Unmarshal(rawOut, &res); err != nil {
			t.Fatalf("parse harness stdout %q: %v (stderr_sanitized=%q)", string(rawOut), err, diag)
		}
		if int32(res.Sent) != upstreamHits.Load() {
			t.Fatalf("harness sent=%d != upstream receiver=%d", res.Sent, upstreamHits.Load())
		}
		st.mu.Lock()
		gotErr := st.preSendErr
		st.mu.Unlock()
		return reserved.Load(), intercepted.Load(), upstreamHits.Load(), gotErr, diag
	}

	t.Run("continuation_3steps_cap_2_aborts_before_3rd_send", func(t *testing.T) {
		resv, inter, recv, err, _ := runBridgeLoop(t, 3, 2, false)
		if resv != 2 || recv != 2 || inter != 1 {
			t.Fatalf("cap=2 mismatch: sender_reserved=%d receiver_actual=%d intercepted=%d, want 2/2/1", resv, recv, inter)
		}
		if err == nil || errors.Is(err, contextbudget.ErrLocal) {
			t.Fatalf("expected non-ErrLocal PreSendBudget error, got %v", err)
		}
	})

	t.Run("continuation_3steps_cap_3_allows_all_3", func(t *testing.T) {
		resv, inter, recv, err, _ := runBridgeLoop(t, 3, 3, false)
		if resv != 3 || recv != 3 || inter != 0 || err != nil {
			t.Fatalf("cap=3 mismatch: sender_reserved=%d receiver_actual=%d intercepted=%d err=%v, want 3/3/0/nil", resv, recv, inter, err)
		}
	})

	t.Run("retry_boundary_cap_1_blocks_retry_before_send", func(t *testing.T) {
		// 1 initial attempt + 1 retry = 2 attempts; cap=1 stops the retry before send.
		resv, inter, recv, err, _ := runBridgeLoop(t, 2, 1, false)
		if resv != 1 || recv != 1 || inter != 1 || err == nil {
			t.Fatalf("retry cap=1 mismatch: sender_reserved=%d receiver_actual=%d intercepted=%d err=%v", resv, recv, inter, err)
		}
	})

	t.Run("retry_boundary_cap_2_allows_retry", func(t *testing.T) {
		resv, inter, recv, err, _ := runBridgeLoop(t, 2, 2, false)
		if resv != 2 || recv != 2 || inter != 0 || err != nil {
			t.Fatalf("retry cap=2 mismatch: sender_reserved=%d receiver_actual=%d intercepted=%d err=%v", resv, recv, inter, err)
		}
	})

	t.Run("stderr_module_typeless_warning_does_not_corrupt_stdout_json", func(t *testing.T) {
		resv, inter, recv, err, diag := runBridgeLoop(t, 3, 2, true)
		if resv != 2 || recv != 2 || inter != 1 || err == nil {
			t.Fatalf("stderr-warning regression mismatch: sender_reserved=%d receiver_actual=%d intercepted=%d err=%v", resv, recv, inter, err)
		}
		if !strings.Contains(diag, "MODULE_TYPELESS_PACKAGE_JSON") {
			t.Fatalf("expected sanitized stderr diagnostics to preserve warning code, got %q", diag)
		}
		if strings.Contains(diag, "w9-pi-bridge-token") {
			t.Fatalf("sanitized stderr leaked bridge token: %q", diag)
		}
	})
}

// TestW9BudgetPiBridgeConcurrentRaceLastSlot verifies under -race that concurrent
// /budget pre-send gates sharing one atomic quota slot allow AT MOST ONE winner.
func TestW9BudgetPiBridgeConcurrentRaceLastSlot(t *testing.T) {
	c := &Client{bridgeToken: "w9-pi-race-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var mu sync.Mutex
	remaining := 1
	var reserved, intercepted atomic.Int32

	st := &runStreamState{}
	c.turnMu.Lock()
	c.activeTurn = TurnContext{Active: true, BudgetTurn: 21, window: 65536}
	c.streamActive = true
	c.streamState = st
	c.streamCB = StreamCallbacks{
		PreSendBudget: func(PreSendBudgetInfo) error {
			mu.Lock()
			defer mu.Unlock()
			if remaining <= 0 {
				intercepted.Add(1)
				return errors.New("quota exhausted")
			}
			remaining--
			reserved.Add(1)
			return nil
		},
	}
	c.turnMu.Unlock()

	const workers = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			status, ok := postBudgetGate(t, c, map[string]any{
				"Turn": 21, "Bytes": 600, "Reply": 128, "Tools": true,
			})
			if status == http.StatusOK && ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if allowed.Load() != 1 || reserved.Load() != 1 {
		t.Fatalf("Pi concurrent race must allow strictly 1 winner: allowed=%d reserved=%d", allowed.Load(), reserved.Load())
	}
}

// TestW9BudgetPiBridgeToolOutputCapStopsBeforeContinuation verifies end-to-end with
// the REAL production BridgeExtensionTS (in Node) + REAL Go bridge (/tool/card_lore
// and /budget) that when a host tool output exceeds the byte cap, the sticky tool
// output error causes handleBudget -> PreSendBudget to abort BEFORE the continuation
// packet leaves Pi, without modifying production bridge_ext.go permissions.
func TestW9BudgetPiBridgeToolOutputCapStopsBeforeContinuation(t *testing.T) {
	node := requireNode(t)

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	c := &Client{bridgeToken: "w9-pi-tool-cap-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	errToolCap := errors.New("w9_pi_tool_output_cap_exceeded")
	var mu sync.Mutex
	var stickyToolErr error
	var toolCalls, toolBytes int
	var reserved, intercepted atomic.Int32

	st := &runStreamState{}
	c.turnMu.Lock()
	c.activeTurn = TurnContext{
		Active:     true,
		BudgetTurn: 31,
		window:     65536,
	}
	c.streamActive = true
	c.streamState = st
	c.activeTools = ToolHandlers{
		OnCardLoreCall: func(callID, query string) (string, error) {
			out := "北境档案馆条目：第7号密令内容超过1字节上限"
			mu.Lock()
			toolCalls++
			toolBytes += len(out)
			if len(out) > 1 {
				stickyToolErr = fmt.Errorf("%w: bytes=%d cap=1", errToolCap, len(out))
			}
			err := stickyToolErr
			mu.Unlock()
			if err != nil {
				return "", err
			}
			return out, nil
		},
	}
	c.streamCB = StreamCallbacks{
		PreSendBudget: func(info PreSendBudgetInfo) error {
			mu.Lock()
			tErr := stickyToolErr
			mu.Unlock()
			if tErr != nil {
				intercepted.Add(1)
				return tErr
			}
			reserved.Add(1)
			return nil
		},
	}
	c.turnMu.Unlock()

	dir := t.TempDir()
	bridgePath := filepath.Join(dir, "bridge.ts")
	if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o644); err != nil {
		t.Fatal(err)
	}
	harnessPath := filepath.Join(dir, "harness_w9_tool_cap.mjs")
	harness := `import { pathToFileURL } from "node:url";
const bridgePath = process.argv[2];
const upstreamURL = process.argv[3];

const handlers = {};
const tools = {};
const pi = {
  registerTool(def) { tools[def.name] = def; },
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return Object.keys(tools); },
  setActiveTools() {},
};
const mod = await import(pathToFileURL(bridgePath).href);
mod.default(pi);
const on = (name) => handlers[name][0];

let sent = 0;
let abortedAt = -1;
const payload = {
  model: "w9-synth",
  messages: [{ role: "user", content: "step-0" }],
  max_tokens: 256,
  tools: [{ type: "function", function: { name: "card_lore" } }],
};

// Packet 1: allowed
let aborted1 = false;
await on("before_provider_request")({ payload }, { abort() { aborted1 = true; } });
if (aborted1) throw new Error("packet 1 unexpectedly aborted");
const res1 = await fetch(upstreamURL + "/v1/chat/completions", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(payload),
});
if (!res1.ok) throw new Error("upstream status " + res1.status);
sent++;

// Tool call via real BridgeExtensionTS -> /tool/card_lore
const toolRes = await tools["card_lore"].execute("tc-1", { query: "北境档案" });

// Packet 2 (continuation): MUST be aborted before reaching upstream
let aborted2 = false;
await on("before_provider_request")({ payload }, { abort() { aborted2 = true; } });
if (aborted2) {
  abortedAt = 1;
} else {
  const res2 = await fetch(upstreamURL + "/v1/chat/completions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (!res2.ok) throw new Error("upstream status " + res2.status);
  sent++;
}
console.log(JSON.stringify({ sent, abortedAt, toolIsError: Boolean(toolRes?.isError) }));
`
	if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(node, "--experimental-strip-types", harnessPath, bridgePath, upstream.URL)
	cmd.Env = append(os.Environ(),
		"PI_TAVERN_BRIDGE_URL="+c.bridgeURL,
		"PI_TAVERN_BRIDGE_TOKEN="+c.bridgeToken,
	)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if err := cmd.Run(); err != nil {
		diag := sanitizeW9NodeDiag(stderrBuf.String(), dir, c.bridgeToken, c.bridgeURL, upstream.URL)
		t.Fatalf("node tool-cap harness failed: %v\nstdout=%q\nstderr_sanitized=%q", err, strings.TrimSpace(stdoutBuf.String()), diag)
	}
	var out struct {
		Sent        int  `json:"sent"`
		AbortedAt   int  `json:"abortedAt"`
		ToolIsError bool `json:"toolIsError"`
	}
	rawOut := bytes.TrimSpace(stdoutBuf.Bytes())
	if err := json.Unmarshal(rawOut, &out); err != nil {
		t.Fatalf("parse harness stdout %q: %v", string(rawOut), err)
	}
	if out.Sent != 1 || out.AbortedAt != 1 {
		t.Fatalf("expected continuation aborted before packet 2: got %+v", out)
	}
	if upstreamHits.Load() != 1 || reserved.Load() != 1 || intercepted.Load() != 1 {
		t.Fatalf("expected 1 upstream/1 reserved/1 intercepted, got upstream=%d reserved=%d intercepted=%d",
			upstreamHits.Load(), reserved.Load(), intercepted.Load())
	}
	mu.Lock()
	gotCalls, gotBytes := toolCalls, toolBytes
	mu.Unlock()
	if gotCalls != 1 || gotBytes <= 1 {
		t.Fatalf("expected toolCalls=1 toolBytes>1, got calls=%d bytes=%d", gotCalls, gotBytes)
	}
	st.mu.Lock()
	gotErr := st.preSendErr
	st.mu.Unlock()
	if !errors.Is(gotErr, errToolCap) || errors.Is(gotErr, contextbudget.ErrLocal) {
		t.Fatalf("expected sticky errToolCap on st.preSendErr (not ErrLocal), got %v", gotErr)
	}
}

// TestW9BridgePromptCacheKeyDeterministic verifies that BridgeExtensionTS
// deterministically normalizes payload.prompt_cache_key to TurnContext.PromptCacheKey
// when set (preventing random Pi new_session UUIDs from breaking paired C/D
// byte-exact first-packet identity on openai-responses), leaves it untouched
// when PromptCacheKey is empty (normal !w9eval builds), and never adds a
// spurious prompt_cache_key field to payloads that do not carry it.
func TestW9BridgePromptCacheKeyDeterministic(t *testing.T) {
	node := requireNode(t)

	runOnce := func(promptCacheKey string, initialPayload map[string]any) map[string]any {
		t.Helper()
		c := &Client{bridgeToken: "w9-cache-key-token"}
		if err := c.startBridgeHTTP(); err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		c.turnMu.Lock()
		c.activeTurn = TurnContext{
			Active:         true,
			PromptCacheKey: promptCacheKey,
		}
		c.turnMu.Unlock()

		dir := t.TempDir()
		bridgePath := filepath.Join(dir, "bridge.ts")
		if err := os.WriteFile(bridgePath, []byte(BridgeExtensionTS), 0o644); err != nil {
			t.Fatal(err)
		}
		harnessPath := filepath.Join(dir, "harness_cache_key.mjs")
		payloadJSON, err := json.Marshal(initialPayload)
		if err != nil {
			t.Fatal(err)
		}
		harness := fmt.Sprintf(`import { pathToFileURL } from "node:url";
const bridgePath = process.argv[2];
const handlers = {};
const pi = {
  registerTool() {},
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  getActiveTools() { return []; },
  setActiveTools() {},
};
const mod = await import(pathToFileURL(bridgePath).href);
mod.default(pi);
const payload = %s;
let aborted = false;
await handlers["before_agent_start"][0]({ systemPromptOptions: { skills: [] } });
const out = await handlers["before_provider_request"][0]({ payload }, { abort() { aborted = true; } });
if (aborted) throw new Error("unexpected abort");
console.log(JSON.stringify(out));
`, string(payloadJSON))
		if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command(node, "--experimental-strip-types", harnessPath, bridgePath)
		cmd.Env = append(os.Environ(),
			"PI_TAVERN_BRIDGE_URL="+c.bridgeURL,
			"PI_TAVERN_BRIDGE_TOKEN="+c.bridgeToken,
		)
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("node cache-key harness failed: %v\nstderr=%s", err, stderrBuf.String())
		}
		var out map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(stdoutBuf.Bytes()), &out); err != nil {
			t.Fatalf("parse stdout %q: %v", stdoutBuf.String(), err)
		}
		return out
	}

	// Paired C and D runs with different random Pi UUIDs -> identical normalized payload.
	pC := runOnce("sess-q1-shared", map[string]any{
		"model":            "w9-6-pilot-synth",
		"input":            []any{map[string]any{"role": "user", "content": "hi"}},
		"prompt_cache_key": "random-uuid-c-1111",
	})
	pD := runOnce("sess-q1-shared", map[string]any{
		"model":            "w9-6-pilot-synth",
		"input":            []any{map[string]any{"role": "user", "content": "hi"}},
		"prompt_cache_key": "random-uuid-d-9999",
	})
	bC, _ := json.Marshal(pC)
	bD, _ := json.Marshal(pD)
	if !bytes.Equal(bC, bD) {
		t.Fatalf("expected byte-identical C/D payloads after prompt_cache_key normalization:\nC=%s\nD=%s", bC, bD)
	}
	if pC["prompt_cache_key"] != "sess-q1-shared" {
		t.Fatalf("expected normalized prompt_cache_key=sess-q1-shared, got %v", pC["prompt_cache_key"])
	}

	// Normal build (PromptCacheKey == "") leaves prompt_cache_key untouched.
	pNorm := runOnce("", map[string]any{
		"model":            "w9-6-pilot-synth",
		"input":            []any{map[string]any{"role": "user", "content": "hi"}},
		"prompt_cache_key": "keep-original-uuid",
	})
	if pNorm["prompt_cache_key"] != "keep-original-uuid" {
		t.Fatalf("expected untouched prompt_cache_key when unset, got %v", pNorm["prompt_cache_key"])
	}

	// Chat Completions payload without prompt_cache_key must NOT gain a spurious field.
	pChat := runOnce("sess-q1-shared", map[string]any{
		"model":    "w9-6-pilot-synth",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if _, exists := pChat["prompt_cache_key"]; exists {
		t.Fatalf("unexpected prompt_cache_key injected into chat completions payload: %v", pChat)
	}
}

