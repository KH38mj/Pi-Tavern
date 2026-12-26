package card

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestScanDirectorySkipsSymlinkEscapeAndNonCardJSON(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	validCard := `{"name":"InsideHero","first_mes":"Welcome inside!"}`
	if err := os.WriteFile(filepath.Join(root, "inside.json"), []byte(validCard), 0644); err != nil {
		t.Fatal(err)
	}
	// Non-card JSON inside scan root must be ignored
	if err := os.WriteFile(filepath.Join(root, "canary.json"), []byte(`{"secret":"not-a-card"}`), 0644); err != nil {
		t.Fatal(err)
	}

	outsideCardPath := filepath.Join(outside, "outside.json")
	if err := os.WriteFile(outsideCardPath, []byte(`{"name":"OutsideSecret","first_mes":"Escaped!"}`), 0644); err != nil {
		t.Fatal(err)
	}

	// Symlinked file pointing outside scan root
	if err := os.Symlink(outsideCardPath, filepath.Join(root, "escape_file.json")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	// Symlinked directory pointing outside scan root
	if err := os.Symlink(outside, filepath.Join(root, "escape_dir")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	summaries, stats, err := ScanDirectory(context.Background(), root, 2)
	if err != nil {
		t.Fatalf("ScanDirectory failed: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Name != "InsideHero" {
		t.Fatalf("expected only InsideHero, got %+v (stats=%+v)", summaries, stats)
	}
	if stats.SkippedOrErr < 1 {
		t.Fatalf("expected canary.json to be counted as skipped, got stats=%+v", stats)
	}
}

func TestScanDirectoryRespectsMaxDepth(t *testing.T) {
	root := t.TempDir()

	if err := os.WriteFile(filepath.Join(root, "shallow.json"), []byte(`{"name":"Shallow","first_mes":"Hi"}`), 0644); err != nil {
		t.Fatal(err)
	}

	deep := root
	for i := 0; i < maxScanDepth+2; i++ {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "too_deep.json"), []byte(`{"name":"TooDeep","first_mes":"Hidden"}`), 0644); err != nil {
		t.Fatal(err)
	}

	summaries, _, err := ScanDirectory(context.Background(), root, 2)
	if err != nil {
		t.Fatalf("ScanDirectory failed: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Name != "Shallow" {
		t.Fatalf("expected only Shallow card within max depth, got %+v", summaries)
	}
}
