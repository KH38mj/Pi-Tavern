package pirpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("PI_TAVERN_MOCK_PI") == "1" {
		runMockPiRPC()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runMockPiRPC emulates `pi --mode rpc` over JSONL stdio for hermetic
// concurrency tests and benchmarks. It supports startup/turn delays, loopback
// HTTP bridge callbacks (/turn-context, /tool/approval, /tool/card_lore),
// normal abort handling, and hung-abort simulation.
func runMockPiRPC() {
	if ms, _ := strconv.Atoi(os.Getenv("MOCK_PI_STARTUP_DELAY_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	turnDelay := time.Duration(0)
	if ms, _ := strconv.Atoi(os.Getenv("MOCK_PI_TURN_DELAY_MS")); ms > 0 {
		turnDelay = time.Duration(ms) * time.Millisecond
	}
	callBridge := os.Getenv("MOCK_PI_CALL_BRIDGE") == "1"
	bridgeURL := os.Getenv("PI_TAVERN_BRIDGE_URL")
	bridgeToken := os.Getenv("PI_TAVERN_BRIDGE_TOKEN")

	var outMu sync.Mutex
	emit := func(v any) {
		b, _ := json.Marshal(v)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	var (
		turnMu        sync.Mutex
		abortCh       chan struct{}
		ignoreAbort   bool
		currentModel  = "qa/mock-model"
	)

	bridgeCall := func(path string, body any) (map[string]any, error) {
		var rdr io.Reader
		method := http.MethodGet
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
			method = http.MethodPost
		}
		req, err := http.NewRequest(method, bridgeURL+path, rdr)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bridgeToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("bridge %s status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, err
		}
		return out, nil
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req map[string]any
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		id, _ := req["id"].(string)
		typ, _ := req["type"].(string)
		switch typ {
		case "new_session", "set_auto_compaction", "set_auto_retry", "set_thinking_level":
			emit(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{}})
		case "set_model":
			prov, _ := req["provider"].(string)
			mid, _ := req["modelId"].(string)
			currentModel = prov + "/" + mid
			emit(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{}})
		case "get_available_models":
			emit(map[string]any{
				"id": id, "type": "response", "command": typ, "success": true,
				"data": map[string]any{
					"models": []map[string]any{
						{"provider": "qa", "id": "mock-model", "name": "Mock Model", "contextWindow": 8192},
					},
				},
			})
		case "get_state":
			prov, mid := splitProviderModel(currentModel)
			emit(map[string]any{
				"id": id, "type": "response", "command": typ, "success": true,
				"data": map[string]any{
					"model": map[string]any{"provider": prov, "id": mid, "api": "openai-completions"},
				},
			})
		case "abort":
			turnMu.Lock()
			ch := abortCh
			ign := ignoreAbort
			turnMu.Unlock()
			emit(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{}})
			if !ign && ch != nil {
				select {
				case <-ch:
				default:
					close(ch)
				}
			}
		case "prompt":
			msg, _ := req["message"].(string)
			ch := make(chan struct{})
			ign := strings.Contains(msg, "__IGNORE_ABORT__")
			turnMu.Lock()
			abortCh = ch
			ignoreAbort = ign
			turnMu.Unlock()

			emit(map[string]any{"id": id, "type": "response", "command": "prompt", "success": true, "data": map[string]any{}})

			go func(promptMsg string, cancelCh chan struct{}, hangOnAbort bool) {
				var replyParts []string
				replyParts = append(replyParts, fmt.Sprintf("pid=%d", os.Getpid()))
				if callBridge && bridgeURL != "" {
					if tc, err := bridgeCall("/turn-context", nil); err == nil {
						sp, _ := tc["systemPrompt"].(string)
						tail, _ := tc["tailContext"].(string)
						replyParts = append(replyParts, "sys="+sp, "tail="+tail)
					} else {
						replyParts = append(replyParts, "ctxErr="+err.Error())
					}
					if app, err := bridgeCall("/tool/approval", map[string]any{
						"toolName": "card_lore", "toolCallId": "c-1", "input": map[string]any{"query": promptMsg},
					}); err != nil || app["allowed"] != true {
						replyParts = append(replyParts, "approval=denied")
					} else if toolOut, err := bridgeCall("/tool/card_lore", map[string]any{
						"callId": "c-1", "query": promptMsg,
					}); err == nil {
						resStr, _ := toolOut["result"].(string)
						replyParts = append(replyParts, "lore="+resStr)
					} else {
						replyParts = append(replyParts, "toolErr="+err.Error())
					}
				}
				replyParts = append(replyParts, "msg="+promptMsg)

				delay := turnDelay
				if hangOnAbort {
					delay = 30 * time.Second
				}
				if delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-timer.C:
					case <-cancelCh:
						timer.Stop()
						emit(map[string]any{"type": "agent_settled", "aborted": true})
						return
					}
				}
				text := strings.Join(replyParts, "|")
				emit(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
				emit(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type": "text_delta", "delta": text,
					},
				})
				emit(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":       "assistant",
						"stopReason": "stop",
						"content":    []map[string]any{{"type": "text", "text": text}},
					},
				})
				emit(map[string]any{"type": "agent_settled", "aborted": false})
			}(msg, ch, ign)
		default:
			emit(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{}})
		}
	}
}

