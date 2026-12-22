package pirpc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A non-reasoning model acknowledges the command but Pi clamps it to off.
// External Pi cannot use the managed wire override: don't silently spend a turn.
func TestExternalPiRejectsClampedThinkingBeforePrompt(t *testing.T) {
	if os.Getenv(EnvPiBin) == "" || os.Getenv(EnvPiRuntimeDir) != "" {
		t.Skip("requires isolated external Pi launcher")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"test","object":"chat.completion.chunk","model":"plain","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	fixture := fmt.Sprintf(`{"providers":{"qa":{"baseUrl":"%s/v1","api":"openai-completions","apiKey":"fixture","models":[{"id":"plain","name":"Plain","reasoning":false}]}}}`, server.URL)
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	req := TurnRequest{Model: "qa/plain", UserMessage: "test", ThinkingLevel: "high"}
	if _, err := cli.RunTurn(ctx, req); err == nil || !strings.Contains(err.Error(), "思考强度") || calls.Load() != 0 {
		t.Fatalf("clamp: err=%v calls=%d", err, calls.Load())
	}
	req.ThinkingLevel = ""
	if _, err := cli.RunTurn(ctx, req); err != nil || calls.Load() != 1 {
		t.Fatalf("default: err=%v calls=%d", err, calls.Load())
	}
}
