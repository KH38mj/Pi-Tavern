package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCardWorkspaceRejectsSiblingJunction(t *testing.T) {
	for _, part := range []string{"card", "workspace"} {
		t.Run(part, func(t *testing.T) {
			data, _ := setupTestCardWorkspace(t, "bravo")
			root := filepath.Join(data, "cards")
			link, target := "alpha", "bravo"
			if part == "workspace" {
				if err := os.Mkdir(filepath.Join(root, link), 0700); err != nil {
					t.Fatal(err)
				}
				link, target = filepath.Join(link, "workspace"), filepath.Join(target, "workspace")
			}
			cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("junction fixture: %v %s", err, out)
			}
			defer os.Remove(filepath.Join(root, link))
			alias, err := os.Stat(filepath.Join(root, "alpha", "workspace"))
			if err != nil {
				t.Fatal(err)
			}
			real, err := os.Stat(filepath.Join(root, "bravo", "workspace"))
			if err != nil || !os.SameFile(alias, real) {
				t.Fatal("fixture does not alias bravo")
			}
			if _, ok, err := CardWorkspaceRoot(data, "bravo"); !ok || err != nil {
				t.Fatalf("own workspace: %v", err)
			}
			if _, ok, err := CardWorkspaceRoot(data, "alpha"); ok || err == nil {
				t.Errorf("another card's workspace accepted through %s junction", part)
			}
		})
	}
}

func TestWorkspaceRefusesNestedJunction(t *testing.T) {
	_, root := setupTestCardWorkspace(t, "card")
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", "alias", "private")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	defer os.Remove(filepath.Join(root, "alias"))
	alias, err := os.Stat(filepath.Join(root, "alias", "gm_secret.md"))
	if err != nil {
		t.Fatal(err)
	}
	real, err := os.Stat(filepath.Join(root, "private", "gm_secret.md"))
	if err != nil || !os.SameFile(alias, real) {
		t.Fatal("fixture invalid")
	}
	if _, err := ResolveConfinedPath(root, "alias/gm_secret.md", false); err == nil {
		t.Fatal("redirected path accepted")
	}
}