func setupMockPiClient(t testing.TB, startupDelay, turnDelay time.Duration, callBridge bool) *Client {
	t.Helper()
	t.Setenv(EnvPiRuntimeDir, "")
	t.Setenv(EnvPiBin, os.Args[0])
	t.Setenv("PI_TAVERN_MOCK_PI", "1")
	t.Setenv("MOCK_PI_STARTUP_DELAY_MS", strconv.Itoa(int(startupDelay.Milliseconds())))
	t.Setenv("MOCK_PI_TURN_DELAY_MS", strconv.Itoa(int(turnDelay.Milliseconds())))
	if callBridge {
		t.Setenv("MOCK_PI_CALL_BRIDGE", "1")
	} else {
		t.Setenv("MOCK_PI_CALL_BRIDGE", "0")
	}
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dir, "pi"))
	cli, err := NewClient(dir)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(cli.Close)
	return cli
}

func extractField(s, prefix string) string {
	for _, part := range strings.Split(s, "|") {
		if strings.HasPrefix(part, prefix) {
			return strings.TrimPrefix(part, prefix)
		}
	}
	return ""
}

func TestConcurrentRunTurnOverlaps(t *testing.T) {
	const turnDelay = 300 * time.Millisecond
	cli := setupMockPiClient(t, 0, turnDelay, false)

	var wg sync.WaitGroup
	results := make([]TurnResult, 2)
	errs := make([]error, 2)

	start := time.Now()
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			results[idx], errs[idx] = cli.RunTurn(ctx, TurnRequest{
				Model:       "qa/mock-model",
				UserMessage: fmt.Sprintf("session-%d", idx),
			})
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("turn %d failed: %v", i, err)
		}
	}
	if elapsed >= 2*turnDelay {
		t.Fatalf("concurrent RunTurn calls serialized: elapsed=%v (expected < %v)", elapsed, 2*turnDelay)
	}
	pid0 := extractField(results[0].FinalText, "pid=")
	pid1 := extractField(results[1].FinalText, "pid=")
	if pid0 == "" || pid1 == "" || pid0 == pid1 {
		t.Fatalf("expected two distinct worker processes, got pid0=%q pid1=%q", pid0, pid1)
	}
}

func TestGetStatusNonBlockingDuringStartupAndActiveTurn(t *testing.T) {
	cli := setupMockPiClient(t, 400*time.Millisecond, 400*time.Millisecond, false)

	// Warm initial metadata once (or let GetStatus resolve concurrently with cold start).
	turnDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "slow"})
		turnDone <- err
	}()

	// Poll GetStatus while worker is in cold startup sleep.
	time.Sleep(60 * time.Millisecond)
	t0 := time.Now()
	stStartup := cli.GetStatus(context.Background())
	dStartup := time.Since(t0)
	if !stStartup.Available {
		t.Fatalf("expected available during startup, got %+v", stStartup)
	}
	if dStartup >= 50*time.Millisecond {
		t.Fatalf("GetStatus blocked during cold startup: %v (want <50ms)", dStartup)
	}

	// Poll GetStatus again while worker is mid-turn.
	time.Sleep(450 * time.Millisecond)
	t1 := time.Now()
	stActive := cli.GetStatus(context.Background())
	dActive := time.Since(t1)
	if !stActive.Available || !stActive.Running {
		t.Fatalf("expected available+running during active turn, got %+v", stActive)
	}
	if dActive >= 50*time.Millisecond {
		t.Fatalf("GetStatus blocked during active turn: %v (want <50ms)", dActive)
	}

	if err := <-turnDone; err != nil {
		t.Fatalf("slow RunTurn failed: %v", err)
	}
}

