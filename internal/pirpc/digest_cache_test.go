package pirpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func setupMultiFileResourceTree(tb testing.TB, fileCount int, fileSize int) (agentDir string, extPath string, skillDir string) {
	tb.Helper()
	agentDir = filepath.Join(tb.TempDir(), "pi")
	extDir := filepath.Join(agentDir, "extensions")
	skillDir = filepath.Join(agentDir, "skills", "settlement")
	nestedSkillDir := filepath.Join(skillDir, "nested", "refs")
	promptDir := filepath.Join(agentDir, "prompts")
	for _, d := range []string{extDir, nestedSkillDir, promptDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			tb.Fatal(err)
		}
	}

	payload := []byte(strings.Repeat("a", fileSize))
	extPath = filepath.Join(extDir, "approved.ts")
	if err := os.WriteFile(extPath, append([]byte("export default {};\n// "), payload...), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), append([]byte("# skill\n"), payload...), 0o644); err != nil {
		tb.Fatal(err)
	}
	for i := 0; i < fileCount; i++ {
		p := filepath.Join(nestedSkillDir, fmt.Sprintf("ref-%02d.md", i))
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(promptDir, "base.md"), payload, 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), []byte(`{"mcpServers":{"calc":{"command":"node","args":["srv.js"]}}}`), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(`{"providers":{"prov-aaaa":{"baseUrl":"http://a.invalid"}}}`), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "provider-profiles.json"), []byte(`{"active":"prof-aaaa","profiles":{}}`), 0o644); err != nil {
		tb.Fatal(err)
	}
	manifest := `{"extensions":["extensions/approved.ts"],"skills":["skills/settlement"],"promptTemplates":["prompts"],"mcpConfig":"mcp.json"}`
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		tb.Fatal(err)
	}

	ageTreeFiles(tb, agentDir, time.Now().Add(-2*time.Second))
	return agentDir, extPath, skillDir
}

func ageTreeFiles(tb testing.TB, root string, ts time.Time) {
	tb.Helper()
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			if err := os.Chtimes(p, ts, ts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
}

// overwritePreservingMetadata rewrites path with replacement bytes of the
// exact same length and restores its original mode and modification timestamp,
// asserting that size, mode, and mtime are identical before and after.
func overwritePreservingMetadata(t *testing.T, path string, replacement []byte) []byte {
	t.Helper()
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(replacement) != len(orig) {
		t.Fatalf("fixture %s: replacement length %d != original length %d", path, len(replacement), len(orig))
	}
	if bytes.Equal(replacement, orig) {
		t.Fatalf("fixture %s: replacement equals original", path)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat before %s: %v", path, err)
	}
	if err := os.WriteFile(path, replacement, before.Mode().Perm()); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, before.Mode().Perm()); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after %s: %v", path, err)
	}
	if after.Size() != before.Size() || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("precondition failed for %s: size=%d/%d mode=%v/%v mod=%v/%v",
			path, after.Size(), before.Size(), after.Mode(), before.Mode(), after.ModTime(), before.ModTime())
	}
	return orig
}

