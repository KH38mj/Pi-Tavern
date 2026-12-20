package pirpc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealProcessCancelTimeoutDestroysIsolatedInstance exercises the real
// bundled Node/Pi process when Pi's event loop stops answering an abort. It is
// opt-in via PI_TAVERN_PI_RUNTIME so normal unit runs stay hermetic.
func TestRealProcessCancelTimeoutDestroysIsolatedInstance(t *testing.T) {
	if strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) != "" {
		t.Skip("bundled runtime currently passes --no-extensions; run this timeout probe against external Pi via PI_TAVERN_PI_BIN")
	}
	if strings.TrimSpace(os.Getenv(EnvPiBin)) == "" {
		t.Skip("PI_TAVERN_PI_BIN not set")
	}
	tmp := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(tmp, "pi"))
	agentDir := filepath.Join(tmp, "pi")
	if err := os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755); err != nil {
		t.Fatalf("mkdir agent extensions: %v", err)
	}
	models := `{"providers":{"qa":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai-completions","apiKey":"fixture-only-no-real-key","models":[{"id":"qa-model","name":"QA Model"}]}}}`
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0o644); err != nil {
		t.Fatalf("write models fixture: %v", err)
	}
	marker := filepath.Join(tmp, "hang.marker")
	ext := fmt.Sprintf(`import fs from "node:fs";
export default function(pi: any) {
  pi.on("before_agent_start", async () => {
    if (!fs.existsSync(%q)) {
      fs.writeFileSync(%q, "1");
      setTimeout(() => { const end = Date.now() + 60000; while (Date.now() < end) {} }, 30);
    }
  });
}
`, marker, marker)
	if err := os.WriteFile(filepath.Join(agentDir, "extensions", "hang.ts"), []byte(ext), 0o644); err != nil {
		t.Fatalf("write hanging extension: %v", err)
	}

	cli, err := NewClient(tmp)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cli.RunTurn(ctx, TurnRequest{
			Model: "qa/qa-model", SystemPrompt: "system", UserMessage: "first hang turn",
		})
		done <- err
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		}
		select {
		case err := <-done:
			cancel()
			t.Skipf("extension hook did not load or turn finished before ignore-abort setup (err=%v)", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("hanging extension never loaded")
		}
		time.Sleep(30 * time.Millisecond)
	}
	// Give the setTimeout busy loop time to block Pi's event loop after prompt acceptance.
	time.Sleep(500 * time.Millisecond)
	cli.procMu.Lock()
	oldCmd := cli.cmd
	cli.procMu.Unlock()
	if oldCmd == nil || oldCmd.Process == nil {
		cancel()
		t.Fatalf("expected a running Pi process before cancel")
	}
	oldPID := oldCmd.Process.Pid

	started := time.Now()
	cancel()
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(12 * time.Second):
		t.Fatalf("RunTurn did not return after cancellation timeout path")
	}
	elapsed := time.Since(started)
	if runErr == nil {
		t.Fatalf("expected canceled RunTurn error")
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", runErr)
	}
	if elapsed < 3*time.Second {
		t.Fatalf("cancel returned too quickly (%v); abort/drain timeout path was not exercised", elapsed)
	}
	if oldCmd.ProcessState == nil || !oldCmd.ProcessState.Exited() {
		t.Fatalf("old hung process was not destroyed: state=%v", oldCmd.ProcessState)
	}
	// A fresh turn/runtime call must spawn a new isolated process, not reuse the old one.
	modelsCtx, modelsCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer modelsCancel()
	list, active, err := cli.ListModels(modelsCtx)
	if err != nil {
		t.Fatalf("ListModels after forced process destruction: %v", err)
	}
	_ = active
	found := false
	for _, m := range list {
		if m.ID == "qa/qa-model" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fresh runtime did not restore fixture models: %+v", list)
	}
	cli.procMu.Lock()
	newCmd := cli.cmd
	cli.procMu.Unlock()
	if newCmd == nil || newCmd.Process == nil || newCmd.Process.Pid == oldPID {
		t.Fatalf("expected a fresh Pi process after forced destruction, old pid=%d", oldPID)
	}
}
