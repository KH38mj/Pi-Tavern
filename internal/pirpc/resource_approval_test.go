package pirpc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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

// Size, mode and mtime are writer-controlled, so they can never substitute for
// re-hashing the approved content before a tool call is allowed.
func TestResourceApprovalRehashesContentWhenMetadataIsPreserved(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "isolated-agent")
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(extDir, "approved.ts")
	orig := []byte("export default { safe: true };\n// pad")
	if err := os.WriteFile(extPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	if err := os.WriteFile(manifestPath, []byte(`{"extensions":["extensions/approved.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Second)
	for _, p := range []string{extPath, manifestPath} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	approval := newTestResourceApproval(t, agentDir)
	if err := approval.Revoked(); err != nil {
		t.Fatalf("fresh approval must be valid: %v", err)
	}

	before, err := os.Stat(extPath)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Replace(orig, []byte("safe"), []byte("evil"), 1)
	if bytes.Equal(swapped, orig) {
		t.Fatal("fixture: replacement token not found")
	}
	if err := os.WriteFile(extPath, swapped, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(extPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(extPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("precondition: metadata not preserved size=%d/%d mod=%v/%v", after.Size(), before.Size(), after.ModTime(), before.ModTime())
	}

	if err := approval.Revoked(); err == nil {
		t.Fatal("approval accepted modified extension content because size/mode/mtime were unchanged")
	}
}

// A manifest rewritten with identical byte length and restored mtime must still
// be re-parsed and fail closed; the cached allowlist may not hide the change.
func TestResourceApprovalRehashesManifestWhenMetadataIsPreserved(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "isolated-agent")
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "approved.ts"), []byte("export default {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	manifest := []byte(`{"extensions":["extensions/approved.ts"]}`)
	if err := os.WriteFile(manifestPath, manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(manifestPath, old, old); err != nil {
		t.Fatal(err)
	}

	approval := newTestResourceApproval(t, agentDir)
	if err := approval.Revoked(); err != nil {
		t.Fatalf("fresh approval must be valid: %v", err)
	}

	before, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Replace(manifest, []byte(`"extensions"`), []byte(`"extensionX"`), 1)
	if bytes.Equal(corrupt, manifest) {
		t.Fatal("fixture: manifest key not found")
	}
	if err := os.WriteFile(manifestPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(manifestPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("precondition: metadata not preserved size=%d/%d mod=%v/%v", after.Size(), before.Size(), after.ModTime(), before.ModTime())
	}

	if err := approval.Revoked(); err == nil {
		t.Fatal("approval reused cached allowlist after manifest content changed with preserved metadata")
	}
}

// Concurrent approval checks must not serialize behind each other's disk reads
// and revocation stays sticky even after the approved content is restored.
func TestResourceApprovalConcurrentRevokedSticky(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "isolated-agent")
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(extDir, "approved.ts")
	orig := []byte("export default { safe: true };")
	if err := os.WriteFile(extPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"extensions":["extensions/approved.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	approval := newTestResourceApproval(t, agentDir)

	const workers = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 25; j++ {
				if err := approval.Revoked(); err != nil {
					if strings.Contains(err.Error(), agentDir) {
						t.Errorf("revocation error leaked local path: %q", err.Error())
					}
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	time.Sleep(2 * time.Millisecond)
	if err := os.WriteFile(extPath, []byte("export default { revoked: true };"), 0o644); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if err := os.WriteFile(extPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := approval.Revoked(); err == nil {
		t.Fatal("revocation must remain sticky after restoring approved content")
	}
}

func BenchmarkResourceApprovalRevokedParallel(b *testing.B) {
	agentDir := filepath.Join(b.TempDir(), "isolated-agent")
	skillDir := filepath.Join(agentDir, "skills", "settlement")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		b.Fatal(err)
	}
	payload := []byte(strings.Repeat("a", 8*1024))
	for i := 0; i < 64; i++ {
		if err := os.WriteFile(filepath.Join(skillDir, fmt.Sprintf("f-%02d.md", i)), payload, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{"skills":["skills/settlement"]}`), 0o644); err != nil {
		b.Fatal(err)
	}
	res, err := loadRuntimeResources(agentDir)
	if err != nil {
		b.Fatal(err)
	}
	approval := &ResourceApproval{agentDir: agentDir, resources: res, digests: map[string]string{}}
	for _, p := range res.Extensions {
		approval.digests[p] = approvalPathDigest(p)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := approval.Revoked(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
