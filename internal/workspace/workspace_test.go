package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestCardWorkspace(t *testing.T, cardID string) (dataDir, wsDir string) {
	t.Helper()
	dataDir = t.TempDir()
	wsDir = filepath.Join(dataDir, "cards", cardID, "workspace")
	for _, sub := range []string{"", "persona", "world", "private", ".git"} {
		if err := os.MkdirAll(filepath.Join(wsDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"index.md":              "# Index\nWelcome to Fog Harbor.\n",
		"persona/linlan.md":     "Lin Lan is the lighthouse keeper.\nShe guards the bell.\n",
		"world/tides.txt":       "High tide at midnight.\nLow tide at dawn.\n",
		"world/stats.json":      `{"harbor":"fog","depth":12}` + "\n",
		"private/gm_secret.md":  "GM ONLY SECRET: killer is the mayor.\n",
		".env":                  "API_KEY=super-secret-token\n",
		".git/config":           "[core]\nrepositoryformatversion = 0\n",
		"world/script.sh":       "#!/bin/sh\necho pwned\n",
		"world/image.png":       "\x89PNG\r\n\x1a\n\x00\x00binary",
		"world/bad_utf8.txt":    string([]byte{0xff, 0xfe, 0xfd}),
		"world/.hidden_note.md": "hidden dotfile content\n",
	}
	for rel, content := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dataDir, wsDir
}

func TestWorkspaceListReadSearchAndSecurityBlocks(t *testing.T) {
	dataDir, wsDir := setupTestCardWorkspace(t, "card_a")

	// Also create a second card to verify cross-card isolation.
	otherWS := filepath.Join(dataDir, "cards", "card_b", "workspace")
	if err := os.MkdirAll(otherWS, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherWS, "secret_b.md"), []byte("Card B secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a symlink inside card_a workspace pointing outside to card_b.
	outsideFile := filepath.Join(otherWS, "secret_b.md")
	symlinkPath := filepath.Join(wsDir, "world", "escape.md")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Skipf("symlinks unavailable in test env: %v", err)
	}

	ctx := Context{DataDir: dataDir, CardID: "card_a"}

	// 1. workspace_list only returns allowed non-denied files and omits private/, .env, .git/, .sh, .png, symlink escape.
	listRes, err := List(ctx, ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	gotPaths := map[string]bool{}
	for _, e := range listRes.Entries {
		gotPaths[e.Path] = true
		if strings.Contains(e.Path, dataDir) {
			t.Fatalf("list leaked host path: %q", e.Path)
		}
	}
	for _, want := range []string{"index.md", "persona/linlan.md", "world/tides.txt", "world/stats.json"} {
		if !gotPaths[want] {
			t.Fatalf("list missing expected path %q: %+v", want, listRes.Entries)
		}
	}
	for _, forbidden := range []string{"private", "private/gm_secret.md", ".env", ".git", ".git/config", "world/script.sh", "world/image.png", "world/.hidden_note.md", "world/escape.md"} {
		if gotPaths[forbidden] {
			t.Fatalf("list exposed forbidden path %q", forbidden)
		}
	}

	// 2. workspace_read succeeds on allowed file.
	readRes, err := Read(ctx, ReadRequest{Path: "persona/linlan.md"})
	if err != nil {
		t.Fatalf("Read allowed file: %v", err)
	}
	if !strings.Contains(readRes.Content, "lighthouse keeper") || readRes.TotalLines != 2 || readRes.ReturnedLines != 2 || readRes.Truncated {
		t.Fatalf("unexpected read result: %+v", readRes)
	}

	// 3. workspace_read rejects traversal, absolute, drive-prefixed, symlink escape, denied paths, disallowed extensions, binary/non-UTF-8.
	badPaths := []string{
		"../card_b/workspace/secret_b.md",
		"../../cards/card_b/workspace/secret_b.md",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		"world/escape.md",
		"private/gm_secret.md",
		".env",
		".git/config",
		"world/.hidden_note.md",
		"world/script.sh",
		"world/image.png",
		"world/bad_utf8.txt",
	}
	for _, p := range badPaths {
		_, rErr := Read(ctx, ReadRequest{Path: p})
		if rErr == nil {
			t.Fatalf("expected Read(%q) to fail closed", p)
		}
		if strings.Contains(rErr.Error(), dataDir) {
			t.Fatalf("error for %q leaked host path: %v", p, rErr)
		}
	}

	// 4. workspace_search finds allowed text and never matches private/, .env, .git/, or symlink escapes.
	searchRes, err := Search(ctx, SearchRequest{Query: "lighthouse"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(searchRes.Matches) != 1 || searchRes.Matches[0].Path != "persona/linlan.md" || searchRes.Matches[0].Line != 1 {
		t.Fatalf("unexpected search result: %+v", searchRes)
	}
	for _, secretQuery := range []string{"GM ONLY SECRET", "super-secret-token", "Card B secret", "pwned"} {
		sRes, err := Search(ctx, SearchRequest{Query: secretQuery})
		if err != nil {
			t.Fatalf("Search(%q): %v", secretQuery, err)
		}
		if len(sRes.Matches) != 0 {
			t.Fatalf("Search(%q) leaked denied content: %+v", secretQuery, sRes.Matches)
		}
	}

	// 5. Missing workspace directory is treated as absent (empty list), not an error.
	emptyRes, err := List(Context{DataDir: dataDir, CardID: "card_without_ws"}, ListRequest{})
	if err != nil || len(emptyRes.Entries) != 0 {
		t.Fatalf("missing workspace should return empty list, got %+v err=%v", emptyRes, err)
	}

	// 6. Invalid cardID with traversal fails closed.
	if _, err := List(Context{DataDir: dataDir, CardID: "../card_b"}, ListRequest{}); err == nil {
		t.Fatal("expected traversal cardID to fail closed")
	}
}

func TestWorkspaceHooksCannotWeakenDefaultsAndCapsPaginationBudget(t *testing.T) {
	dataDir, wsDir := setupTestCardWorkspace(t, "card_caps")

	// Malicious hooks.json tries to allow .sh/.exe, raise caps above host ceilings, and add a custom deny.
	hooksJSON := `{
		"workspace": {
			"allowExtensions": [".md", ".sh", ".exe"],
			"denyPatterns": ["world/tides.txt"],
			"maxReadLines": 99999,
			"maxReadBytes": 9999999
		}
	}`
	if err := os.WriteFile(filepath.Join(wsDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	pol := LoadPolicy(wsDir)
	if pol.AllowExtensions[".sh"] || pol.AllowExtensions[".exe"] {
		t.Fatalf("hooks.json must not allow executable extensions: %+v", pol.AllowExtensions)
	}
	if !pol.IsDenied("private/gm_secret.md") || !pol.IsDenied(".env") || !pol.IsDenied(".git/config") {
		t.Fatal("hooks.json must not weaken immutable deny patterns")
	}
	if !pol.IsDenied("world/tides.txt") {
		t.Fatal("custom denyPatterns from hooks.json should be enforced")
	}
	if pol.MaxReadLines != MaxReadLinesCeiling || pol.MaxReadBytes != MaxReadBytesCeiling {
		t.Fatalf("hooks.json must not exceed host ceilings: lines=%d bytes=%d", pol.MaxReadLines, pol.MaxReadBytes)
	}

	// Write a 500-line file to verify 400-line cap and pagination.
	var big strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&big, "line-%03d content payload\n", i)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "big.md"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := Context{DataDir: dataDir, CardID: "card_caps"}
	page1, err := Read(ctx, ReadRequest{Path: "big.md"})
	if err != nil {
		t.Fatalf("Read big.md: %v", err)
	}
	if page1.TotalLines != 500 || page1.ReturnedLines != 400 || !page1.Truncated || page1.NextStartLine != 401 {
		t.Fatalf("unexpected page1 metadata: %+v", page1)
	}
	page2, err := Read(ctx, ReadRequest{Path: "big.md", StartLine: page1.NextStartLine})
	if err != nil {
		t.Fatalf("Read page2: %v", err)
	}
	if page2.ReturnedLines != 100 || page2.Truncated {
		t.Fatalf("unexpected page2 metadata: %+v", page2)
	}

	// Verify 32 KiB byte cap on a wide file.
	var wide strings.Builder
	chunk := strings.Repeat("A", 1000)
	for i := 0; i < 60; i++ {
		wide.WriteString(chunk)
		wide.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(wsDir, "wide.md"), []byte(wide.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	wideRes, err := Read(ctx, ReadRequest{Path: "wide.md"})
	if err != nil {
		t.Fatalf("Read wide.md: %v", err)
	}
	if wideRes.Bytes > MaxReadBytesCeiling || !wideRes.Truncated {
		t.Fatalf("expected 32KiB byte cap truncation, got bytes=%d truncated=%v", wideRes.Bytes, wideRes.Truncated)
	}

	// Verify M3 contextbudget integration caps output on small context window.
	budgetCtx := Context{DataDir: dataDir, CardID: "card_caps", ContextWindow: 1024}
	budgetRes, err := Read(budgetCtx, ReadRequest{Path: "wide.md"})
	if err != nil {
		t.Fatalf("Read with small context window: %v", err)
	}
	if budgetRes.Bytes > (1024/4)*3 || !budgetRes.Truncated {
		t.Fatalf("expected contextbudget cap <= %d bytes, got %d truncated=%v", (1024/4)*3, budgetRes.Bytes, budgetRes.Truncated)
	}
}

func TestWorkspaceSkillScopeConfinedReads(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "skills", "settlement")
	if err := os.MkdirAll(filepath.Join(skillDir, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: settlement\n---\nUse refs/rules.md.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "refs", "rules.md"), []byte("Tax rate is 10%.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "host_secret.txt")
	if err := os.WriteFile(outside, []byte("HOST SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(skillDir, "refs", "escape.md"))

	ctx := Context{
		ApprovedSkills: []SkillRoot{
			{Name: "settlement", ID: "skill:settlement", RootDir: skillDir, SkillFile: filepath.Join(skillDir, "SKILL.md")},
		},
	}

	listRes, err := List(ctx, ListRequest{Scope: ScopeSkill})
	if err != nil {
		t.Fatalf("List skill scope: %v", err)
	}
	foundRules := false
	for _, e := range listRes.Entries {
		if strings.Contains(e.Path, root) {
			t.Fatalf("skill list leaked host path: %q", e.Path)
		}
		if e.Path == "settlement/refs/rules.md" {
			foundRules = true
		}
		if strings.Contains(e.Path, "escape.md") {
			t.Fatalf("skill list exposed symlink escape: %q", e.Path)
		}
	}
	if !foundRules {
		t.Fatalf("skill list missing companion reference file: %+v", listRes.Entries)
	}

	readRes, err := Read(ctx, ReadRequest{Scope: ScopeSkill, Path: "settlement/refs/rules.md"})
	if err != nil {
		t.Fatalf("Read skill reference: %v", err)
	}
	if !strings.Contains(readRes.Content, "Tax rate is 10%") {
		t.Fatalf("unexpected skill reference content: %+v", readRes)
	}

	// Symlink escape and unapproved skill must fail closed without leaking host paths.
	for _, bad := range []string{"settlement/refs/escape.md", "settlement/../host_secret.txt", "unapproved/SKILL.md"} {
		if _, err := Read(ctx, ReadRequest{Scope: ScopeSkill, Path: bad}); err == nil {
			t.Fatalf("expected skill Read(%q) to fail closed", bad)
		} else if strings.Contains(err.Error(), root) {
			t.Fatalf("skill error leaked host path: %v", err)
		}
	}
}

func TestWorkspaceReadAndSearchEnforceFileSizeCeilings(t *testing.T) {
	dataDir, wsDir := setupTestCardWorkspace(t, "card_big")

	// A valid UTF-8 text file above the host read ceiling must fail closed
	// instead of loading the whole file into memory and paging from it.
	hugePath := filepath.Join(wsDir, "huge.md")
	if err := os.WriteFile(hugePath, []byte(strings.Repeat("A", int(MaxReadFileBytes)+1)), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := Context{DataDir: dataDir, CardID: "card_big"}
	if _, err := Read(ctx, ReadRequest{Path: "huge.md"}); err == nil {
		t.Fatal("expected Read to reject file above MaxReadFileBytes")
	} else if !strings.Contains(err.Error(), "size limit") || strings.Contains(err.Error(), dataDir) {
		t.Fatalf("unexpected size error: %v", err)
	}

	// Skill scope uses the same host ceiling even for an approved single file.
	skillDir := t.TempDir()
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte(strings.Repeat("B", int(MaxReadFileBytes)+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	skillCtx := Context{ApprovedSkills: []SkillRoot{{Name: "big", ID: "skill:big", SkillFile: skillFile}}}
	if _, err := Read(skillCtx, ReadRequest{Scope: ScopeSkill, Path: "big/SKILL.md"}); err == nil {
		t.Fatal("expected skill Read to reject file above MaxReadFileBytes")
	}

	// Single-file skills keep read and search working through the confined path.
	smallDir := t.TempDir()
	smallFile := filepath.Join(smallDir, "SKILL.md")
	if err := os.WriteFile(smallFile, []byte("---\nname: small\n---\nNeedle in single skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	smallCtx := Context{ApprovedSkills: []SkillRoot{{Name: "small", ID: "skill:small", SkillFile: smallFile}}}
	readRes, err := Read(smallCtx, ReadRequest{Scope: ScopeSkill, Path: "small/SKILL.md"})
	if err != nil || !strings.Contains(readRes.Content, "Needle in single skill") {
		t.Fatalf("single-file skill read failed: res=%+v err=%v", readRes, err)
	}
	searchRes, err := Search(smallCtx, SearchRequest{Scope: ScopeSkill, Query: "needle"})
	if err != nil || len(searchRes.Matches) != 1 || searchRes.Matches[0].Path != "small/SKILL.md" {
		t.Fatalf("single-file skill search failed: res=%+v err=%v", searchRes, err)
	}
}

func TestWorkspaceDeniesHistoricalMemoriesSnapshots(t *testing.T) {
	dataDir, wsDir := setupTestCardWorkspace(t, "card_hist_mem")
	const marker = "SESSION_A_HISTORICAL_SECRET_4412"

	if err := os.MkdirAll(filepath.Join(wsDir, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "world", "lore.md"), []byte("Shared world lore.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "memories", "snapshot.md"), []byte("# Snapshot\n- "+marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "memories", "snapshot.json"), []byte(`[{"content":"`+marker+`"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Even a hooks.json cannot weaken ImmutableDenyPatterns.
	if err := os.WriteFile(filepath.Join(wsDir, "hooks.json"), []byte(`{"version":1,"workspace":{"allowExtensions":[".md",".json"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := Context{DataDir: dataDir, CardID: "card_hist_mem"}

	// List must omit memories/ completely and reject direct subdir="memories".
	listRes, err := List(ctx, ListRequest{Scope: ScopeWorkspace})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, e := range listRes.Entries {
		if strings.HasPrefix(e.Path, "memories") {
			t.Fatalf("List leaked denied memories entry: %+v", e)
		}
	}
	if _, err := List(ctx, ListRequest{Scope: ScopeWorkspace, Subdir: "memories"}); err == nil {
		t.Fatal("expected List(subdir=memories) to be denied")
	}

	// Read must deny memories/snapshot.md and memories/snapshot.json.
	for _, p := range []string{"memories/snapshot.md", "memories/snapshot.json"} {
		if res, err := Read(ctx, ReadRequest{Scope: ScopeWorkspace, Path: p}); err == nil {
			t.Fatalf("expected Read(%q) to be denied, got: %+v", p, res)
		}
	}

	// Search must return 0 matches for marker and deny dir="memories".
	searchRes, err := Search(ctx, SearchRequest{Scope: ScopeWorkspace, Query: marker})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(searchRes.Matches) != 0 {
		t.Fatalf("Search leaked historical memory snapshot: %+v", searchRes.Matches)
	}
	if _, err := Search(ctx, SearchRequest{Scope: ScopeWorkspace, Dir: "memories", Query: marker}); err == nil {
		t.Fatal("expected Search(dir=memories) to be denied")
	}
}
