package card

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestCharx(t *testing.T, dir string, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(dir, "sample.charx")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseCharxIndexesEntriesAndReadsWithoutDiskExtraction(t *testing.T) {
	dir := t.TempDir()
	charxPath := buildTestCharx(t, dir, map[string][]byte{
		"card.json":           []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Archive Guide","description":"Test","first_mes":"Hello"}}`),
		"docs/lore.md":        []byte("# Harbor Lore\nThe bell rings thrice.\n"),
		"tables/prices.csv":   []byte("item,gold\nlantern,12\n"),
		"../evil_escape.txt":  []byte("should never be indexed"),
		"assets/portrait.png": []byte("\x89PNG\r\n\x1a\n"),
	})

	pc, err := ParseFile(charxPath)
	if err != nil {
		t.Fatalf("ParseFile(.charx): %v", err)
	}
	if pc.Summary.Name != "Archive Guide" {
		t.Fatalf("unexpected card name: %q", pc.Summary.Name)
	}
	foundLore := false
	for _, e := range pc.CharxEntries {
		if strings.Contains(e.Path, "..") || strings.Contains(e.Path, "evil_escape") {
			t.Fatalf("unsafe .charx entry indexed: %+v", e)
		}
		if e.Path == "docs/lore.md" {
			foundLore = true
		}
	}
	if !foundLore {
		t.Fatalf("expected docs/lore.md in CharxEntries, got %+v", pc.CharxEntries)
	}

	raw, err := ReadCharxEntry(charxPath, "docs/lore.md", 32768)
	if err != nil {
		t.Fatalf("ReadCharxEntry: %v", err)
	}
	if !strings.Contains(string(raw), "The bell rings thrice.") {
		t.Fatalf("unexpected entry content: %q", string(raw))
	}

	// Traversal must fail closed.
	if _, err := ReadCharxEntry(charxPath, "../evil_escape.txt", 32768); err == nil {
		t.Fatal("expected traversal entry read to fail closed")
	}

	// Size cap must fail closed.
	if _, err := ReadCharxEntry(charxPath, "docs/lore.md", 5); err == nil {
		t.Fatal("expected oversized entry read to fail closed")
	}

	// Verify zero files were extracted into the temp directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sample.charx" {
		t.Fatalf("expected zero extracted files on disk, found: %v", entries)
	}
}
