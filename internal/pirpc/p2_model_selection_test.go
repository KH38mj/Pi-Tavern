package pirpc

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFakePiRPCScript(t *testing.T, promptLogPath, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake pi script requires python3 executable shebang")
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-pi.py")
	script := `#!/usr/bin/env python3
import json, os, sys

if "--version" in sys.argv:
    print("1.3.0-fake-p2")
    sys.exit(0)

mode = os.environ.get("FAKE_PI_MODE", "ok")
prompt_log = os.environ.get("FAKE_PI_PROMPT_LOG", "")

active = {
    "provider": "pt-rt-a",
    "id": "shared-model",
    "name": "Shared Model",
    "api": "openai-completions",
    "reasoning": True,
    "input": ["text", "image"],
    "contextWindow": 128000,
    "maxTokens": 8192,
}
thinking_level = "off"

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    req = json.loads(raw)
    cmd = req.get("type")
    rid = req.get("id", "")
    if cmd == "get_available_models":
        send({
            "id": rid,
            "type": "response",
            "command": cmd,
            "success": True,
            "data": {
                "models": [
                    {
                        "provider": "pt-rt-a",
                        "id": "shared-model",
                        "name": "Shared Model A",
                        "api": "openai-completions",
                        "reasoning": True,
                        "input": ["text", "image"],
                        "contextWindow": 128000,
                        "maxTokens": 8192,
                    },
                    {
                        "provider": "pt-rt-b",
                        "id": "shared-model",
                        "name": "Shared Model B",
                        "api": "anthropic-messages",
                        "reasoning": False,
                        "input": ["text"],
                        "contextWindow": 64000,
                        "maxTokens": 4096,
                    },
                ]
            },
        })
    elif cmd == "set_model":
        prov = req.get("provider", "")
        mid = req.get("modelId", "")
        if mode == "model_mismatch":
            active = {
                "provider": "pt-rt-wrong",
                "id": "wrong-model",
                "api": "openai-completions",
                "reasoning": True,
                "input": ["text", "image"],
            }
        elif mode == "api_mismatch":
            active = {
                "provider": prov,
                "id": mid,
                "api": "anthropic-messages",
                "reasoning": True,
                "input": ["text", "image"],
            }
        elif mode == "text_only":
            active = {
                "provider": prov,
                "id": mid,
                "api": "openai-completions",
                "reasoning": True,
                "input": ["text"],
            }
        else:
            active = {
                "provider": prov,
                "id": mid,
                "api": "openai-completions",
                "reasoning": True,
                "input": ["text", "image"],
            }
        send({"id": rid, "type": "response", "command": cmd, "success": True, "data": active})
    elif cmd == "set_thinking_level":
        thinking_level = req.get("level", "off")
        send({"id": rid, "type": "response", "command": cmd, "success": True, "data": {"thinkingLevel": thinking_level}})
    elif cmd == "get_state":
        send({
            "id": rid,
            "type": "response",
            "command": cmd,
            "success": True,
            "data": {
                "model": active,
                "thinkingLevel": thinking_level,
            },
        })
    elif cmd == "prompt":
        if prompt_log:
            with open(prompt_log, "a", encoding="utf-8") as f:
                f.write("prompt\n")
        send({"id": rid, "type": "response", "command": cmd, "success": True})
        send({
            "type": "message_update",
            "assistantMessageEvent": {"type": "text_delta", "delta": "Fake Pi reply"},
        })
        send({
            "type": "message_end",
            "message": {"role": "assistant", "content": [{"type": "text", "text": "Fake Pi reply"}]},
        })
        send({
            "type": "agent_end",
            "messages": [{"role": "assistant", "content": [{"type": "text", "text": "Fake Pi reply"}]}],
        })
        send({"type": "agent_settled", "aborted": False})
    else:
        send({"id": rid, "type": "response", "command": cmd, "success": True, "data": {}})
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake pi script: %v", err)
	}
	t.Setenv(EnvPiBin, scriptPath)
	t.Setenv(EnvPiRuntimeDir, "")
	t.Setenv("FAKE_PI_MODE", mode)
	t.Setenv("FAKE_PI_PROMPT_LOG", promptLogPath)
	return scriptPath
}

func countPromptLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read prompt log: %v", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestP2ListModelsExtractsAPIAndMaxOutput(t *testing.T) {
	promptLog := filepath.Join(t.TempDir(), "prompts.log")
	writeFakePiRPCScript(t, promptLog, "ok")

	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	models, _, err := cli.ListModels(ctx)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("len(models) = %d, want 2", len(models))
	}
	if models[0].Provider != "pt-rt-a" || models[0].ModelID != "shared-model" || models[0].ID != "pt-rt-a/shared-model" || models[0].API != "openai-completions" || models[0].MaxOutput != 8192 || !models[0].CatalogVisible {
		t.Fatalf("models[0] mismatch: %+v", models[0])
	}
	if models[1].Provider != "pt-rt-b" || models[1].ModelID != "shared-model" || models[1].ID != "pt-rt-b/shared-model" || models[1].API != "anthropic-messages" || models[1].MaxOutput != 4096 || !models[1].CatalogVisible {
		t.Fatalf("models[1] mismatch: %+v", models[1])
	}
	if got := countPromptLines(t, promptLog); got != 0 {
		t.Fatalf("ListModels triggered %d prompts, want 0", got)
	}
}

func TestP2RunTurnVerifiesActiveModelAPIAndImageCapability(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		expectedAPI string
		withImage   bool
		wantErr     string
		wantPrompts int
	}{
		{
			name:        "happy_path_verified",
			mode:        "ok",
			expectedAPI: "openai-completions",
			withImage:   true,
			wantErr:     "",
			wantPrompts: 1,
		},
		{
			name:        "state_model_mismatch_fails_closed",
			mode:        "model_mismatch",
			expectedAPI: "openai-completions",
			wantErr:     "model_selection_mismatch",
			wantPrompts: 0,
		},
		{
			name:        "state_api_mismatch_fails_closed",
			mode:        "api_mismatch",
			expectedAPI: "openai-completions",
			wantErr:     "protocol_mismatch",
			wantPrompts: 0,
		},
		{
			name:        "text_only_model_rejects_image",
			mode:        "text_only",
			expectedAPI: "openai-completions",
			withImage:   true,
			wantErr:     "capability_unsupported",
			wantPrompts: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			promptLog := filepath.Join(t.TempDir(), "prompts.log")
			writeFakePiRPCScript(t, promptLog, tc.mode)

			cli, err := NewClient(t.TempDir())
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer cli.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			req := TurnRequest{
				Model:       "pt-rt-a/shared-model",
				ExpectedAPI: tc.expectedAPI,
				UserMessage: "hello",
			}
			if tc.withImage {
				req.UserImages = []ImageContent{{MimeType: "image/png", Data: "iVBORw0KGgo="}}
			}

			res, err := cli.RunTurn(ctx, req)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("RunTurn unexpected error: %v", err)
				}
				if res.FinalText != "Fake Pi reply" {
					t.Fatalf("FinalText = %q", res.FinalText)
				}
				if res.ModelMeta.API != "openai-completions" {
					t.Fatalf("ModelMeta.API = %q, want openai-completions", res.ModelMeta.API)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RunTurn err = %v, want substring %q", err, tc.wantErr)
				}
			}
			if got := countPromptLines(t, promptLog); got != tc.wantPrompts {
				t.Fatalf("prompt count = %d, want %d", got, tc.wantPrompts)
			}
		})
	}
}
