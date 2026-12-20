package pirpc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRuntimeResourcesApprovedPathsAndArgs(t *testing.T) {
	agentDir := t.TempDir()
	for _, d := range []string{"extensions", "skills", "prompts"} {
		if err := os.MkdirAll(filepath.Join(agentDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ext := filepath.Join(agentDir, "extensions", "approved.ts")
	if err := os.WriteFile(ext, []byte("export default function(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: settlement\n---\nDo settlement.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mcp := filepath.Join(agentDir, "mcp.json")
	if err := os.WriteFile(mcp, []byte(`{"mcpServers":{"local_math":{"command":"node","args":["server.js"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{"extensions":["extensions/approved.ts"],"skills":["skills/settlement"],"promptTemplates":["prompts"],"mcpConfig":"mcp.json"}`
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := loadRuntimeResources(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Extensions) != 1 || len(res.Skills) != 1 || res.MCPConfig != mcp {
		t.Fatalf("unexpected resources: %+v", res)
	}
	args := buildRPCArgsWithResources(PiSource{Kind: "bundled", BaseArgs: []string{"cli.js"}}, "bridge.ts", res)
	joined := strings.Join(args, " ")
	for _, want := range []string{"--no-extensions", "--no-skills", "--no-prompt-templates", "-e bridge.ts", "-e builtin:mcp", "-e " + ext, "--skill " + skill, "--prompt-template " + filepath.Join(agentDir, "prompts")} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q: %v", want, args)
		}
	}
	if strings.Contains(joined, "--no-mcp") || strings.Contains(joined, "--mcp-config") {
		t.Fatalf("approved mcp config must not be disabled: %v", args)
	}
}

func TestLoadRuntimeResourcesRejectsEscapeAndInvalidMCP(t *testing.T) {
	agentDir := t.TempDir()
	outside := filepath.Join(filepath.Dir(agentDir), "outside-ext.ts")
	if err := os.WriteFile(outside, []byte("export default function(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		`{"extensions":["../outside-ext.ts"]}`,
		`{"extensions":["` + filepath.ToSlash(outside) + `"]}`,
		`{"skills":["missing"]}`,
		`{"mcpConfig":"missing.json"}`,
		`{"unknownField":true}`,
	}
	for _, manifest := range cases {
		if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadRuntimeResources(agentDir); err == nil {
			t.Fatalf("expected invalid manifest to fail: %s", manifest)
		}
	}
	if err := os.WriteFile(filepath.Join(agentDir, "bad-mcp.json"), []byte(`{"servers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"mcpConfig":"bad-mcp.json"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRuntimeResources(agentDir); err == nil {
		t.Fatal("mcp config without mcpServers should be rejected")
	}
}
