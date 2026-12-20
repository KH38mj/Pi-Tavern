package pirpc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestResourceApproval(t *testing.T, agentDir string) *ResourceApproval {
	t.Helper()
	res, err := loadRuntimeResources(agentDir)
	if err != nil {
		t.Fatalf("loadRuntimeResources: %v", err)
	}
	approval := &ResourceApproval{agentDir: agentDir, resources: res, digests: make(map[string]string)}
	for _, p := range res.Extensions {
		approval.digests[p] = approvalPathDigest(p)
	}
	for _, p := range res.Skills {
		approval.digests[p] = approvalPathDigest(p)
	}
	for _, p := range res.PromptTemplates {
		approval.digests[p] = approvalPathDigest(p)
	}
	if res.MCPConfig != "" {
		approval.digests[res.MCPConfig] = approvalPathDigest(res.MCPConfig)
	}
	return approval
}

func TestResourceApprovalStickyRevocationAndSanitizedReason(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "isolated-agent")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("skill body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), []byte(`{"mcpServers":{"calc":{"command":"node"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	approvedManifest := []byte(`{"skills":["skills/settlement"],"mcpConfig":"mcp.json"}`)
	if err := os.WriteFile(manifestPath, approvedManifest, 0o644); err != nil {
		t.Fatal(err)
	}

	approval := newTestResourceApproval(t, agentDir)
	if err := approval.Revoked(); err != nil {
		t.Fatalf("fresh approval must be valid: %v", err)
	}

	if err := os.WriteFile(manifestPath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	revokedErr := approval.Revoked()
	if revokedErr == nil {
		t.Fatalf("revoking approved resources must fail")
	}
	if strings.Contains(revokedErr.Error(), agentDir) || strings.Contains(revokedErr.Error(), filepath.Base(agentDir)) {
		t.Fatalf("revocation error leaked local path: %q", revokedErr.Error())
	}

	// Re-approving the identical manifest must not resurrect this turn's approval.
	if err := os.WriteFile(manifestPath, approvedManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	stickyErr := approval.Revoked()
	if stickyErr == nil {
		t.Fatalf("re-approval must not clear sticky revocation of the old turn")
	}
	if strings.Contains(stickyErr.Error(), agentDir) {
		t.Fatalf("sticky revocation error leaked local path: %q", stickyErr.Error())
	}

	// Unreadable/corrupt manifest is also path-free and fail-closed.
	approval2 := newTestResourceApproval(t, agentDir)
	if err := os.WriteFile(manifestPath, []byte(`{not json`), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptErr := approval2.Revoked()
	if corruptErr == nil {
		t.Fatalf("corrupt manifest must fail closed")
	}
	if strings.Contains(corruptErr.Error(), agentDir) {
		t.Fatalf("corrupt manifest error leaked local path: %q", corruptErr.Error())
	}
}

func TestBridgeExtensionEnforcesPreExecutionToolApproval(t *testing.T) {
	tpl := bridgeExtensionTemplate
	for _, want := range []string{`pi.on("tool_call"`, `/tool/approval`, `terminate: true`} {
		if !strings.Contains(tpl, want) {
			t.Fatalf("bridge extension missing pre-execution approval hook %q", want)
		}
	}
}
