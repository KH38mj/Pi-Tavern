package card

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseHooksJSONValidWorkspaceAndRules(t *testing.T) {
	raw := `{
		"version": 1,
		"workspace": {
			"allowExtensions": [".md", ".txt"],
			"denyPatterns": ["secrets/**", "*.bak"],
			"maxReadLines": 200,
			"maxReadBytes": 16384
		},
		"sessionStart": {
			"injectFiles": ["index.md", "persona/core.md"],
			"injectTailLines": [
				{"path": "logs/recap.txt", "lines": 25}
			]
		},
		"rules": [
			{
				"id": "r_combat",
				"name": "Combat Reminder",
				"lifecycle": "before_send",
				"when": {
					"minTurn": 1,
					"maxTurn": 50,
					"turnMod": 2,
					"runtime": "direct",
					"vars": [
						{"key": "stats.hp", "op": "lte", "value": 30},
						{"key": "mode", "op": "eq", "value": "battle"}
					],
					"userMessageRegex": "(?i)attack|cast",
					"once": false,
					"cooldownTurns": 1
				},
				"inject": {
					"slot": "tail_required",
					"content": "Low HP warning for {{user}}."
				},
				"sampling": {
					"maxTokens": 1024,
					"stop": ["</TURN>"]
				}
			},
			{
				"id": "r_after",
				"lifecycle": "after_response",
				"afterResponse": {
					"traceNote": "Turn completed cleanly"
				}
			}
		]
	}`
	cfg, err := ParseHooksJSON([]byte(raw), HookSourceWorkspace)
	if err != nil {
		t.Fatalf("ParseHooksJSON valid failed: %v", err)
	}
	if cfg.Version != 1 || cfg.SessionStart == nil || len(cfg.SessionStart.InjectFiles) != 2 || len(cfg.SessionStart.InjectTailLines) != 1 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if len(cfg.Rules) != 2 || !cfg.Rules[0].IsEnabled() {
		t.Fatalf("unexpected parsed rules: %+v", cfg.Rules)
	}
	eff := cfg.EffectiveWorkspacePolicy()
	if eff.MaxReadLines != 200 || eff.MaxReadBytes != 16384 {
		t.Fatalf("unexpected effective caps: %+v", eff)
	}
	// Built-in denyPatterns must always remain present alongside custom patterns.
	for _, want := range []string{"**/.env", "**/.git/**", "private/**", "secrets/**", "*.bak"} {
		found := false
		for _, got := range eff.DenyPatterns {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("effective denyPatterns missing %q: %v", want, eff.DenyPatterns)
		}
	}
}

