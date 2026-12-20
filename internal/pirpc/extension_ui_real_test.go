package pirpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRealPiExtensionUIDialogs exercises select/confirm/input/editor,
// notification delivery, user cancel and Pi-side timeout against a real Pi
// process. It is opt-in via PI_TAVERN_PI_BIN until the bundled launcher enables
// explicitly approved extensions (B4).
func TestRealPiExtensionUIDialogs(t *testing.T) {
	if strings.TrimSpace(os.Getenv(EnvPiBin)) == "" {
		t.Skip("PI_TAVERN_PI_BIN not set")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-ui\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ui done\"},\"finish_reason\":null}]}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-ui\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "agent")
	if err := os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	models := map[string]any{"providers": map[string]any{"qa": map[string]any{
		"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
		"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
	}}}
	mb, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "ui-results.json")
	ext := fmt.Sprintf(`import fs from "node:fs";
export default function(pi: any) {
  pi.on("before_agent_start", async (_event: any, ctx: any) => {
    const sel = await ctx.ui.select("Pick one", ["A", "B"]);
    const conf = await ctx.ui.confirm("Proceed?", "Confirmation message");
    const inp = await ctx.ui.input("Name", "placeholder");
    const edit = await ctx.ui.editor("Edit", "line1\nline2");
    const cancelled = await ctx.ui.select("Cancel me", ["Yes", "No"]);
    const timed = await ctx.ui.input("Timed", "should time out", { timeout: 120 });
    ctx.ui.notify("ui-notify-done", "info");
    fs.writeFileSync(%q, JSON.stringify({
      sel, conf, inp, edit,
      cancelled: cancelled === undefined ? "__undefined__" : cancelled,
      timed: timed === undefined ? "__undefined__" : timed,
    }));
  });
}
`, marker)
	if err := os.WriteFile(filepath.Join(agentDir, "extensions", "ui-probe.ts"), []byte(ext), 0o644); err != nil {
		t.Fatal(err)
	}

	cli, err := NewClient(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	var mu sync.Mutex
	var seen []ExtensionUIRequest
	var notifies []ExtensionUIRequest
	releaseTimed := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	res, err := cli.RunTurn(ctx, TurnRequest{
		Model: "qa/qa-model", SystemPrompt: "system", UserMessage: "go",
		Callbacks: StreamCallbacks{OnExtensionUIRequest: func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
			mu.Lock()
			seen = append(seen, req)
			mu.Unlock()
			if !req.IsDialog() {
				mu.Lock()
				notifies = append(notifies, req)
				mu.Unlock()
				return ExtensionUIResponse{}, true
			}
			str := func(v string) *string { return &v }
			boolp := func(v bool) *bool { return &v }
			switch req.Title {
			case "Pick one":
				return ExtensionUIResponse{Value: str("B")}, true
			case "Proceed?":
				return ExtensionUIResponse{Confirmed: boolp(true)}, true
			case "Name":
				return ExtensionUIResponse{Value: str("输入文本")}, true
			case "Edit":
				return ExtensionUIResponse{Value: str("edited text")}, true
			case "Cancel me":
				return ExtensionUIResponse{Cancelled: true}, true
			case "Timed":
				<-releaseTimed
				return ExtensionUIResponse{Value: str("late-answer")}, true
			default:
				return ExtensionUIResponse{Cancelled: true}, true
			}
		}},
	})
	if err != nil {
		close(releaseTimed)
		t.Fatalf("RunTurn: %v (seen=%v)", err, seen)
	}
	// Release the timed answer after the turn is done; it must not leak to a later request.
	close(releaseTimed)
	if res.FinalText != "ui done" {
		t.Fatalf("unexpected final text: %q err=%v", res.FinalText, err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("extension marker missing: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("bad marker %q: %v", raw, err)
	}
	if got["sel"] != "B" || got["conf"] != true || got["inp"] != "输入文本" || got["edit"] != "edited text" {
		t.Fatalf("dialog answers not delivered: %v", got)
	}
	if got["cancelled"] != "__undefined__" {
		t.Fatalf("cancelled dialog should resolve undefined, got %v", got["cancelled"])
	}
	if got["timed"] != "__undefined__" {
		t.Fatalf("timed-out dialog should auto-resolve undefined, got %v", got["timed"])
	}
	mu.Lock()
	defer mu.Unlock()
	methods := map[string]bool{}
	ids := map[string]bool{}
	for _, r := range seen {
		methods[r.Method] = true
		if r.ID != "" {
			if ids[r.ID] {
				t.Fatalf("duplicate extension ui id %q", r.ID)
			}
			ids[r.ID] = true
		}
	}
	for _, m := range []string{"select", "confirm", "input", "editor", "notify"} {
		if !methods[m] {
			t.Fatalf("missing ui method %q in %v", m, seen)
		}
	}
	if len(notifies) == 0 {
		t.Fatalf("notify callback not observed")
	}
}