func TestBridgeRoutingIsolationAcrossConcurrentTurns(t *testing.T) {
	cli := setupMockPiClient(t, 0, 150*time.Millisecond, true)

	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	results := make([]TurnResult, n)

	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wantSys := fmt.Sprintf("SYS-%d", idx)
			wantTail := fmt.Sprintf("TAIL-%d", idx)
			wantMsg := fmt.Sprintf("QUERY-%d", idx)
			wantLore := fmt.Sprintf("LORE-RESULT-%d", idx)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := cli.RunTurn(ctx, TurnRequest{
				Model:        "qa/mock-model",
				SystemPrompt: wantSys,
				TailContext:  wantTail,
				UserMessage:  wantMsg,
				Handlers: ToolHandlers{
					OnCardLore: func(query string) (string, error) {
						if query != wantMsg {
							return "", fmt.Errorf("cross-talk: worker %d handler got query %q (want %q)", idx, query, wantMsg)
						}
						return wantLore, nil
					},
				},
			})
			results[idx] = res
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("turn %d failed: %v", i, errs[i])
		}
		got := results[i].FinalText
		if extractField(got, "sys=") != fmt.Sprintf("SYS-%d", i) {
			t.Fatalf("turn %d got wrong systemPrompt: %q", i, got)
		}
		if extractField(got, "tail=") != fmt.Sprintf("TAIL-%d", i) {
			t.Fatalf("turn %d got wrong tailContext: %q", i, got)
		}
		if extractField(got, "lore=") != fmt.Sprintf("LORE-RESULT-%d", i) {
			t.Fatalf("turn %d got wrong tool result: %q", i, got)
		}
	}
}

func TestCancelOneTurnDoesNotDisruptOtherConcurrentTurn(t *testing.T) {
	cli := setupMockPiClient(t, 0, 350*time.Millisecond, true)

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	doneA := make(chan error, 1)
	go func() {
		_, err := cli.RunTurn(ctxA, TurnRequest{
			Model:        "qa/mock-model",
			SystemPrompt: "SYS-A",
			UserMessage:  "turn-A-__IGNORE_ABORT__",
			Handlers: ToolHandlers{
				OnCardLore: func(q string) (string, error) { return "LORE-A", nil },
			},
		})
		doneA <- err
	}()

	doneB := make(chan TurnResult, 1)
	errB := make(chan error, 1)
	go func() {
		ctxB, cancelB := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelB()
		res, err := cli.RunTurn(ctxB, TurnRequest{
			Model:        "qa/mock-model",
			SystemPrompt: "SYS-B",
			UserMessage:  "turn-B-ok",
			Handlers: ToolHandlers{
				OnCardLore: func(q string) (string, error) { return "LORE-B", nil },
			},
		})
		doneB <- res
		errB <- err
	}()

	time.Sleep(80 * time.Millisecond)
	cancelA()

	if err := <-errB; err != nil {
		t.Fatalf("turn B should succeed undisturbed when turn A is cancelled/killed, got: %v", err)
	}
	resB := <-doneB
	if extractField(resB.FinalText, "sys=") != "SYS-B" || extractField(resB.FinalText, "lore=") != "LORE-B" {
		t.Fatalf("turn B unexpected output: %q", resB.FinalText)
	}

	select {
	case errA := <-doneA:
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("turn A expected context.Canceled, got %v", errA)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled turn A did not return after abort drain timeout")
	}
}