func TestParseHooksJSONRejectsUnsafeAndUnknownFields(t *testing.T) {
	cases := []struct {
		name   string
		source HookSource
		json   string
		want   string
	}{
		{
			name:   "unknown top-level key",
			source: HookSourceWorkspace,
			json:   `{"version":1,"command":"rm -rf /"}`,
			want:   "unknown field",
		},
		{
			name:   "script execution field in rule",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"x","script":"process.exit(1)","inject":{"slot":"tail_optional","content":"hi"}}]}`,
			want:   "unknown field",
		},
		{
			name:   "unsupported version",
			source: HookSourceWorkspace,
			json:   `{"version":2}`,
			want:   "version must be 1",
		},
		{
			name:   "trailing json data",
			source: HookSourceWorkspace,
			json:   `{"version":1}{"extra":true}`,
			want:   "trailing data",
		},
		{
			name:   "prefix mutation slot system",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"bad","inject":{"slot":"system","content":"pwn"}}]}`,
			want:   "prefix/system mutation is forbidden",
		},
		{
			name:   "prefix mutation slot msgs[0]",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"bad","inject":{"slot":"msgs[0]","content":"pwn"}}]}`,
			want:   "prefix/system mutation is forbidden",
		},
		{
			name:   "disallowed executable extension",
			source: HookSourceWorkspace,
			json:   `{"version":1,"workspace":{"allowExtensions":[".md",".sh"]}}`,
			want:   "not an allowed safe plain-text extension",
		},
		{
			name:   "disallowed js extension",
			source: HookSourceWorkspace,
			json:   `{"version":1,"workspace":{"allowExtensions":[".js"]}}`,
			want:   "not an allowed safe plain-text extension",
		},
		{
			name:   "maxReadLines exceeds host ceiling",
			source: HookSourceWorkspace,
			json:   `{"version":1,"workspace":{"maxReadLines":5000}}`,
			want:   "maxReadLines must be between",
		},
		{
			name:   "maxReadBytes exceeds host ceiling",
			source: HookSourceWorkspace,
			json:   `{"version":1,"workspace":{"maxReadBytes":999999}}`,
			want:   "maxReadBytes must be between",
		},
		{
			name:   "path traversal in injectFiles",
			source: HookSourceWorkspace,
			json:   `{"version":1,"sessionStart":{"injectFiles":["../secret.md"]}}`,
			want:   "path traversal is forbidden",
		},
		{
			name:   "absolute path in injectFiles",
			source: HookSourceWorkspace,
			json:   `{"version":1,"sessionStart":{"injectFiles":["/etc/passwd.txt"]}}`,
			want:   "must be relative",
		},
		{
			name:   "builtin denylist private directory",
			source: HookSourceWorkspace,
			json:   `{"version":1,"sessionStart":{"injectFiles":["private/secret.md"]}}`,
			want:   "blocked by workspace denyPatterns",
		},
		{
			name:   "builtin denylist .git",
			source: HookSourceWorkspace,
			json:   `{"version":1,"sessionStart":{"injectFiles":[".git/config.txt"]}}`,
			want:   "blocked by workspace denyPatterns",
		},
		{
			name:   "preset attempting workspace policy",
			source: HookSourcePreset,
			json:   `{"version":1,"workspace":{"maxReadLines":100}}`,
			want:   "cannot configure workspace",
		},
		{
			name:   "preset attempting sessionStart file injection",
			source: HookSourcePreset,
			json:   `{"version":1,"sessionStart":{"injectFiles":["index.md"]}}`,
			want:   "cannot use sessionStart",
		},
		{
			name:   "preset attempting inject.file",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"r","inject":{"slot":"tail_optional","file":"index.md"}}]}`,
			want:   "cannot read filesystem",
		},
		{
			name:   "invalid regex pattern",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"r","when":{"userMessageRegex":"[unclosed"},"inject":{"slot":"tail_optional","content":"hi"}}]}`,
			want:   "invalid RE2 pattern",
		},
		{
			name:   "after_response cannot inject",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"r","lifecycle":"after_response","inject":{"slot":"tail_optional","content":"hi"}}]}`,
			want:   "cannot perform inject",
		},
		{
			name:   "sampling maxTokens over ceiling",
			source: HookSourcePreset,
			json:   `{"version":1,"rules":[{"id":"r","sampling":{"maxTokens":999999}}]}`,
			want:   "sampling.maxTokens must be between",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseHooksJSON([]byte(tc.json), tc.source)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestWorkspaceConfinementSymlinkAndCaps(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "workspace")
	outside := filepath.Join(tmp, "outside.md")
	if err := os.MkdirAll(filepath.Join(ws, "private"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "notes"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("OUTSIDE SECRET"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "private", "secret.md"), []byte("PRIVATE"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("API_KEY=123"), 0644); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, 20)
	for i := range lines {
		lines[i] = "line-" + string(rune('a'+i))
	}
	if err := os.WriteFile(filepath.Join(ws, "notes", "log.md"), []byte(strings.Join(lines, "\n")), 0644); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing outside workspace must be rejected.
	escapeLink := filepath.Join(ws, "escape.md")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	policy := (&HooksConfig{
		Version: 1,
		Workspace: &WorkspacePolicy{
			DenyPatterns: []string{"notes/blocked*.md"},
		},
	}).EffectiveWorkspacePolicy()
	policy.MaxReadLines = 5

	if _, _, err := ReadWorkspaceFile(ws, "escape.md", policy); err == nil || (!strings.Contains(err.Error(), "symlink") && !strings.Contains(err.Error(), "redirected")) {
		t.Fatalf("expected symlink escape rejection, got: %v", err)
	}
	if _, _, err := ReadWorkspaceFile(ws, "private/secret.md", policy); err == nil || !strings.Contains(err.Error(), "denyPatterns") {
		t.Fatalf("expected private/ deny rejection, got: %v", err)
	}
	if _, _, err := ReadWorkspaceFile(ws, ".env", policy); err == nil {
		t.Fatalf("expected .env rejection, got nil")
	}

	// ReadWorkspaceFile caps at MaxReadLines=5.
	got, truncated, err := ReadWorkspaceFile(ws, "notes/log.md", policy)
	if err != nil {
		t.Fatalf("ReadWorkspaceFile: %v", err)
	}
	if !truncated || got != "line-a\nline-b\nline-c\nline-d\nline-e" {
		t.Fatalf("unexpected capped read: truncated=%v got=%q", truncated, got)
	}

	// ReadWorkspaceTailLines reads trailing 3 lines cleanly.
	tailGot, _, err := ReadWorkspaceTailLines(ws, "notes/log.md", 3, policy)
	if err != nil {
		t.Fatalf("ReadWorkspaceTailLines: %v", err)
	}
	if tailGot != "line-r\nline-s\nline-t" {
		t.Fatalf("unexpected tail lines: %q", tailGot)
	}

	// LoadHooksManifest rejects symlink escape outside workspace.
	outsideHooks := filepath.Join(tmp, "outside-hooks.json")
	_ = os.WriteFile(outsideHooks, []byte(`{"version":1}`), 0644)
	_ = os.Symlink(outsideHooks, filepath.Join(ws, "hooks.json"))
	if _, err := LoadHooksManifest(ws, "hooks.json", HookSourceWorkspace); err == nil || (!strings.Contains(err.Error(), "outside root") && !strings.Contains(err.Error(), "redirected")) {
		t.Fatalf("expected manifest symlink escape rejection, got: %v", err)
	}
}

func TestPresetParseEmbeddedHooksAndCompatibility(t *testing.T) {
	validPreset := map[string]any{
		"temperature": 0.8,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "Style prompt", "enabled": true},
			{"identifier": "chatHistory", "marker": true, "enabled": true},
		},
		"extensions": map[string]any{
			"hooks": map[string]any{
				"version": 1,
				"rules": []map[string]any{
					{
						"id":        "scene_hint",
						"lifecycle": "before_send",
						"inject": map[string]any{
							"slot":    "tail_optional",
							"content": "Keep pacing taut.",
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(validPreset)
	parsed, err := ParsePresetBytes(b, "HooksPreset")
	if err != nil {
		t.Fatalf("ParsePresetBytes valid: %v", err)
	}
	if parsed.Hooks == nil || parsed.Scripts.DeclarativeHooks == nil || len(parsed.Hooks.Rules) != 1 {
		t.Fatalf("expected parsed declarative hooks, got %+v", parsed.Hooks)
	}
	if parsed.Compatibility.DeclarativeHooksStatus != "active" || parsed.Compatibility.DeclarativeHooksCount != 1 {
		t.Fatalf("unexpected compatibility status: %+v", parsed.Compatibility)
	}

	// Invalid embedded hooks must fail closed (nil Hooks) and surface clear warnings.
	invalidPreset := map[string]any{
		"temperature": 0.8,
		"prompts": []map[string]any{
			{"identifier": "style", "role": "system", "content": "Style prompt", "enabled": true},
		},
		"hooks": map[string]any{
			"version": 1,
			"rules": []map[string]any{
				{
					"id": "bad_prefix",
					"inject": map[string]any{
						"slot":    "system",
						"content": "Attempt prefix hijack",
					},
				},
			},
		},
	}
	b2, _ := json.Marshal(invalidPreset)
	parsedInvalid, err := ParsePresetBytes(b2, "InvalidHooksPreset")
	if err != nil {
		t.Fatalf("ParsePresetBytes invalid hooks should not crash preset import: %v", err)
	}
	if parsedInvalid.Hooks != nil || parsedInvalid.Scripts.DeclarativeHooks != nil {
		t.Fatalf("invalid hooks must fail closed and remain nil")
	}
	if parsedInvalid.Compatibility.DeclarativeHooksStatus != "invalid" || len(parsedInvalid.Compatibility.DeclarativeHooksWarnings) == 0 {
		t.Fatalf("expected invalid status and warning, got %+v", parsedInvalid.Compatibility)
	}
}
