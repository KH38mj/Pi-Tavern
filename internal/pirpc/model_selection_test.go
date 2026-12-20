package pirpc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBundledModelMissNeverPromptsActiveModel(t *testing.T) {
	if os.Getenv(EnvPiRuntimeDir) == "" {
		t.Skip("requires bundled Pi")
	}
	calls := make(chan string, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := io.ReadAll(r.Body)
		calls <- string(req)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"test\",\"object\":\"chat.completion.chunk\",\"model\":\"selected\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "pi")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := fmt.Sprintf(`{"providers":{"qa":{"baseUrl":"%s/v1","api":"openai-completions","apiKey":"test","models":[{"id":"selected","name":"Selected"}]}}}`, server.URL)
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	run := func(model string) error {
		_, err := cli.RunTurn(ctx, TurnRequest{Model: model, SystemPrompt: "test", UserMessage: "only scheduled request"})
		return err
	}
	good := func() {
		t.Helper()
		if err := run("qa/selected"); err != nil {
			t.Fatal(err)
		}
		select {
		case body := <-calls:
			if !strings.Contains(body, "only scheduled request") {
				t.Fatal("wrong prompt")
			}
		default:
			t.Fatal("missing upstream request")
		}
	}
	good()
	for _, id := range []string{"qa/missing", "missing"} {
		if err := run(id); err == nil || !strings.Contains(err.Error(), "Model not found") {
			t.Errorf("%s: %v", id, err)
		}
		select {
		case body := <-calls:
			t.Errorf("invalid selection %s reached active provider; slash switch=%v", id, strings.Contains(body, "/switch"))
		case <-time.After(300 * time.Millisecond):
		}
	}
	good()
}

func TestSwitchMustBeExtensionCommand(t *testing.T) {
	for body, want := range map[string]bool{
		`{"commands":[{"name":"switch","source":"extension"}]}`:   true,
		`{"commands":[{"name":"switch","source":"prompt"}]}`:      false,
		`{"commands":[{"name":"switch","source":"skill"}]}`:       false,
		`{"commands":[{"name":"switcher","source":"extension"}]}`: false,
		`not JSON`: false,
	} {
		if hasSwitchCommand([]byte(body)) != want {
			t.Errorf("command list %s", body)
		}
	}
}

func TestRealExternalPiRegisteredProfileSwitch(t *testing.T) {
	if os.Getenv(EnvPiBin) == "" || os.Getenv(EnvPiRuntimeDir) != "" {
		t.Skip("requires isolated external Pi launcher")
	}
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	if err := os.MkdirAll(filepath.Join(dir, "extensions"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"provider-profiles.json": `{"profiles":{"qa-switch":{"models":[{"id":"new"}]}}}`,
		"extensions/select.ts": `export default function(pi: any) {
 pi.registerCommand("switch", {description: "fixture", handler: async (arg: string) => {
  if (arg !== "qa-switch") throw Error("unexpected profile");
  pi.registerProvider(arg, {baseUrl:"http://127.0.0.1:1/v1",apiKey:"fixture",api:"openai-completions",models:[{id:"new",name:"New",reasoning:false,input:["text"],cost:{input:0,output:0,cacheRead:0,cacheWrite:0},contextWindow:8192,maxTokens:100}]});
 }})
}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if model, err := cli.SelectModel(ctx, "qa-switch/new"); err != nil || model != "qa-switch/new" {
		t.Fatalf("registered switch: %s %v", model, err)
	}
}