func TestPoolBoundAndContextCancelWhileWaiting(t *testing.T) {
	cli := setupMockPiClient(t, 0, 250*time.Millisecond, false)
	cli.maxWorkers = 2

	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: fmt.Sprintf("busy-%d", idx)}); err != nil {
				t.Errorf("busy turn %d failed: %v", idx, err)
			}
		}(i)
	}

	// Wait until both pool slots are occupied.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cli.poolMu.Lock()
		occupied := len(cli.workers) + cli.inFlightSpawns
		cli.poolMu.Unlock()
		if occupied == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 3rd caller cancels while waiting for a slot.
	waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err := cli.RunTurn(waitCtx, TurnRequest{Model: "qa/mock-model", UserMessage: "waiter-timeout"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded while waiting on full pool, got %v", err)
	}

	// 4th caller waits for a freed worker and succeeds.
	okCtx, okCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer okCancel()
	res, err := cli.RunTurn(okCtx, TurnRequest{Model: "qa/mock-model", UserMessage: "after-free"})
	if err != nil {
		t.Fatalf("4th caller should succeed after worker freed: %v", err)
	}
	if !strings.Contains(res.FinalText, "msg=after-free") {
		t.Fatalf("unexpected 4th caller output: %q", res.FinalText)
	}
	wg.Wait()

	cli.poolMu.Lock()
	count := len(cli.workers)
	cli.poolMu.Unlock()
	if count > 2 {
		t.Fatalf("pool exceeded maxWorkers=2: got %d", count)
	}
}

func TestIdleWorkerEvictionSetSourcePolicyFingerprintAndClose(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()
	cli := setupMockPiClient(t, 0, 10*time.Millisecond, false)
	cli.idleTimeout = 100 * time.Millisecond

	ctx := context.Background()
	res1, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "one"})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	pid1 := extractField(res1.FinalText, "pid=")
	if st := cli.GetStatus(ctx); !st.Running {
		t.Fatalf("expected running after turn 1, got %+v", st)
	}

	// Immediate reuse should hit the same idle worker PID.
	res2, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "two"})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if pid2 := extractField(res2.FinalText, "pid="); pid2 != pid1 {
		t.Fatalf("expected idle worker reuse: pid1=%q pid2=%q", pid1, pid2)
	}

	// Wait past idle timeout -> worker should be evicted cleanly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !cli.GetStatus(ctx).Running {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cli.GetStatus(ctx).Running {
		t.Fatal("idle worker was not evicted after idleTimeout")
	}

	// New turn spawns a fresh worker with a new PID.
	cli.idleTimeout = 10 * time.Second
	res3, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "three"})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	pid3 := extractField(res3.FinalText, "pid=")
	if pid3 == pid1 {
		t.Fatalf("expected fresh worker after idle eviction, got same pid %q", pid3)
	}

	// Resource fingerprint change (models.json mutation) recycles the idle worker.
	agentDir := os.Getenv("PI_CODING_AGENT_DIR")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(`{"providers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res4, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "four"})
	if err != nil {
		t.Fatalf("turn 4 after fingerprint change: %v", err)
	}
	pid4 := extractField(res4.FinalText, "pid=")
	if pid4 == pid3 {
		t.Fatalf("expected worker recycle after fingerprint change, got same pid %q", pid4)
	}

	// SetSourcePolicy stops all pooled workers cleanly.
	cli.SetSourcePolicy(SourcePolicy{AllowPackaged: false, Preference: "external"})
	cli.poolMu.Lock()
	remainingAfterPolicy := len(cli.workers)
	cli.poolMu.Unlock()
	if remainingAfterPolicy != 0 {
		t.Fatalf("SetSourcePolicy left %d pooled workers running", remainingAfterPolicy)
	}

	// Spawn a worker again then Close() and verify clean shutdown & idempotency.
	if _, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "five"}); err != nil {
		t.Fatalf("turn 5: %v", err)
	}
	cli.Close()
	cli.Close() // idempotent

	cli.poolMu.Lock()
	remainingAfterClose := len(cli.workers)
	cli.poolMu.Unlock()
	if remainingAfterClose != 0 {
		t.Fatalf("Close left %d pooled workers", remainingAfterClose)
	}

	// Allow HTTP server goroutines to wind down and verify no runaway goroutine leak.
	time.Sleep(100 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+6 {
		t.Fatalf("potential goroutine leak after Close: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// A caller queued behind a full pool must reload runtime resources after it
// wakes up. Reusing the busy worker's old fingerprint would let a resource
// revoked while the caller waited keep running for the queued turn.
func TestQueuedWaiterReloadsFingerprintAfterResourceChange(t *testing.T) {
	cli := setupMockPiClient(t, 0, 300*time.Millisecond, false)
	cli.maxWorkers = 1

	resultA := make(chan TurnResult, 1)
	errA := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "turn-A"})
		resultA <- res
		errA <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		cli.poolMu.Lock()
		busy := len(cli.workers) == 1 && cli.workers[0].busy
		cli.poolMu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn A never occupied the only pool slot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	resultB := make(chan TurnResult, 1)
	errB := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "turn-B"})
		resultB <- res
		errB <- err
	}()

	for {
		cli.poolMu.Lock()
		waiting := len(cli.waiters) == 1
		cli.poolMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn B never queued behind the full pool")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Mutate a fingerprinted runtime file while turn B is still waiting.
	agentDir := os.Getenv("PI_CODING_AGENT_DIR")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(`{"providers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := <-errA; err != nil {
		t.Fatalf("turn A failed: %v", err)
	}
	resA := <-resultA
	if err := <-errB; err != nil {
		t.Fatalf("turn B failed: %v", err)
	}
	resB := <-resultB

	pidA := extractField(resA.FinalText, "pid=")
	pidB := extractField(resB.FinalText, "pid=")
	if pidA == "" || pidB == "" {
		t.Fatalf("missing pids: pidA=%q pidB=%q", pidA, pidB)
	}
	if pidA == pidB {
		t.Fatalf("queued turn reused a worker whose fingerprint changed while it waited: pid=%q", pidA)
	}
}