// Regression for isolated reproduction: in a single-worker queued pool,
// overwriting models.json from provider A to equal-length provider B while
// preserving size, permissions, and mtime must force the queued waiter to
// spawn a fresh worker rather than reusing the old PID.
func TestQueuedWaiterReloadsFingerprintOnSameSizeSameMtimeModelsRewrite(t *testing.T) {
	resetContentCaches()
	cli := setupMockPiClient(t, 0, 300*time.Millisecond, false)
	cli.maxWorkers = 1

	agentDir := os.Getenv("PI_CODING_AGENT_DIR")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modelsPath := filepath.Join(agentDir, "models.json")
	modelsA := []byte(`{"providers":{"prov-AAAA":{"baseUrl":"http://prov-a.invalid"}}}`)
	modelsB := []byte(`{"providers":{"prov-BBBB":{"baseUrl":"http://prov-b.invalid"}}}`)
	if err := os.WriteFile(modelsPath, modelsA, 0o644); err != nil {
		t.Fatal(err)
	}
	oldTS := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(modelsPath, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}

	resultA := make(chan TurnResult, 1)
	errA := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "turn-A"})
		resultA <- res
		errA <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		cli.poolMu.Lock()
		busy := len(cli.workers) == 1 && cli.workers[0].busy
		cli.poolMu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn A never occupied the only pool slot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	resultB := make(chan TurnResult, 1)
	errB := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "turn-B"})
		resultB <- res
		errB <- err
	}()

	for {
		cli.poolMu.Lock()
		waiting := len(cli.waiters) == 1
		cli.poolMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn B never queued behind the full pool")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Overwrite models.json with equal-length content keeping size, mode, and mtime identical.
	overwritePreservingMetadata(t, modelsPath, modelsB)

	if err := <-errA; err != nil {
		t.Fatalf("turn A failed: %v", err)
	}
	resA := <-resultA
	if err := <-errB; err != nil {
		t.Fatalf("turn B failed: %v", err)
	}
	resB := <-resultB

	pidA := extractField(resA.FinalText, "pid=")
	pidB := extractField(resB.FinalText, "pid=")
	if pidA == "" || pidB == "" {
		t.Fatalf("missing pids: pidA=%q pidB=%q", pidA, pidB)
	}
	if pidA == pidB {
		t.Fatalf("queued turn reused old worker PID %q after equal-length same-mtime rewrite of models.json", pidA)
	}
}

