package card

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHooksShareWorkspacePolicyCeilingsAndExtensions(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{
			name: "log extension is outside shared safe extension ceiling",
			json: `{"version":1,"workspace":{"allowExtensions":[".log"]}}`,
			want: "not an allowed safe plain-text extension",
		},
		{
			name: "lines above shared workspace ceiling",
			json: `{"version":1,"workspace":{"maxReadLines":401}}`,
			want: "maxReadLines must be between",
		},
		{
			name: "bytes above shared workspace ceiling",
			json: `{"version":1,"workspace":{"maxReadBytes":32769}}`,
			want: "maxReadBytes must be between",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseHooksJSON([]byte(tc.json), HookSourceWorkspace)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestHooksWorkspaceReadsShareConfinementPolicyAndUTF8Caps(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".hidden.md":             "hidden dotfile content",
		".env":                   "API_KEY=secret",
		"memories/snapshot.md":   "SESSION_A_HOOK_LEAK_MARKER",
		"memories/snapshot.json": `[{"content":"SESSION_A_HOOK_LEAK_MARKER"}]`,
		"head.md":                "你好世界",
		"tail.txt":               strings.Repeat("甲", 2) + "世界",
		"bad.md":                 string([]byte{0xff, 0xfe, 0xfd}),
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A symlink inside the workspace must not bypass deny/ext policy on its target.
	linkPath := filepath.Join(ws, "leak.md")
	symlinkOK := os.Symlink(filepath.Join(ws, ".env"), linkPath) == nil
	memLinkPath := filepath.Join(ws, "mem_leak.md")
	memSymlinkOK := os.Symlink(filepath.Join(ws, "memories", "snapshot.md"), memLinkPath) == nil

	policy := (&HooksConfig{Version: 1}).EffectiveWorkspacePolicy()
	for _, denied := range []string{".hidden.md", ".env", "memories/snapshot.md", "memories/snapshot.json"} {
		if _, _, err := ReadWorkspaceFile(ws, denied, policy); err == nil {
			t.Fatalf("expected shared workspace policy to deny %q", denied)
		}
		if _, _, err := ReadWorkspaceTailLines(ws, denied, 5, policy); err == nil {
			t.Fatalf("expected shared workspace policy tail read to deny %q", denied)
		}
	}
	if symlinkOK {
		if _, _, err := ReadWorkspaceFile(ws, "leak.md", policy); err == nil {
			t.Fatalf("expected symlink to denied target to fail closed")
		}
	}
	if memSymlinkOK {
		if _, _, err := ReadWorkspaceFile(ws, "mem_leak.md", policy); err == nil {
			t.Fatalf("expected symlink to memories/snapshot.md to fail closed")
		}
	}
	if _, _, err := ReadWorkspaceFile(ws, "bad.md", policy); err == nil {
		t.Fatalf("expected non-UTF-8 workspace file to fail closed")
	}

	headPolicy := policy
	headPolicy.MaxReadBytes = 4
	got, truncated, err := ReadWorkspaceFile(ws, "head.md", headPolicy)
	if err != nil {
		t.Fatalf("ReadWorkspaceFile head.md: %v", err)
	}
	if !truncated || got != "你" || !utf8.ValidString(got) {
		t.Fatalf("expected UTF-8-safe head truncation to 你, got truncated=%v %q", truncated, got)
	}

	tailPolicy := policy
	tailPolicy.MaxReadBytes = 7
	tailGot, tailTruncated, err := ReadWorkspaceTailLines(ws, "tail.txt", 1, tailPolicy)
	if err != nil {
		t.Fatalf("ReadWorkspaceTailLines tail.txt: %v", err)
	}
	if !tailTruncated || len(tailGot) > 7 || !utf8.ValidString(tailGot) || !strings.HasSuffix(tailGot, "界") {
		t.Fatalf("expected UTF-8-safe tail truncation ending in 界, got truncated=%v %q", tailTruncated, tailGot)
	}
}
