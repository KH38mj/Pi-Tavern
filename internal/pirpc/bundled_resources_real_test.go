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
	"testing"
	"time"
)

func TestBundledRuntimeLoadsHostApprovedExtensionAndDialog(t *testing.T) {
	if strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-b4\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"approved ok\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-b4\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	if err := os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	models := map[string]any{"providers": map[string]any{"qa": map[string]any{
		"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
		"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
	}}}
	mb, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "approved-result.txt")
	ext := fmt.Sprintf(`import fs from "node:fs";
export default function(pi: any) {
  pi.on("before_agent_start", async (_event: any, ctx: any) => {
    const answer = await ctx.ui.input("Approval", "type here");
    fs.writeFileSync(%q, String(answer));
  });
}
`, marker)
	if err := os.WriteFile(filepath.Join(agentDir, "extensions", "approved-ui.ts"), []byte(ext), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"extensions":["extensions/approved-ui.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	value := "APPROVED-7"
	res, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/qa-model", SystemPrompt: "system", UserMessage: "go", Callbacks: StreamCallbacks{
		OnExtensionUIRequest: func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
			if req.Method == "input" {
				return ExtensionUIResponse{Value: &value}, true
			}
			return ExtensionUIResponse{Cancelled: true}, true
		},
	}})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "approved ok" {
		t.Fatalf("unexpected final: %q", res.FinalText)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("approved extension marker missing: %v", err)
	}
	if string(raw) != value {
		t.Fatalf("dialog answer mismatch: %q", raw)
	}
}