func TestVerifyNodeVersionCachingAndPerRootValidationDedup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is unix-only")
	}
	ResetRuntimeValidationCache()
	t.Cleanup(ResetRuntimeValidationCache)

	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "count.txt")
	nodeScript := filepath.Join(tmp, "fake-node")
	script := fmt.Sprintf("#!/bin/sh\necho x >> %q\necho v22.21.0\n", counterFile)
	if err := os.WriteFile(nodeScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	src := PiSource{
		Kind:        "bundled",
		Bin:         nodeScript,
		NodeVersion: "22.21.0",
		manifestSHA: "digest-abc",
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := verifyNodeVersion(context.Background(), src); err != nil {
				t.Errorf("verifyNodeVersion failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// Subsequent call must hit cache without executing the script again.
	if err := verifyNodeVersion(context.Background(), src); err != nil {
		t.Fatalf("cached verifyNodeVersion failed: %v", err)
	}
	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected verifyNodeVersion to execute once (cached+deduped), ran %d times", len(lines))
	}

	// Verify concurrent resolveBundledSource calls on two distinct roots succeed in parallel.
	rt1 := writeSyntheticRuntime(t)
	rt2 := writeSyntheticRuntime(t)
	var vwg sync.WaitGroup
	var okCount atomic.Int32
	for _, root := range []string{rt1.root, rt1.root, rt2.root, rt2.root} {
		vwg.Add(1)
		go func(r string) {
			defer vwg.Done()
			if s, err := resolveBundledSource(r); err != nil || s.Kind != "bundled" {
				t.Errorf("resolveBundledSource(%s): %v", r, err)
				return
			}
			okCount.Add(1)
		}(root)
	}
	vwg.Wait()
	if okCount.Load() != 4 {
		t.Fatalf("expected all 4 concurrent resolveBundledSource calls to succeed, got %d", okCount.Load())
	}
}

func BenchmarkConcurrentRunTurnPool(b *testing.B) {
	for _, workers := range []int{1, 4} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			cli := setupMockPiClient(b, 0, 40*time.Millisecond, true)
			cli.maxWorkers = workers
			b.SetParallelism(4)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					i++
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					_, err := cli.RunTurn(ctx, TurnRequest{
						Model:        "qa/mock-model",
						SystemPrompt: "bench",
						UserMessage:  fmt.Sprintf("req-%d", i),
						Handlers: ToolHandlers{
							OnCardLore: func(q string) (string, error) { return "ok:" + q, nil },
						},
					})
					cancel()
					if err != nil {
						b.Fatalf("RunTurn: %v", err)
					}
				}
			})
		})
	}
}
