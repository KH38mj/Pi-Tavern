package pirpc

import (
	"fmt"
	"os"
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

	// approvalPathDigest and ResourceApproval.Revoked always hash content directly
	// from disk (never relying on writer-controlled metadata), while remaining valid.
	approval := newTestResourceApproval(t, agentDir)
	if err := approval.Revoked(); err != nil {
		t.Fatalf("fresh approval unexpectedly revoked: %v", err)
	}
	if got := approvalPathDigest(skillDir); got == "" || got == "missing" {
		t.Fatalf("unexpected skill digest: %q", got)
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

	// Deleting a referenced extension file must fail loadRuntimeResourcesForScopeCached (fail closed).
	ageTreeFiles(t, agentDir, time.Now().Add(-2*time.Second))
	if _, _, err := loadRuntimeResourcesForScopeCached(agentDir, ResourceScope{}, time.Now()); err != nil {
		t.Fatalf("expected valid resources before delete: %v", err)
	}
	if err := os.Remove(extPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadRuntimeResourcesForScopeCached(agentDir, ResourceScope{}, time.Now()); err == nil {
		t.Fatal("deleting referenced extension must fail loadRuntimeResourcesForScopeCached")
	}
	if fpDel := runtimeFingerprint(agentDir, src, extPath); fpDel == fpProf {
		t.Fatal("deleting referenced extension must invalidate runtimeFingerprint")
	}

	// Deleting runtime-resources.json returns empty resources cleanly.
	if err := os.Remove(filepath.Join(agentDir, runtimeResourcesFile)); err != nil {
		t.Fatal(err)
	}
	emptyRes, _, err := loadRuntimeResourcesForScopeCached(agentDir, ResourceScope{}, time.Now())
	if err != nil {
		t.Fatalf("missing manifest should return empty resources, got err: %v", err)
	}
	if len(emptyRes.Extensions) != 0 || len(emptyRes.Skills) != 0 || emptyRes.MCPConfig != "" {
		t.Fatalf("expected empty resources after manifest deletion, got %+v", emptyRes)
	}
}

func TestRuntimeResourcesCacheScopeAndExpiryInvalidation(t *testing.T) {
	resetDigestCache()
	resetRuntimeResourcesCache()

	agentDir := filepath.Join(t.TempDir(), "pi")
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extA := filepath.Join(extDir, "a.ts")
	extB := filepath.Join(extDir, "b.ts")
	if err := os.WriteFile(extA, []byte("export default 'a';"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extB, []byte("export default 'b';"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseNow := time.Now().UTC().Truncate(time.Second)
	expiry := baseNow.Add(10 * time.Second)
	manifest := fmt.Sprintf(`{"grants":[{"card_id":"card-a","expires_at":%q,"extensions":["extensions/a.ts"]},{"card_id":"card-b","extensions":["extensions/b.ts"]}]}`, expiry.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	ageTreeFiles(t, agentDir, baseNow.Add(-5*time.Second))

	scopeA := ResourceScope{CardID: "card-a"}
	scopeB := ResourceScope{CardID: "card-b"}

	resA1, expA1, err := loadRuntimeResourcesForScopeCached(agentDir, scopeA, baseNow)
	if err != nil {
		t.Fatalf("load scopeA failed: %v", err)
	}
	if len(resA1.Extensions) != 1 || filepath.Base(resA1.Extensions[0]) != "a.ts" || !expA1.Equal(expiry) {
		t.Fatalf("unexpected scopeA resources: %+v exp=%v", resA1, expA1)
	}
	parsesAfterA := runtimeResourcesParseCount.Load()

	// Cache hit for scopeA before expiry.
	resA2, _, err := loadRuntimeResourcesForScopeCached(agentDir, scopeA, baseNow.Add(time.Second))
	if err != nil {
		t.Fatalf("cached load scopeA failed: %v", err)
	}
	if len(resA2.Extensions) != 1 || runtimeResourcesParseCount.Load() != parsesAfterA {
		t.Fatalf("expected cache hit for scopeA before expiry, parses=%d", runtimeResourcesParseCount.Load())
	}

	// Different card scope must not receive scopeA's cached resources.
	resB, _, err := loadRuntimeResourcesForScopeCached(agentDir, scopeB, baseNow.Add(time.Second))
	if err != nil {
		t.Fatalf("load scopeB failed: %v", err)
	}
	if len(resB.Extensions) != 1 || filepath.Base(resB.Extensions[0]) != "b.ts" {
		t.Fatalf("unexpected scopeB resources: %+v", resB)
	}

	// Once expiry passes, scopeA cache entry must invalidate and drop expired extension.
	resAExpired, _, err := loadRuntimeResourcesForScopeCached(agentDir, scopeA, expiry.Add(time.Second))
	if err != nil {
		t.Fatalf("post-expiry load scopeA failed: %v", err)
	}
	if len(resAExpired.Extensions) != 0 {
		t.Fatalf("expected expired grant to be dropped, got %+v", resAExpired)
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
