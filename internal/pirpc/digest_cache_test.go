package pirpc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(`{"providers":{}}`), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "provider-profiles.json"), []byte(`{"profiles":{}}`), 0o644); err != nil {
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

func TestDigestCacheHitAndZeroRedundantReads(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir, extPath, skillDir := setupMultiFileResourceTree(t, 12, 4096)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	fp1 := runtimeFingerprint(agentDir, src, extPath)
	if fp1 == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	readsAfterCold := sharedDigestCache.diskReads.Load()
	parsesAfterCold := runtimeResourcesParseCount.Load()
	if readsAfterCold == 0 {
		t.Fatal("expected cold fingerprint to read files from disk")
	}
	if parsesAfterCold != 1 {
		t.Fatalf("expected 1 manifest parse on cold call, got %d", parsesAfterCold)
	}

	// Consecutive calls on an unchanged tree must not re-read file bodies or re-parse JSON.
	for i := 0; i < 5; i++ {
		fp2 := runtimeFingerprint(agentDir, src, extPath)
		if fp2 != fp1 {
			t.Fatalf("fingerprint changed on unchanged tree: got %q want %q", fp2, fp1)
		}
	}
	if got := sharedDigestCache.diskReads.Load(); got != readsAfterCold {
		t.Fatalf("unchanged resource tree triggered %d redundant file reads", got-readsAfterCold)
	}
	if got := runtimeResourcesParseCount.Load(); got != parsesAfterCold {
		t.Fatalf("unchanged manifest triggered %d redundant JSON parses", got-parsesAfterCold)
	}

	// approvalPathDigest and ResourceApproval.Revoked reuse the same shared cache.
	approval := newTestResourceApproval(t, agentDir)
	if err := approval.Revoked(); err != nil {
		t.Fatalf("fresh approval unexpectedly revoked: %v", err)
	}
	if got := sharedDigestCache.diskReads.Load(); got != readsAfterCold {
		t.Fatalf("approval checks over unchanged tree triggered %d redundant file reads", got-readsAfterCold)
	}
	if got := approvalPathDigest(skillDir); got == "" || got == "missing" {
		t.Fatalf("unexpected skill digest: %q", got)
	}
	if got := sharedDigestCache.diskReads.Load(); got != readsAfterCold {
		t.Fatalf("approvalPathDigest over unchanged skill dir triggered %d redundant file reads", got-readsAfterCold)
	}
}

func TestDigestCacheInvalidationAndSameTickSafety(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir, extPath, skillDir := setupMultiFileResourceTree(t, 4, 128)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	baseFP := runtimeFingerprint(agentDir, src, extPath)
	approval := newTestResourceApproval(t, agentDir)

	// 1. Modifying a nested skill file invalidates both fingerprint and approval immediately.
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("# modified skill content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fp := runtimeFingerprint(agentDir, src, extPath); fp == baseFP {
		t.Fatal("modifying skill file must invalidate runtimeFingerprint")
	}
	if err := approval.Revoked(); err == nil {
		t.Fatal("modifying approved skill file must revoke ResourceApproval")
	}

	// 2. Same-tick, same-size rewrite must bypass the metadata cache and still be detected.
	sameSizeFile := filepath.Join(agentDir, "models.json")
	if err := os.WriteFile(sameSizeFile, []byte(`{"providers":{"a":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fpA := runtimeFingerprint(agentDir, src, extPath)
	if err := os.WriteFile(sameSizeFile, []byte(`{"providers":{"b":2}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fpB := runtimeFingerprint(agentDir, src, extPath)
	if fpA == fpB {
		t.Fatal("same-tick same-size edit to models.json must invalidate runtimeFingerprint")
	}

	// 3. Modifying provider-profiles.json and deleting mcp.json invalidate immediately.
	profPath := filepath.Join(agentDir, "provider-profiles.json")
	if err := os.WriteFile(profPath, []byte(`{"active":"p1","profiles":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fpProf := runtimeFingerprint(agentDir, src, extPath)
	if fpProf == fpB {
		t.Fatal("editing provider-profiles.json must invalidate runtimeFingerprint")
	}

	// Deleting a referenced extension file must fail loadRuntimeResources (fail closed).
	ageTreeFiles(t, agentDir, time.Now().Add(-2*time.Second))
	if _, err := loadRuntimeResources(agentDir); err != nil {
		t.Fatalf("expected valid resources before delete: %v", err)
	}
	if err := os.Remove(extPath); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRuntimeResources(agentDir); err == nil {
		t.Fatal("deleting referenced extension must fail loadRuntimeResources")
	}
	if fpDel := runtimeFingerprint(agentDir, src, extPath); fpDel == fpProf {
		t.Fatal("deleting referenced extension must invalidate runtimeFingerprint")
	}

	// Deleting runtime-resources.json returns empty resources cleanly.
	if err := os.Remove(filepath.Join(agentDir, runtimeResourcesFile)); err != nil {
		t.Fatal(err)
	}
	emptyRes, err := loadRuntimeResources(agentDir)
	if err != nil {
		t.Fatalf("missing manifest should return empty resources, got err: %v", err)
	}
	if len(emptyRes.Extensions) != 0 || len(emptyRes.Skills) != 0 || emptyRes.MCPConfig != "" {
		t.Fatalf("expected empty resources after manifest deletion, got %+v", emptyRes)
	}
}

func TestDigestEquivalenceCachedVsUncached(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir, extPath, skillDir := setupMultiFileResourceTree(t, 5, 256)
	// Also add an internal symlink inside the skill dir when supported.
	target := filepath.Join(skillDir, "SKILL.md")
	link := filepath.Join(skillDir, "SKILL-link.md")
	_ = os.Symlink(target, link)
	ageTreeFiles(t, agentDir, time.Now().Add(-2*time.Second))

	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	// Cold pass
	fpCold := runtimeFingerprint(agentDir, src, extPath)
	extDigestCold := approvalPathDigest(extPath)
	skillDigestCold := approvalPathDigest(skillDir)
	missingDigestCold := approvalPathDigest(filepath.Join(agentDir, "does-not-exist"))

	// Warm pass
	fpWarm := runtimeFingerprint(agentDir, src, extPath)
	extDigestWarm := approvalPathDigest(extPath)
	skillDigestWarm := approvalPathDigest(skillDir)
	missingDigestWarm := approvalPathDigest(filepath.Join(agentDir, "does-not-exist"))

	if fpCold != fpWarm {
		t.Fatalf("runtimeFingerprint mismatch cold=%q warm=%q", fpCold, fpWarm)
	}
	if extDigestCold != extDigestWarm {
		t.Fatalf("single-file approvalPathDigest mismatch cold=%q warm=%q", extDigestCold, extDigestWarm)
	}
	if skillDigestCold != skillDigestWarm {
		t.Fatalf("dir approvalPathDigest mismatch cold=%q warm=%q", skillDigestCold, skillDigestWarm)
	}
	if missingDigestCold != "missing" || missingDigestWarm != "missing" {
		t.Fatalf("missing approvalPathDigest mismatch cold=%q warm=%q", missingDigestCold, missingDigestWarm)
	}
}

func TestResolveBundledSourceMetadataCacheAndFreshValidation(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	ResetRuntimeValidationCache()
	resetDigestCache()

	manifestPath := filepath.Join(rt.root, runtimeManifestName)
	past := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(manifestPath, past, past); err != nil {
		t.Fatal(err)
	}

	src1, err := resolveBundledSource(rt.root)
	if err != nil {
		t.Fatalf("first resolveBundledSource failed: %v", err)
	}
	readsAfterFirst := bundledManifestReads.Load()
	if readsAfterFirst != 1 {
		t.Fatalf("expected 1 manifest read on cold resolve, got %d", readsAfterFirst)
	}

	// Subsequent calls should hit stat-validated metadata cache without reading manifest.json.
	for i := 0; i < 5; i++ {
		src2, err := resolveBundledSource(rt.root)
		if err != nil {
			t.Fatalf("cached resolveBundledSource failed: %v", err)
		}
		if src2.manifestSHA != src1.manifestSHA {
			t.Fatalf("manifestSHA mismatch: got %q want %q", src2.manifestSHA, src1.manifestSHA)
		}
	}
	if got := bundledManifestReads.Load(); got != readsAfterFirst {
		t.Fatalf("unchanged manifest.json triggered %d redundant reads", got-readsAfterFirst)
	}

	// ValidateBundledRuntimeFresh must bypass cache and detect tampering on disk.
	if err := os.WriteFile(filepath.Join(rt.root, "extensions", "probe.ts"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateBundledRuntimeFresh(rt.root); err == nil {
		t.Fatal("ValidateBundledRuntimeFresh must detect disk tampering even when cache is warm")
	}

	// Mutating manifest.json itself must invalidate resolveBundledSource immediately.
	if err := os.WriteFile(manifestPath, []byte(`{"schema":999}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveBundledSource(rt.root); err == nil {
		t.Fatal("mutated manifest.json must fail closed in resolveBundledSource")
	}
}

func TestResourceApprovalRevokedConcurrentAndSticky(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir, extPath, _ := setupMultiFileResourceTree(t, 6, 512)
	approval := newTestResourceApproval(t, agentDir)

	// Hammer Revoked() concurrently while mutating an approved file mid-flight.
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

	// Restore original file: revocation must remain sticky.
	if err := os.WriteFile(extPath, origExt, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := approval.Revoked(); err == nil {
		t.Fatal("revocation must remain sticky after restoring approved file")
	}
}

func newPipeBackedTestClient(tb testing.TB, agentDir string) (*Client, func()) {
	tb.Helper()
	fakeBin := filepath.Join(tb.TempDir(), "fake-pi")
	if err := os.WriteFile(fakeBin, []byte("stub"), 0o755); err != nil {
		tb.Fatal(err)
	}
	tb.Setenv(EnvPiRuntimeDir, "")
	tb.Setenv(EnvPiBin, fakeBin)

	dataDir := filepath.Dir(agentDir)
	cli, err := NewClient(dataDir)
	if err != nil {
		tb.Fatal(err)
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})

	src, err := cli.resolveSource()
	if err != nil {
		tb.Fatal(err)
	}
	resolvedAgentDir := resolvePiAgentDir(cli.dataDir, src)
	fp := runtimeFingerprint(resolvedAgentDir, src, cli.extPath)

	cli.procMu.Lock()
	cli.cmd = &exec.Cmd{}
	cli.stdin = pw
	cli.procDone = done
	cli.procFingerprint = fp
	cli.procMu.Unlock()

	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			var req struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			switch req.Type {
			case "get_available_models":
				cli.dispatchLine([]byte(fmt.Sprintf(`{"id":%q,"type":"response","command":"get_available_models","success":true,"data":{"models":[{"provider":"qa","id":"m1","name":"M1","contextWindow":8192}]}}`, req.ID)))
			case "get_state":
				cli.dispatchLine([]byte(fmt.Sprintf(`{"id":%q,"type":"response","command":"get_state","success":true,"data":{"model":{"provider":"qa","id":"m1"}}}`, req.ID)))
			case "prompt":
				cli.dispatchLine([]byte(fmt.Sprintf(`{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`, req.ID)))
				cli.dispatchLine([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}`))
				cli.dispatchLine([]byte(`{"type":"agent_settled","aborted":false}`))
			default:
				cli.dispatchLine([]byte(fmt.Sprintf(`{"id":%q,"type":"response","command":%q,"success":true,"data":{}}`, req.ID, req.Type)))
			}
		}
	}()

	cleanup := func() {
		_ = pw.Close()
		_ = pr.Close()
		<-done
		cli.Close()
	}
	return cli, cleanup
}

func TestTopLevelOperationsScopeEnsureFreshProcess(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir, _, _ := setupMultiFileResourceTree(t, 6, 512)
	cli, cleanup := newPipeBackedTestClient(t, agentDir)
	defer cleanup()

	ctx := context.Background()

	// 1. GetStatus runs ensureFreshProcess once even though it sends get_state.
	cli.freshCheckCount.Store(0)
	st := cli.GetStatus(ctx)
	if !st.Available || !st.Running {
		t.Fatalf("expected running status, got %+v", st)
	}
	if got := cli.freshCheckCount.Load(); got != 1 {
		t.Fatalf("GetStatus ran ensureFreshProcess %d times, want 1", got)
	}

	// 2. ListModels runs ensureFreshProcess once even though it sends get_available_models + get_state.
	cli.freshCheckCount.Store(0)
	models, _, err := cli.ListModels(ctx)
	if err != nil || len(models) == 0 {
		t.Fatalf("ListModels failed: models=%+v err=%v", models, err)
	}
	if got := cli.freshCheckCount.Load(); got != 1 {
		t.Fatalf("ListModels ran ensureFreshProcess %d times, want 1", got)
	}

	// 3. RunTurn runs ensureFreshProcess once even though it sends new_session + set_model + prompt.
	cli.freshCheckCount.Store(0)
	res, err := cli.RunTurn(ctx, TurnRequest{
		Model:       "qa/m1",
		UserMessage: "hello",
	})
	if err != nil || res.FinalText != "ok" {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if got := cli.freshCheckCount.Load(); got != 1 {
		t.Fatalf("RunTurn ran ensureFreshProcess %d times, want 1", got)
	}
}

func BenchmarkRuntimeFingerprintCached(b *testing.B) {
	resetDigestCache()
	resetRuntimeResourcesCache()
	agentDir, extPath, _ := setupMultiFileResourceTree(b, 20, 8192)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	// Warm the cache before timing.
	_ = runtimeFingerprint(agentDir, src, extPath)
	startReads := sharedDigestCache.diskReads.Load()
	startBytes := sharedDigestCache.bytesRead.Load()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = runtimeFingerprint(agentDir, src, extPath)
	}
	b.StopTimer()
	b.ReportMetric(float64(sharedDigestCache.diskReads.Load()-startReads)/float64(b.N), "reads/op")
	b.ReportMetric(float64(sharedDigestCache.bytesRead.Load()-startBytes)/float64(b.N), "disk-bytes/op")
}

func BenchmarkRuntimeFingerprintUncached(b *testing.B) {
	agentDir, extPath, _ := setupMultiFileResourceTree(b, 20, 8192)
	src := PiSource{Kind: "bundled", Bin: "node", Isolated: true}

	resetDigestCache()
	resetRuntimeResourcesCache()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resetDigestCache()
		resetRuntimeResourcesCache()
		_ = runtimeFingerprint(agentDir, src, extPath)
	}
	b.StopTimer()
	b.ReportMetric(float64(sharedDigestCache.diskReads.Load()), "reads/last-op")
	b.ReportMetric(float64(sharedDigestCache.bytesRead.Load()), "disk-bytes/last-op")
}

func BenchmarkResourceApprovalRevokedCached(b *testing.B) {
	resetDigestCache()
	resetRuntimeResourcesCache()
	agentDir, _, _ := setupMultiFileResourceTree(b, 20, 8192)
	res, err := loadRuntimeResources(agentDir)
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

	startReads := sharedDigestCache.diskReads.Load()
	startBytes := sharedDigestCache.bytesRead.Load()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := approval.Revoked(); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(sharedDigestCache.diskReads.Load()-startReads)/float64(b.N), "reads/op")
	b.ReportMetric(float64(sharedDigestCache.bytesRead.Load()-startBytes)/float64(b.N), "disk-bytes/op")
}

func BenchmarkResourceApprovalRevokedUncached(b *testing.B) {
	agentDir, _, _ := setupMultiFileResourceTree(b, 20, 8192)
	res, err := loadRuntimeResources(agentDir)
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
		resetDigestCache()
		resetRuntimeResourcesCache()
		if err := approval.Revoked(); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(sharedDigestCache.diskReads.Load()), "reads/last-op")
	b.ReportMetric(float64(sharedDigestCache.bytesRead.Load()), "disk-bytes/last-op")
}

func BenchmarkRunTurnSubCommands(b *testing.B) {
	resetDigestCache()
	resetRuntimeResourcesCache()
	agentDir, _, _ := setupMultiFileResourceTree(b, 20, 8192)
	cli, cleanup := newPipeBackedTestClient(b, agentDir)
	defer cleanup()

	ctx := context.Background()
	// Warm up one turn.
	if _, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/m1", UserMessage: "warmup"}); err != nil {
		b.Fatal(err)
	}
	cli.freshCheckCount.Store(0)
	startReads := sharedDigestCache.diskReads.Load()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := cli.RunTurn(ctx, TurnRequest{Model: "qa/m1", UserMessage: "hello"}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(cli.freshCheckCount.Load())/float64(b.N), "fresh-checks/op")
	b.ReportMetric(float64(sharedDigestCache.diskReads.Load()-startReads)/float64(b.N), "reads/op")
}