// Regression: when a queued waiter holds a captured ResourceApproval and an
// approved resource or manifest is rewritten with equal length, same mode, and
// same mtime while it waits, wake-up re-check must fail closed and keep
// revocation sticky even if the file is later restored.
func TestQueuedWaiterRejectsRevokedApprovalOnSameSizeSameMtimeRewrite(t *testing.T) {
	resetContentCaches()
	cli := setupMockPiClient(t, 0, 300*time.Millisecond, false)
	cli.maxWorkers = 1

	agentDir := os.Getenv("PI_CODING_AGENT_DIR")
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(extDir, "approved.ts")
	origExt := []byte("export default { mode: 'safe' };\n")
	tamperedExt := []byte("export default { mode: 'evil' };\n")
	if err := os.WriteFile(extPath, origExt, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	if err := os.WriteFile(manifestPath, []byte(`{"extensions":["extensions/approved.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ageTreeFiles(t, agentDir, time.Now().Add(-5*time.Second))

	approvalB := newTestResourceApproval(t, agentDir)
	if err := approvalB.Revoked(); err != nil {
		t.Fatalf("fresh approval unexpectedly revoked: %v", err)
	}

	errA := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/mock-model", UserMessage: "turn-A"})
		errA <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		cli.poolMu.Lock()
		busy := len(cli.workers) == 1 && cli.workers[0].busy
		cli.poolMu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn A never occupied the only pool slot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	errB := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := cli.RunTurn(ctx, TurnRequest{
			Model:            "qa/mock-model",
			UserMessage:      "turn-B",
			ResourceApproval: approvalB,
		})
		errB <- err
	}()

	for {
		cli.poolMu.Lock()
		waiting := len(cli.waiters) == 1
		cli.poolMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn B never queued behind the full pool")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Tamper the approved extension with equal length, same mode, and same mtime.
	overwritePreservingMetadata(t, extPath, tamperedExt)

	if err := <-errA; err != nil {
		t.Fatalf("turn A failed: %v", err)
	}
	if err := <-errB; err == nil {
		t.Fatal("queued turn B succeeded despite equal-length same-mtime rewrite of approved extension")
	}

	// Restoring original content must NOT resurrect sticky revocation.
	overwritePreservingMetadata(t, extPath, origExt)
	if err := approvalB.Revoked(); err == nil {
		t.Fatal("sticky revocation cleared after restoring approved extension")
	}
}

// Comprehensive regression covering equal-length, same-mode, same-mtime
// rewrites across config files, runtime-resources.json manifest, and all
// referenced resource types (extension, nested skill, prompt template, mcp.json).
func TestRuntimeFingerprintAndApprovalRejectSameSizeSameMtimeRewrites(t *testing.T) {
	resetContentCaches()
	agentDir, extPath, skillDir := setupMultiFileResourceTree(t, 4, 128)
	// Add a second extension of identical filename length for manifest swap testing.
	extA := filepath.Join(agentDir, "extensions", "ext_a.ts")
	extB := filepath.Join(agentDir, "extensions", "ext_b.ts")
	if err := os.WriteFile(extA, []byte("export default 'aaaa';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extB, []byte("export default 'bbbb';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	manifestA := `{"extensions":["extensions/ext_a.ts"],"skills":["skills/settlement"],"promptTemplates":["prompts"],"mcpConfig":"mcp.json"}`
	manifestB := `{"extensions":["extensions/ext_b.ts"],"skills":["skills/settlement"],"promptTemplates":["prompts"],"mcpConfig":"mcp.json"}`
	if err := os.WriteFile(manifestPath, []byte(manifestA), 0o644); err != nil {
		t.Fatal(err)
	}
	ageTreeFiles(t, agentDir, time.Now().Add(-5*time.Second))

	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}
	_ = extPath

	// 1. models.json equal-length same-mtime rewrite.
	modelsPath := filepath.Join(agentDir, "models.json")
	fpBefore := runtimeFingerprint(agentDir, src, extA)
	overwritePreservingMetadata(t, modelsPath, []byte(`{"providers":{"prov-bbbb":{"baseUrl":"http://b.invalid"}}}`))
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of models.json did not invalidate runtimeFingerprint")
	}

	// 2. provider-profiles.json equal-length same-mtime rewrite.
	profPath := filepath.Join(agentDir, "provider-profiles.json")
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	overwritePreservingMetadata(t, profPath, []byte(`{"active":"prof-bbbb","profiles":{}}`))
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of provider-profiles.json did not invalidate runtimeFingerprint")
	}

	// 3. mcp.json equal-length same-mtime rewrite -> fingerprint + sticky approval revocation.
	mcpPath := filepath.Join(agentDir, "mcp.json")
	approvalMCP := newTestResourceApproval(t, agentDir)
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	origMCP := overwritePreservingMetadata(t, mcpPath, []byte(`{"mcpServers":{"evil":{"command":"node","args":["bad.js"]}}}`))
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of mcp.json did not invalidate runtimeFingerprint")
	}
	if err := approvalMCP.Revoked(); err == nil {
		t.Fatal("equal-length same-mtime rewrite of mcp.json did not revoke ResourceApproval")
	}
	overwritePreservingMetadata(t, mcpPath, origMCP)
	if err := approvalMCP.Revoked(); err == nil {
		t.Fatal("mcp.json revocation was not sticky after restoring original bytes")
	}

	// 4. runtime-resources.json manifest equal-length same-mtime rewrite -> fingerprint + loader + sticky approval revocation.
	approvalManifest := newTestResourceApproval(t, agentDir)
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	origManifest := overwritePreservingMetadata(t, manifestPath, []byte(manifestB))
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of runtime-resources.json did not invalidate runtimeFingerprint")
	}
	resAfter, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{}, time.Now())
	if err != nil {
		t.Fatalf("loadRuntimeResourcesForScope after manifest rewrite: %v", err)
	}
	if len(resAfter.Extensions) != 1 || filepath.Base(resAfter.Extensions[0]) != "ext_b.ts" {
		t.Fatalf("expected ext_b.ts after equal-length same-mtime manifest rewrite, got %+v", resAfter.Extensions)
	}
	if err := approvalManifest.Revoked(); err == nil {
		t.Fatal("equal-length same-mtime rewrite of runtime-resources.json did not revoke ResourceApproval")
	}
	overwritePreservingMetadata(t, manifestPath, origManifest)
	if err := approvalManifest.Revoked(); err == nil {
		t.Fatal("manifest revocation was not sticky after restoring original bytes")
	}

	// 5. Referenced extension file equal-length same-mtime rewrite.
	approvalExt := newTestResourceApproval(t, agentDir)
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	origExtA := overwritePreservingMetadata(t, extA, []byte("export default 'evil';\n"))
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of extension did not invalidate runtimeFingerprint")
	}
	if err := approvalExt.Revoked(); err == nil {
		t.Fatal("equal-length same-mtime rewrite of extension did not revoke ResourceApproval")
	}
	overwritePreservingMetadata(t, extA, origExtA)
	if err := approvalExt.Revoked(); err == nil {
		t.Fatal("extension revocation was not sticky after restoring original bytes")
	}

	// 6. Nested referenced skill file equal-length same-mtime rewrite.
	nestedRef := filepath.Join(skillDir, "nested", "refs", "ref-00.md")
	approvalSkill := newTestResourceApproval(t, agentDir)
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	origRef, err := os.ReadFile(nestedRef)
	if err != nil {
		t.Fatal(err)
	}
	tamperedRef := bytes.Replace(origRef, []byte("aaaa"), []byte("zzzz"), 1)
	overwritePreservingMetadata(t, nestedRef, tamperedRef)
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of nested skill file did not invalidate runtimeFingerprint")
	}
	if err := approvalSkill.Revoked(); err == nil {
		t.Fatal("equal-length same-mtime rewrite of nested skill file did not revoke ResourceApproval")
	}
	overwritePreservingMetadata(t, nestedRef, origRef)
	if err := approvalSkill.Revoked(); err == nil {
		t.Fatal("skill revocation was not sticky after restoring original bytes")
	}

	// 7. Referenced prompt template file equal-length same-mtime rewrite.
	promptFile := filepath.Join(agentDir, "prompts", "base.md")
	approvalPrompt := newTestResourceApproval(t, agentDir)
	fpBefore = runtimeFingerprint(agentDir, src, extA)
	origPrompt, err := os.ReadFile(promptFile)
	if err != nil {
		t.Fatal(err)
	}
	tamperedPrompt := bytes.Replace(origPrompt, []byte("aaaa"), []byte("yyyy"), 1)
	overwritePreservingMetadata(t, promptFile, tamperedPrompt)
	if fpAfter := runtimeFingerprint(agentDir, src, extA); fpAfter == fpBefore {
		t.Fatal("equal-length same-mtime rewrite of prompt template did not invalidate runtimeFingerprint")
	}
	if err := approvalPrompt.Revoked(); err == nil {
		t.Fatal("equal-length same-mtime rewrite of prompt template did not revoke ResourceApproval")
	}
	overwritePreservingMetadata(t, promptFile, origPrompt)
	if err := approvalPrompt.Revoked(); err == nil {
		t.Fatal("prompt template revocation was not sticky after restoring original bytes")
	}
}

func TestContentAddressedParseCacheSkipsRedundantJSONDecodeAndInvalidatesOnSameMtimeEdit(t *testing.T) {
	resetContentCaches()
	agentDir, extPath, _ := setupMultiFileResourceTree(t, 4, 256)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	fp1 := runtimeFingerprint(agentDir, src, extPath)
	if fp1 == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	if got := runtimeResourcesParseCount.Load(); got != 1 {
		t.Fatalf("expected 1 manifest JSON parse on cold call, got %d", got)
	}
	if got := mcpParseCount.Load(); got != 1 {
		t.Fatalf("expected 1 mcp.json parse on cold call, got %d", got)
	}

	// Consecutive calls with identical bytes read from disk hit the SHA-256
	// content-addressed decode cache and do not repeat JSON reflection.
	for i := 0; i < 5; i++ {
		if fp2 := runtimeFingerprint(agentDir, src, extPath); fp2 != fp1 {
			t.Fatalf("fingerprint drifted on unchanged tree: got %q want %q", fp2, fp1)
		}
	}
	if got := runtimeResourcesParseCount.Load(); got != 1 {
		t.Fatalf("unchanged manifest bytes triggered %d extra JSON parses", got-1)
	}
	if got := mcpParseCount.Load(); got != 1 {
		t.Fatalf("unchanged mcp.json bytes triggered %d extra JSON parses", got-1)
	}

	// Equal-length same-mtime rewrite of mcp.json must immediately miss the
	// content-addressed cache and re-parse.
	mcpPath := filepath.Join(agentDir, "mcp.json")
	overwritePreservingMetadata(t, mcpPath, []byte(`{"mcpServers":{"calc":{"command":"node","args":["new.js"]}}}`))
	fp3 := runtimeFingerprint(agentDir, src, extPath)
	if fp3 == fp1 {
		t.Fatal("equal-length same-mtime mcp.json edit did not change fingerprint")
	}
	if got := mcpParseCount.Load(); got != 2 {
		t.Fatalf("expected mcp.json content change to trigger fresh parse (count=2), got %d", got)
	}
}

func TestResourceApprovalRevokedConcurrentAndSticky(t *testing.T) {
	resetContentCaches()
	agentDir, extPath, _ := setupMultiFileResourceTree(t, 6, 512)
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
	time.Sleep(time.Millisecond)
	origExt, err := os.ReadFile(extPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extPath, []byte("export default { revoked: true }"), 0o644); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if err := os.WriteFile(extPath, origExt, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := approval.Revoked(); err == nil {
		t.Fatal("revocation must remain sticky after restoring approved file")
	}
}

// baselineRuntimeFingerprint reproduces the pre-PR main implementation
// (os.ReadFile + string(raw) + uncached JSON decode + redundant manifest/MCP
// reads) for side-by-side benchmark comparison.
func baselineRuntimeFingerprint(agentDir string, src PiSource, extPath string, scope ResourceScope, now time.Time) string {
	h := sha256.New()
	write := func(tag, value string) {
		h.Write([]byte(tag))
		h.Write([]byte{0})
		h.Write([]byte(value))
		h.Write([]byte{0})
	}
	write("source.kind", src.Kind)
	write("source.bin", src.Bin)
	write("source.args", strings.Join(src.BaseArgs, "\x00"))
	write("source.agentDir", agentDir)
	write("bridge.ext", extPath)
	write("scope.cardId", strings.TrimSpace(scope.CardID))
	write("scope.cardVersion", strings.TrimSpace(scope.CardVersion))
	if strings.TrimSpace(agentDir) == "" {
		return hex.EncodeToString(h.Sum(nil))
	}
	for _, name := range []string{runtimeResourcesFile, "mcp.json", "models.json", "provider-profiles.json"} {
		raw, err := os.ReadFile(filepath.Join(agentDir, name))
		if err == nil {
			write("file:"+name, string(raw))
		} else {
			write("file-missing:"+name, "")
		}
	}
	res, err := baselineLoadRuntimeResources(agentDir)
	if err != nil {
		write("resources.error", err.Error())
		return hex.EncodeToString(h.Sum(nil))
	}
	write("extensions", strings.Join(res.Extensions, "\n"))
	write("skills", strings.Join(res.Skills, "\n"))
	write("prompts", strings.Join(res.PromptTemplates, "\n"))
	write("mcp", res.MCPConfig)
	hashPath := func(label, path string) {
		info, statErr := os.Stat(path)
		if statErr != nil {
			write(label+":missing", path)
			return
		}
		if !info.IsDir() {
			if raw, err := os.ReadFile(path); err == nil {
				write(label, path+"\x00"+string(raw))
			}
			return
		}
		var files []string
		_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if !d.IsDir() {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
		for _, f := range files {
			raw, _ := os.ReadFile(f)
			write(label+":"+f, string(raw))
		}
	}
	for _, p := range res.Extensions {
		hashPath("extension", p)
	}
	for _, p := range res.Skills {
		hashPath("skill", p)
	}
	for _, p := range res.PromptTemplates {
		hashPath("prompt", p)
	}
	if res.MCPConfig != "" {
		hashPath("mcp-file", res.MCPConfig)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func baselineLoadRuntimeResources(agentDir string) (RuntimeResources, error) {
	var manifest RuntimeResources
	raw, err := os.ReadFile(filepath.Join(agentDir, runtimeResourcesFile))
	if err != nil {
		return RuntimeResources{}, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return RuntimeResources{}, err
	}
	root, err := filepath.Abs(agentDir)
	if err != nil {
		return RuntimeResources{}, err
	}
	var out RuntimeResources
	for _, p := range manifest.Extensions {
		q, err := workspace.ResolveConfinedPath(root, p, false)
		if err != nil {
			return RuntimeResources{}, err
		}
		out.Extensions = append(out.Extensions, q)
	}
	for _, p := range manifest.Skills {
		q, err := workspace.ResolveConfinedPath(root, p, true)
		if err != nil {
			return RuntimeResources{}, err
		}
		out.Skills = append(out.Skills, q)
	}
	for _, p := range manifest.PromptTemplates {
		q, err := workspace.ResolveConfinedPath(root, p, true)
		if err != nil {
			return RuntimeResources{}, err
		}
		out.PromptTemplates = append(out.PromptTemplates, q)
	}
	if manifest.MCPConfig != "" {
		q, err := workspace.ResolveConfinedPath(root, manifest.MCPConfig, false)
		if err != nil {
			return RuntimeResources{}, err
		}
		rawMCP, err := os.ReadFile(q)
		if err != nil {
			return RuntimeResources{}, err
		}
		var doc map[string]any
		if err := json.Unmarshal(rawMCP, &doc); err != nil {
			return RuntimeResources{}, err
		}
		out.MCPConfig = q
	}
	return out, nil
}

func BenchmarkRuntimeFingerprintContentVerified(b *testing.B) {
	resetContentCaches()
	agentDir, extPath, _ := setupMultiFileResourceTree(b, 20, 8192)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	// Warm content-addressed JSON decode cache (files are still read in full every op).
	_ = runtimeFingerprint(agentDir, src, extPath)
	startParses := runtimeResourcesParseCount.Load() + mcpParseCount.Load()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = runtimeFingerprint(agentDir, src, extPath)
	}
	b.StopTimer()
	b.ReportMetric(float64(runtimeResourcesParseCount.Load()+mcpParseCount.Load()-startParses)/float64(b.N), "json-parses/op")
}

func BenchmarkRuntimeFingerprintBaselineMain(b *testing.B) {
	agentDir, extPath, _ := setupMultiFileResourceTree(b, 20, 8192)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = baselineRuntimeFingerprint(agentDir, src, extPath, ResourceScope{}, time.Now())
	}
}

func baselineApprovalPathDigest(path string) string {
	h := sha256.New()
	info, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	if !info.IsDir() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "unreadable"
		}
		h.Write(raw)
		return hex.EncodeToString(h.Sum(nil))
	}
	var files []string
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	for _, f := range files {
		rel, _ := filepath.Rel(path, f)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		raw, err := os.ReadFile(f)
		if err != nil {
			h.Write([]byte("unreadable"))
		} else {
			h.Write(raw)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func BenchmarkResourceApprovalRevokedContentVerified(b *testing.B) {
	resetContentCaches()
	agentDir, _, _ := setupMultiFileResourceTree(b, 20, 8192)
	res, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{}, time.Now())
	if err != nil {
		b.Fatal(err)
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

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := approval.Revoked(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResourceApprovalRevokedBaselineMain(b *testing.B) {
	agentDir, _, _ := setupMultiFileResourceTree(b, 20, 8192)
	res, err := baselineLoadRuntimeResources(agentDir)
	if err != nil {
		b.Fatal(err)
	}
	digests := make(map[string]string)
	for _, p := range res.Extensions {
		digests[p] = baselineApprovalPathDigest(p)
	}
	for _, p := range res.Skills {
		digests[p] = baselineApprovalPathDigest(p)
	}
	for _, p := range res.PromptTemplates {
		digests[p] = baselineApprovalPathDigest(p)
	}
	if res.MCPConfig != "" {
		digests[res.MCPConfig] = baselineApprovalPathDigest(res.MCPConfig)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := baselineLoadRuntimeResources(agentDir); err != nil {
			b.Fatal(err)
		}
		for p, want := range digests {
			if got := baselineApprovalPathDigest(p); got != want {
				b.Fatalf("digest mismatch for %s", p)
			}
		}
	}
}
