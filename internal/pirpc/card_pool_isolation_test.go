package pirpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func setupScopedMockClient(t *testing.T, agentDir string, turnDelay time.Duration, callBridge bool) *Client {
	t.Helper()
	t.Setenv(EnvPiRuntimeDir, "")
	t.Setenv(EnvPiBin, os.Args[0])
	t.Setenv("PI_TAVERN_MOCK_PI", "1")
	t.Setenv("MOCK_PI_STARTUP_DELAY_MS", "0")
	t.Setenv("MOCK_PI_TURN_DELAY_MS", strconv.Itoa(int(turnDelay.Milliseconds())))
	if callBridge {
		t.Setenv("MOCK_PI_CALL_BRIDGE", "1")
	} else {
		t.Setenv("MOCK_PI_CALL_BRIDGE", "0")
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(cli.Close)
	return cli
}

func writeCardGrantManifest(t *testing.T, agentDir string, grants string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"grants":[`+grants+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Two cards running concurrently on one client must land on separate workers
// with separate bridge tokens, approvals, scoped resources, and tool handlers.
func TestPooledWorkersIsolateCardBridgeRoutesApprovalAndHandlers(t *testing.T) {
	agentDir, _, skillA, skillB, _ := setupScopedAgentDir(t)
	writeCardGrantManifest(t, agentDir,
		`{"id":"grant-a","card_id":"card_a","card_version":"1.0","skills":["skills/alpha"]},`+
			`{"id":"grant-b","card_id":"card_b","card_version":"1.0","skills":["skills/beta"]}`)

	cli := setupScopedMockClient(t, agentDir, 600*time.Millisecond, true)
	scopeA := ResourceScope{CardID: "card_a", CardVersion: "1.0"}
	scopeB := ResourceScope{CardID: "card_b", CardVersion: "1.0"}
	approvalA, err := captureApprovalAt(agentDir, scopeA, time.Now)
	if err != nil || approvalA == nil {
		t.Fatalf("capture card_a approval: %v", err)
	}
	approvalB, err := captureApprovalAt(agentDir, scopeB, time.Now)
	if err != nil || approvalB == nil {
		t.Fatalf("capture card_b approval: %v", err)
	}

	type turnOut struct {
		res TurnResult
		err error
	}
	outA := make(chan turnOut, 1)
	outB := make(chan turnOut, 1)
	run := func(card, lore string, approval *ResourceApproval, out chan<- turnOut) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{
			CardID:           card,
			CardVersion:      "1.0",
			Model:            "qa/mock-model",
			SystemPrompt:     "SYS-" + card,
			UserMessage:      "QUERY-" + card,
			ResourceApproval: approval,
			Handlers: ToolHandlers{
				OnCardLore: func(string) (string, error) { return lore, nil },
				OnWorkspaceListCall: func(_ string, req workspace.ListRequest) (string, error) {
					return "list:" + card + ":" + req.Scope, nil
				},
			},
		})
		out <- turnOut{res: res, err: err}
	}
	go run("card_a", "LORE-A", approvalA, outA)
	go run("card_b", "LORE-B", approvalB, outB)

	findWorker := func(card string) *rpcWorker {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cli.poolMu.Lock()
			for _, w := range cli.workers {
				w.turnMu.RLock()
				ready := w.procScope.CardID == card && w.activeApproval != nil
				w.turnMu.RUnlock()
				if ready {
					cli.poolMu.Unlock()
					return w
				}
			}
			cli.poolMu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	wA := findWorker("card_a")
	wB := findWorker("card_b")
	if wA == nil || wB == nil {
		t.Fatalf("expected concurrent workers for both cards: wA=%v wB=%v", wA, wB)
	}
	if wA == wB || wA.bridgeToken == wB.bridgeToken {
		t.Fatalf("cards shared worker or bridge token: wA=%s wB=%s", wA.id, wB.id)
	}
	if len(wA.procResources.Skills) != 1 || wA.procResources.Skills[0] != skillA {
		t.Fatalf("card_a worker got wrong skills: %+v", wA.procResources.Skills)
	}
	if len(wB.procResources.Skills) != 1 || wB.procResources.Skills[0] != skillB {
		t.Fatalf("card_b worker got wrong skills: %+v", wB.procResources.Skills)
	}

	post := func(token, path string, payload map[string]any) (string, bool) {
		raw, _ := json.Marshal(payload)
		req, err := http.NewRequest(http.MethodPost, cli.bridgeURL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out struct {
			Result  string `json:"result"`
			IsError bool   `json:"isError"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out.Result, out.IsError
	}

	// Let the mock worker finish its own /tool/approval and /tool/card_lore calls
	// before revoking a grant mid-turn.
	time.Sleep(120 * time.Millisecond)

	if res, isErr := post(wA.bridgeToken, "/tool/skill_read", map[string]any{"name": "alpha_skill"}); isErr || !strings.Contains(res, "Alpha rules.") {
		t.Fatalf("card_a worker skill_read failed: isErr=%v res=%q", isErr, res)
	}
	if _, isErr := post(wA.bridgeToken, "/tool/skill_read", map[string]any{"name": "beta_skill"}); !isErr {
		t.Fatal("card_a worker read card_b skill")
	}
	if res, isErr := post(wB.bridgeToken, "/tool/skill_read", map[string]any{"name": "beta_skill"}); isErr || !strings.Contains(res, "Beta rules.") {
		t.Fatalf("card_b worker skill_read failed: isErr=%v res=%q", isErr, res)
	}
	if _, isErr := post(wB.bridgeToken, "/tool/skill_read", map[string]any{"name": "alpha_skill"}); !isErr {
		t.Fatal("card_b worker read card_a skill")
	}
	if res, isErr := post(wA.bridgeToken, "/tool/workspace_list", map[string]any{"scope": "workspace"}); isErr || res != "list:card_a:workspace" {
		t.Fatalf("card_a workspace_list routed wrong: isErr=%v res=%q", isErr, res)
	}
	if res, isErr := post(wB.bridgeToken, "/tool/workspace_list", map[string]any{"scope": "workspace"}); isErr || res != "list:card_b:workspace" {
		t.Fatalf("card_b workspace_list routed wrong: isErr=%v res=%q", isErr, res)
	}

	// Revoking card_a's grant must kill card_a's approval immediately without
	// touching card_b's approval on the same client.
	writeCardGrantManifest(t, agentDir, `{"id":"grant-b","card_id":"card_b","card_version":"1.0","skills":["skills/beta"]}`)
	if _, isErr := post(wA.bridgeToken, "/tool/skill_read", map[string]any{"name": "alpha_skill"}); !isErr {
		t.Fatal("revoked card_a grant still allowed skill_read")
	}
	if _, isErr := post(wA.bridgeToken, "/tool/workspace_list", map[string]any{"scope": "workspace"}); !isErr {
		t.Fatal("revoked card_a grant still allowed workspace_list")
	}
	if res, isErr := post(wB.bridgeToken, "/tool/skill_read", map[string]any{"name": "beta_skill"}); isErr || !strings.Contains(res, "Beta rules.") {
		t.Fatalf("card_b approval was revoked by card_a change: isErr=%v res=%q", isErr, res)
	}

	gotA := <-outA
	gotB := <-outB
	if gotA.err != nil || gotB.err != nil {
		t.Fatalf("turns failed: A=%v B=%v", gotA.err, gotB.err)
	}
	if extractField(gotA.res.FinalText, "sys=") != "SYS-card_a" || extractField(gotA.res.FinalText, "lore=") != "LORE-A" {
		t.Fatalf("card_a output crossed: %q", gotA.res.FinalText)
	}
	if extractField(gotB.res.FinalText, "sys=") != "SYS-card_b" || extractField(gotB.res.FinalText, "lore=") != "LORE-B" {
		t.Fatalf("card_b output crossed: %q", gotB.res.FinalText)
	}
}

// A queued turn for another card must never reuse the busy worker of a
// different card, even when the manifest bytes did not change while it waited.
func TestQueuedCardWaiterUsesOwnScopedWorker(t *testing.T) {
	agentDir, _, skillA, skillB, _ := setupScopedAgentDir(t)
	writeCardGrantManifest(t, agentDir,
		`{"id":"grant-a","card_id":"card_a","card_version":"1.0","skills":["skills/alpha"]},`+
			`{"id":"grant-b","card_id":"card_b","card_version":"1.0","skills":["skills/beta"]}`)

	cli := setupScopedMockClient(t, agentDir, 300*time.Millisecond, false)
	cli.maxWorkers = 1

	type turnOut struct {
		res TurnResult
		err error
	}
	outA := make(chan turnOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{CardID: "card_a", CardVersion: "1.0", Model: "qa/mock-model", UserMessage: "turn-A"})
		outA <- turnOut{res: res, err: err}
	}()
	waitForPool := func(desc string, pred func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !pred() {
			if time.Now().After(deadline) {
				t.Fatalf("%s", desc)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitForPool("turn A never occupied the only pool slot", func() bool {
		cli.poolMu.Lock()
		defer cli.poolMu.Unlock()
		return len(cli.workers) == 1 && cli.workers[0].busy && cli.workers[0].procScope.CardID == "card_a"
	})
	cli.poolMu.Lock()
	gotSkills := append([]string(nil), cli.workers[0].procResources.Skills...)
	cli.poolMu.Unlock()
	if len(gotSkills) != 1 || gotSkills[0] != skillA {
		t.Fatalf("card_a worker has wrong skills: %+v", gotSkills)
	}

	outB := make(chan turnOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{CardID: "card_b", CardVersion: "1.0", Model: "qa/mock-model", UserMessage: "turn-B"})
		outB <- turnOut{res: res, err: err}
	}()
	waitForPool("turn B never queued behind the full pool", func() bool {
		cli.poolMu.Lock()
		defer cli.poolMu.Unlock()
		return len(cli.waiters) == 1
	})

	gotA := <-outA
	gotB := <-outB
	if gotA.err != nil || gotB.err != nil {
		t.Fatalf("turns failed: A=%v B=%v", gotA.err, gotB.err)
	}
	pidA := extractField(gotA.res.FinalText, "pid=")
	pidB := extractField(gotB.res.FinalText, "pid=")
	if pidA == "" || pidB == "" || pidA == pidB {
		t.Fatalf("queued card_b turn reused card_a worker: pidA=%q pidB=%q", pidA, pidB)
	}

	cli.poolMu.Lock()
	defer cli.poolMu.Unlock()
	if len(cli.workers) != 1 {
		t.Fatalf("expected one idle worker after queued turn, got %d", len(cli.workers))
	}
	w := cli.workers[0]
	if w.procScope.CardID != "card_b" {
		t.Fatalf("queued worker has wrong scope: %+v", w.procScope)
	}
	if len(w.procResources.Skills) != 1 || w.procResources.Skills[0] != skillB {
		t.Fatalf("queued worker has wrong skills: %+v", w.procResources.Skills)
	}
}

// A queued turn for another card must reload its own scoped grants after it
// wakes up: a grant revoked while it waited may not be served by a worker that
// was spawned earlier for a different card.
func TestQueuedCardWaiterReloadsRevokedScopeGrant(t *testing.T) {
	agentDir, _, _, _, _ := setupScopedAgentDir(t)
	writeCardGrantManifest(t, agentDir,
		`{"id":"grant-a","card_id":"card_a","card_version":"1.0","skills":["skills/alpha"]},`+
			`{"id":"grant-b","card_id":"card_b","card_version":"1.0","skills":["skills/beta"]}`)

	cli := setupScopedMockClient(t, agentDir, 300*time.Millisecond, false)
	cli.maxWorkers = 1

	type turnOut struct {
		res TurnResult
		err error
	}
	outA := make(chan turnOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{CardID: "card_a", CardVersion: "1.0", Model: "qa/mock-model", UserMessage: "turn-A"})
		outA <- turnOut{res: res, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		cli.poolMu.Lock()
		busy := len(cli.workers) == 1 && cli.workers[0].busy && cli.workers[0].procScope.CardID == "card_a"
		cli.poolMu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn A never occupied the only pool slot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	outB := make(chan turnOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{CardID: "card_b", CardVersion: "1.0", Model: "qa/mock-model", UserMessage: "turn-B"})
		outB <- turnOut{res: res, err: err}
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

	// Revoke card_b's grant while its turn is still waiting for the pool slot.
	writeCardGrantManifest(t, agentDir, `{"id":"grant-a","card_id":"card_a","card_version":"1.0","skills":["skills/alpha"]}`)

	gotA := <-outA
	gotB := <-outB
	if gotA.err != nil || gotB.err != nil {
		t.Fatalf("turns failed: A=%v B=%v", gotA.err, gotB.err)
	}
	pidA := extractField(gotA.res.FinalText, "pid=")
	pidB := extractField(gotB.res.FinalText, "pid=")
	if pidA == "" || pidB == "" || pidA == pidB {
		t.Fatalf("queued card_b turn reused card_a worker: pidA=%q pidB=%q", pidA, pidB)
	}

	cli.poolMu.Lock()
	defer cli.poolMu.Unlock()
	if len(cli.workers) != 1 {
		t.Fatalf("expected one idle worker after queued turn, got %d", len(cli.workers))
	}
	w := cli.workers[0]
	if w.procScope.CardID != "card_b" {
		t.Fatalf("queued worker has wrong scope: %+v", w.procScope)
	}
	if len(w.procResources.Skills) != 0 {
		t.Fatalf("queued worker kept revoked card_b skills: %+v", w.procResources.Skills)
	}
}

func TestWorkerRefusesForeignTurnApprovalBeforeStart(t *testing.T) {
	dir, _, _, _, _ := setupScopedAgentDir(t)
	writeCardGrantManifest(t, dir, `{"id":"a","card_id":"a","skills":["skills/alpha"]}`)
	cli := setupScopedMockClient(t, dir, 0, false)
	a, err := captureApprovalAt(dir, ResourceScope{CardID: "a", SessionID: "first"}, time.Now)
	if err != nil || a == nil {
		t.Fatalf("fixture: %v", err)
	}
	for _, q := range []TurnRequest{{CardID: "b", SessionID: "first"}, {CardID: "a", SessionID: "second"}, {CardID: "a", CardVersion: "new", SessionID: "first"}} {
		q.Model, q.UserMessage, q.ResourceApproval = "qa/mock-model", "hello", a
		_, err = cli.RunTurn(context.Background(), q)
		if err == nil || !strings.Contains(err.Error(), "approval scope") || cli.workerSeq.Load() != 0 {
			t.Fatalf("foreign approval: err=%v starts=%d", err, cli.workerSeq.Load())
		}
	}
}
