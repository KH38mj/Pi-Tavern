//go:build w9eval

package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func pickLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startW9EvalSubprocess(
	t *testing.T,
	binPath string,
	dataDir string,
	evalToken string,
	meterURL string,
	meterToken string,
) (baseURL string, stop func()) {
	t.Helper()
	port := pickLoopbackPort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	cmd := exec.Command(binPath, "--data-dir", dataDir, "--web", addr)
	// This test explicitly verifies Direct HTTP cross-process metering; strip
	// PI_TAVERN_PI_RUNTIME from the child env and pair with RuntimeMode="direct"
	// so host bundled-Pi environments never divert the test away from direct mode.
	baseEnv := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PI_TAVERN_PI_RUNTIME=") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	cmd.Env = append(baseEnv,
		fmt.Sprintf("%s=%s", envW9EvalToken, evalToken),
		fmt.Sprintf("%s=%s", envW9MeterURL, meterURL),
		fmt.Sprintf("%s=%s", envW9MeterToken, meterToken),
		"PI_OFFLINE=1",
	)
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pi-tavern subprocess: %v", err)
	}

	stopFn := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}

	url := "http://" + addr
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url + "/api/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return url, stopFn
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	stopFn()
	t.Fatalf("pi-tavern subprocess failed health check; stderr=%s", stderrBuf.String())
	return "", nil
}

