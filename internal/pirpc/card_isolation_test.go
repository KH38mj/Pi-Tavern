package pirpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func setupScopedAgentDir(t *testing.T) (agentDir, extA, skillA, skillB, mcpPath string) {
	t.Helper()
	agentDir = t.TempDir()
	for _, d := range []string{"extensions", "skills/alpha", "skills/beta", "prompts"} {
		if err := os.MkdirAll(filepath.Join(agentDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	extA = filepath.Join(agentDir, "extensions", "ext_a.ts")
	if err := os.WriteFile(extA, []byte("export default function(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillA = filepath.Join(agentDir, "skills", "alpha")
	if err := os.WriteFile(filepath.Join(skillA, "SKILL.md"), []byte("---\nname: alpha_skill\n---\nAlpha rules.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillA, "ref.md"), []byte("Alpha companion reference.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillB = filepath.Join(agentDir, "skills", "beta")
	if err := os.WriteFile(filepath.Join(skillB, "SKILL.md"), []byte("---\nname: beta_skill\n---\nBeta rules.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mcpPath = filepath.Join(agentDir, "mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"calc":{"command":"node","args":["calc.js"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return agentDir, extA, skillA, skillB, mcpPath
}

func TestScopedGrantsIsolateCardsVersionsAndExpiry(t *testing.T) {
	agentDir, extA, skillA, _, mcpPath := setupScopedAgentDir(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	future := now.Add(10 * time.Minute).Format(time.RFC3339)
	past := now.Add(-1 * time.Minute).Format(time.RFC3339)

	manifest := `{
		"grants": [
			{
				"id": "grant-card-a",
				"card_id": "card_a",
				"card_version": "1.0",
				"expires_at": "` + future + `",
				"extensions": ["extensions/ext_a.ts"],
				"skills": ["skills/alpha"],
				"mcpConfig": "mcp.json"
			},
			{
				"id": "grant-expired",
				"card_id": "card_b",
				"expires_at": "` + past + `",
				"skills": ["skills/beta"]
			}
		]
	}`
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Card A v1.0 receives its approved resources.
	resA, expA, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{CardID: "card_a", CardVersion: "1.0"}, now)
	if err != nil {
		t.Fatalf("loadRuntimeResourcesForScope(card_a v1.0): %v", err)
	}
	if len(resA.Extensions) != 1 || resA.Extensions[0] != extA || len(resA.Skills) != 1 || resA.Skills[0] != skillA || resA.MCPConfig != mcpPath {
		t.Fatalf("unexpected resources for card_a: %+v", resA)
	}
	if expA.IsZero() {
		t.Fatal("expected earliestExpiry to be recorded for card_a")
	}

	// Card B must receive zero resources (Card A grant does not leak, Card B grant is expired).
	resB, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{CardID: "card_b"}, now)
	if err != nil {
		t.Fatalf("loadRuntimeResourcesForScope(card_b): %v", err)
	}
	if len(resB.Extensions) != 0 || len(resB.Skills) != 0 || resB.MCPConfig != "" {
		t.Fatalf("card_b must not inherit card_a or expired grants: %+v", resB)
	}

	// Updating Card A version to 2.0 invalidates v1.0 grant.
	resAv2, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{CardID: "card_a", CardVersion: "2.0"}, now)
	if err != nil {
		t.Fatalf("loadRuntimeResourcesForScope(card_a v2.0): %v", err)
	}
	if len(resAv2.Extensions) != 0 || len(resAv2.Skills) != 0 || resAv2.MCPConfig != "" {
		t.Fatalf("card_a v2.0 must not inherit v1.0 grants: %+v", resAv2)
	}

	// Runtime fingerprint differs across cards and versions so ensureFreshProcess restarts Pi.
	src := PiSource{Kind: "bundled", Bin: "node", BaseArgs: []string{"cli.js"}}
	fpA := runtimeFingerprintForScope(agentDir, src, "bridge.ts", ResourceScope{CardID: "card_a", CardVersion: "1.0"}, now)
	fpB := runtimeFingerprintForScope(agentDir, src, "bridge.ts", ResourceScope{CardID: "card_b"}, now)
	fpAv2 := runtimeFingerprintForScope(agentDir, src, "bridge.ts", ResourceScope{CardID: "card_a", CardVersion: "2.0"}, now)
	if fpA == fpB || fpA == fpAv2 {
		t.Fatalf("fingerprints must differ across card switches and version updates: A=%s B=%s Av2=%s", fpA, fpB, fpAv2)
	}

	// Mid-turn expiry triggers sticky revocation in ResourceApproval.
	curNow := now
	approval, err := captureApprovalAt(agentDir, ResourceScope{CardID: "card_a", CardVersion: "1.0"}, func() time.Time { return curNow })
	if err != nil || approval == nil {
		t.Fatalf("captureApprovalAt: approval=%v err=%v", approval, err)
	}
	if err := approval.Revoked(); err != nil {
		t.Fatalf("approval should be valid before expiry: %v", err)
	}
	curNow = now.Add(15 * time.Minute)
	if err := approval.Revoked(); err == nil {
		t.Fatal("approval must fail closed after grant expires")
	} else if strings.Contains(err.Error(), agentDir) {
		t.Fatalf("expiry error leaked host path: %v", err)
	}
}

func TestBridgeExtensionHasNoNodeFSAndNoHostSkillPaths(t *testing.T) {
	tpl := BridgeExtensionTS
	for _, forbidden := range []string{`node:fs`, `fs.readFileSync`, `<location>`, `skill.filePath`} {
		if strings.Contains(tpl, forbidden) {
			t.Fatalf("bridge extension must not contain %q", forbidden)
		}
	}
	for _, required := range []string{`/tool/skill_read`, `<id>`, `skill:`} {
		if !strings.Contains(tpl, required) {
			t.Fatalf("bridge extension missing %q", required)
		}
	}
	// Verify builtin filesystem & shell tools remain excluded in launch.go.
	args := strings.Join(buildRPCArgs(PiSource{Kind: "bundled", BaseArgs: []string{"cli.js"}}, "bridge.ts"), " ")
	for _, required := range []string{"--no-builtin-tools", "--exclude-tools", "bash,read,edit,write,grep,find,ls"} {
		if !strings.Contains(args, required) {
			t.Fatalf("launch args missing %q: %s", required, args)
		}
	}
}

func TestBridgeSkillReadAndWorkspaceRoutesEnforceApprovalAndConfinement(t *testing.T) {
	agentDir, _, skillA, _, _ := setupScopedAgentDir(t)
	outside := filepath.Join(filepath.Dir(agentDir), "outside_secret.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(skillA, "escape.md"))

	manifest := `{"card_id":"card_a","skills":["skills/alpha"]}`
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	approval, err := captureApprovalAt(agentDir, ResourceScope{CardID: "card_a"}, func() time.Time { return now })
	if err != nil || approval == nil {
		t.Fatalf("captureApprovalAt: %v", err)
	}

	c := &Client{bridgeToken: "tok-sec"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatalf("startBridgeHTTP: %v", err)
	}
	defer c.Close()

	c.turnMu.Lock()
	c.activeTurn = TurnContext{Active: true}
	c.activeApproval = approval
	c.activeTools = ToolHandlers{
		OnWorkspaceListCall: func(_ string, req workspace.ListRequest) (string, error) {
			return `{"scope":"` + req.Scope + `","entries":[]}`, nil
		},
	}
	c.turnMu.Unlock()

	post := func(path string, payload map[string]any) (string, bool) {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, c.bridgeURL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer tok-sec")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out struct {
			Result  string `json:"result"`
			IsError bool   `json:"isError"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if strings.Contains(out.Result, agentDir) || strings.Contains(out.Result, outside) {
			t.Fatalf("bridge response leaked host path: %q", out.Result)
		}
		return out.Result, out.IsError
	}

	// 1. Reading approved skill by name and by opaque ID works.
	res, isErr := post("/tool/skill_read", map[string]any{"name": "alpha_skill"})
	if isErr || !strings.Contains(res, "Alpha rules.") {
		t.Fatalf("skill_read by name failed: isErr=%v res=%q", isErr, res)
	}
	res, isErr = post("/tool/skill_read", map[string]any{"id": "skill:alpha_skill", "path": "ref.md"})
	if isErr || !strings.Contains(res, "Alpha companion reference.") {
		t.Fatalf("skill_read companion ref failed: isErr=%v res=%q", isErr, res)
	}

	// 2. Symlink escape and traversal fail closed.
	for _, badPath := range []string{"escape.md", "../outside_secret.txt", "/etc/passwd"} {
		_, isErr = post("/tool/skill_read", map[string]any{"name": "alpha_skill", "path": badPath})
		if !isErr {
			t.Fatalf("expected skill_read(%q) to fail closed", badPath)
		}
	}

	// 3. Strict view blocks both /tool/skill_read and /tool/workspace_list.
	c.turnMu.Lock()
	c.activeTurn.StrictView = true
	c.turnMu.Unlock()
	if _, isErr = post("/tool/skill_read", map[string]any{"name": "alpha_skill"}); !isErr {
		t.Fatal("strictView must block /tool/skill_read")
	}
	if _, isErr = post("/tool/workspace_list", map[string]any{"scope": "workspace"}); !isErr {
		t.Fatal("strictView must block /tool/workspace_list")
	}

	// 4. Single-batch blocks both /tool/skill_read and /tool/workspace_list.
	c.turnMu.Lock()
	c.activeTurn.StrictView = false
	c.activeTurn.SingleBatchInput = 1000
	c.turnMu.Unlock()
	if _, isErr = post("/tool/skill_read", map[string]any{"name": "alpha_skill"}); !isErr {
		t.Fatal("singleBatch must block /tool/skill_read")
	}
	if _, isErr = post("/tool/workspace_list", map[string]any{"scope": "workspace"}); !isErr {
		t.Fatal("singleBatch must block /tool/workspace_list")
	}

	// 5. Revoking manifest blocks subsequent /tool/skill_read and /tool/workspace_list immediately.
	c.turnMu.Lock()
	c.activeTurn.SingleBatchInput = 0
	c.turnMu.Unlock()
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, isErr = post("/tool/skill_read", map[string]any{"name": "alpha_skill"}); !isErr {
		t.Fatal("revoked grant must block /tool/skill_read")
	}
	if _, isErr = post("/tool/workspace_list", map[string]any{"scope": "workspace"}); !isErr {
		t.Fatal("revoked grant must block /tool/workspace_list")
	}
}

func TestStrictViewRejectsCardScopedGrantExtension(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	t.Setenv(EnvPiRuntimeDir, rt.root)
	t.Setenv(EnvPiBin, "")
	dataDir := t.TempDir()
	agentDir := filepath.Join(dataDir, "pi")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "ext.ts"), []byte("export default function () {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{"grants":[{"id":"g-card-x","card_id":"card_x","extensions":["ext.ts"]}]}`
	if err := os.WriteFile(filepath.Join(agentDir, runtimeResourcesFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, err := NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_, runErr := cli.RunTurn(context.Background(), TurnRequest{
		StrictView: true, ViewID: "view-1", CardID: "card_x", UserMessage: "hi",
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "严格视角") {
		t.Fatalf("card-scoped extension grant must fail strict view, got %v", runErr)
	}
	assertNoPiProcess(t, cli)
}
