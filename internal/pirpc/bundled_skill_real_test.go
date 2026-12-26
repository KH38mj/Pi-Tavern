package pirpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBundledRuntimeLoadsApprovedSkillOnDemand(t *testing.T) {
	if strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	var mu sync.Mutex
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(raw))
		n := len(requests)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-skill\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_skill\",\"type\":\"function\",\"function\":{\"name\":\"skill_read\",\"arguments\":\"{\\\"name\\\":\\\"settlement\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-skill\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-skill\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"skill loaded\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-skill\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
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
	skillMD := "---\nname: settlement\ndescription: Settle monthly shop results and stock.\n---\n# Settlement\n\nSECRET_RULE_TOKEN cost_per_cup=2\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"skills":["skills/settlement"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// Use the same per-turn approval path as Engine, not ambient skill access.
	scope := ResourceScope{CardID: "shop", CardVersion: "1", SessionID: "shop-run"}
	approval, err := cli.CaptureResourceApprovalForScope(scope)
	if err != nil || approval == nil {
		t.Fatalf("capture shop approval: %v", err)
	}
	if _, err := (*ResourceApproval)(nil).ReadApprovedSkill("settlement", "", 0); err == nil {
		t.Fatal("skill accessible without approval")
	}
	res, err := cli.RunTurn(ctx, TurnRequest{CardID: scope.CardID, CardVersion: scope.CardVersion, SessionID: scope.SessionID, ResourceApproval: approval, Model: "qa/qa-model", SystemPrompt: "CARD SYSTEM", UserMessage: "settle the shop"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "skill loaded" {
		t.Fatalf("unexpected final: %q", res.FinalText)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(requests))
	}
	if !strings.Contains(requests[0], "settlement") || !strings.Contains(requests[0], "Settle monthly shop results") {
		t.Fatalf("skill catalog missing from first request: %s", requests[0])
	}
	if strings.Contains(requests[0], "SECRET_RULE_TOKEN") {
		t.Fatalf("skill full body must not be preloaded into the first prompt: %s", requests[0])
	}
	if !strings.Contains(requests[0], "skill_read") {
		t.Fatalf("skill_read tool not exposed in first request: %s", requests[0])
	}
	if !strings.Contains(requests[1], "SECRET_RULE_TOKEN") {
		t.Fatalf("on-demand skill body missing from tool result: %s", requests[1])
	}
	// The catalog stays stable across turns; body only enters through the tool result.
	if !strings.Contains(requests[1], "Settle monthly shop results") {
		t.Fatalf("skill catalog should remain in later request: %s", requests[1])
	}
}