func seedIsolatedSubprocessDataDir(t *testing.T, dataDir string, upstreamURL string) string {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cardDir := filepath.Join(dataDir, "cards")
	if err := os.MkdirAll(cardDir, 0755); err != nil {
		t.Fatalf("mkdir cards: %v", err)
	}
	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "W9跨进程测试卡",
			"description": "用于验证跨进程批次预算隔离的合成角色。",
			"first_mes":   "开场白。",
		},
	})
	if err := os.WriteFile(filepath.Join(cardDir, "card.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:         "direct",
		ProviderType:        "openai",
		BaseURL:             upstreamURL + "/v1",
		APIKey:              "sk-w9-cross-proc-synthetic",
		DefaultModel:        "mock-model",
		UserName:            "Tester",
		Temperature:         0.1,
		IdleRollupEnabled:   false,
		MagicContextEnabled: false,
		CacheTTLSeconds:     86400,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "s-cross-proc", summaries[0].ID, "跨进程测试局", "开场白。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess.ID
}

func TestW9CrossProcessTwoInstancesBatchCapAndRace(t *testing.T) {
	const (
		evalToken  = "w9-cross-proc-eval-token-0123456789"
		meterToken = "w9-cross-proc-meter-token-0123456789"
	)

	// Build a single `-tags w9eval` binary in a temp directory for 2 independent OS processes.
	tmpDir := t.TempDir()
	binName := "pi-tavern-w9eval"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	buildCmd := exec.Command("go", "build", "-tags", "w9eval", "-o", binPath, "./cmd/pi-tavern")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build -tags w9eval failed: %v\n%s", err, string(out))
	}

	var receiverHits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		receiverHits.Add(1)
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"跨进程测试回复。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":12,"total_tokens":92}}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer receiver.Close()

	meterHandler, err := agent.NewW9BatchMeterServer(meterToken)
	if err != nil {
		t.Fatalf("NewW9BatchMeterServer: %v", err)
	}
	maxUSD := 1.0
	if err := meterHandler.RegisterBatch(agent.W9BatchMeterSpec{
		BatchID:      "cross-proc-cap-2",
		PricingMode:  agent.W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 2,
		MaxBatchUSD:  &maxUSD,
	}); err != nil {
		t.Fatalf("RegisterBatch(cross-proc-cap-2): %v", err)
	}
	if err := meterHandler.RegisterBatch(agent.W9BatchMeterSpec{
		BatchID:      "cross-proc-race-1",
		PricingMode:  agent.W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 1,
		MaxBatchUSD:  &maxUSD,
	}); err != nil {
		t.Fatalf("RegisterBatch(cross-proc-race-1): %v", err)
	}
	meterSrv := httptest.NewServer(meterHandler)
	defer meterSrv.Close()

	// Seed 2 completely independent isolated data directories and launch 2 independent OS processes.
	dir1 := filepath.Join(tmpDir, "proc1")
	dir2 := filepath.Join(tmpDir, "proc2")
	sid1 := seedIsolatedSubprocessDataDir(t, dir1, receiver.URL)
	sid2 := seedIsolatedSubprocessDataDir(t, dir2, receiver.URL)

	url1, stop1 := startW9EvalSubprocess(t, binPath, dir1, evalToken, meterSrv.URL, meterToken)
	defer stop1()
	url2, stop2 := startW9EvalSubprocess(t, binPath, dir2, evalToken, meterSrv.URL, meterToken)
	defer stop2()

	makeBudgetHeader := func(batchID string, maxBatch int) string {
		b, _ := json.Marshal(map[string]any{
			"batch_id": batchID,
			"caps": map[string]any{
				"max_logical_steps":          4,
				"max_question_http_attempts": 4,
				"max_batch_http_attempts":    maxBatch,
				"max_batch_synthetic_usd":    1.0,
			},
			"price": map[string]any{
				"version":                     "w9-6-cross-proc-v1",
				"pricing_mode":                agent.W9PricingModeSyntheticRehearsal,
				"input_per_million_usd":       1.0,
				"output_per_million_usd":      2.0,
				"cache_read_per_million_usd":  0.5,
				"cache_write_per_million_usd": 1.25,
				"surcharge_max_usd":           0.0,
				"require_cost_bound":          true,
			},
			"bound": map[string]any{
				"max_input_tokens":  10000,
				"max_output_tokens": 1000,
				"max_prefix_tokens": 1000,
			},
		})
		return string(b)
	}

	// Part A: Process 1 exhausts the shared 2-packet batch cap; Process 2 MUST send 0 packets!
	hdrCap2 := map[string][]string{
		headerW9EvalToken:  {evalToken},
		headerW9EvalGroup:  {string(agent.RecallGroupC)},
		headerW9EvalBudget: {makeBudgetHeader("cross-proc-cap-2", 2)},
	}
	res1 := postW9ChatStream(t, url1, map[string]any{"sessionId": sid1, "content": "第一句", "model": "mock-model"}, hdrCap2)
	if res1.StatusCode != http.StatusOK || !res1.HasDone {
		t.Fatalf("proc1 turn1 expected done, got %+v", res1)
	}
	res2 := postW9ChatStream(t, url1, map[string]any{"sessionId": sid1, "content": "第二句", "model": "mock-model"}, hdrCap2)
	if res2.StatusCode != http.StatusOK || !res2.HasDone {
		t.Fatalf("proc1 turn2 expected done, got %+v", res2)
	}
	hitsBeforeProc2 := receiverHits.Load()
	if hitsBeforeProc2 != 2 {
		t.Fatalf("expected 2 receiver hits after proc1 exhausted cap=2, got %d", hitsBeforeProc2)
	}

	resProc2 := postW9ChatStream(t, url2, map[string]any{"sessionId": sid2, "content": "进程二尝试", "model": "mock-model"}, hdrCap2)
	if resProc2.HasDone || !resProc2.HasError {
		t.Fatalf("proc2 expected budget error after proc1 exhausted cap, got %+v", resProc2)
	}
	if got := receiverHits.Load(); got != hitsBeforeProc2 {
		t.Fatalf("proc2 MUST send 0 packets after cap exhaustion; receiver hits went from %d to %d", hitsBeforeProc2, got)
	}
	snapCap2, _ := meterHandler.Snapshot("cross-proc-cap-2")
	if snapCap2.ReservedHTTP != 2 || snapCap2.SettledCount != 2 || snapCap2.DuplicateSettleCalls != 0 {
		t.Fatalf("unexpected cap-2 meter snapshot: %+v", snapCap2)
	}

	// Part B: Concurrent race across Process 1 & Process 2 for a single remaining slot (cap=1) -> strictly 1 winner!
	hitsBeforeRace := receiverHits.Load()
	hdrRace := map[string][]string{
		headerW9EvalToken:  {evalToken},
		headerW9EvalGroup:  {string(agent.RecallGroupC)},
		headerW9EvalBudget: {makeBudgetHeader("cross-proc-race-1", 1)},
	}
	var wg sync.WaitGroup
	var doneCount atomic.Int32
	var errCount atomic.Int32
	start := make(chan struct{})
	runOne := func(targetURL, sid string) {
		defer wg.Done()
		<-start
		r := postW9ChatStream(t, targetURL, map[string]any{"sessionId": sid, "content": "并发争最后一个名额", "model": "mock-model"}, hdrRace)
		if r.HasDone {
			doneCount.Add(1)
		}
		if r.HasError {
			errCount.Add(1)
		}
	}
	wg.Add(2)
	go runOne(url1, sid1)
	go runOne(url2, sid2)
	close(start)
	wg.Wait()

	if doneCount.Load() != 1 || errCount.Load() != 1 {
		t.Fatalf("expected strictly 1 winner and 1 blocked in cross-process race, got done=%d err=%d", doneCount.Load(), errCount.Load())
	}
	if delta := receiverHits.Load() - hitsBeforeRace; delta != 1 {
		t.Fatalf("expected strictly 1 outbound packet to receiver in cross-process race, got %d", delta)
	}
	snapRace, _ := meterHandler.Snapshot("cross-proc-race-1")
	if snapRace.ReservedHTTP != 1 || snapRace.SettledCount != 1 || snapRace.DuplicateSettleCalls != 0 {
		t.Fatalf("unexpected race-1 meter snapshot: %+v", snapRace)
	}
}
