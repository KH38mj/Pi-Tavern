package card

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceExportLosslessAndReadOnlyContainment(t *testing.T) {
	dataDir := t.TempDir()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "hero.json")
	rawCard := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "GuildArchivist",
			"description": "Keeper of ancient ledgers.",
			"first_mes": "Welcome to the archive.",
			"character_book": {
				"entries": [
					{
						"uid": 10,
						"comment": "Silver Citadel",
						"keys": ["citadel", "silver"],
						"content": "The Silver Citadel floats above the northern sea.",
						"constant": true,
						"enabled": true,
						"order": 100
					},
					{
						"uid": 11,
						"comment": "Clockwork Guild",
						"keys": ["guild", "clockwork"],
						"content": "The Clockwork Guild maintains the city timepieces.",
						"constant": false,
						"enabled": true,
						"order": 200
					}
				]
			}
		}
	}`)
	if err := os.WriteFile(srcPath, rawCard, 0o644); err != nil {
		t.Fatalf("write source card: %v", err)
	}
	beforeHash := sha256.Sum256(rawCard)

	pc, err := ParseFile(srcPath)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	cardID := "card_ws_01"

	if HasValidWorkspace(dataDir, cardID) {
		t.Fatalf("workspace should not exist before export")
	}

	// Historical memories/snapshot.md alone must not make a workspace valid or readable.
	wsRoot, err := WorkspaceDir(dataDir, cardID)
	if err != nil {
		t.Fatalf("WorkspaceDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, "memories"), 0o755); err != nil {
		t.Fatalf("mkdir memories: %v", err)
	}
	const legacyMarker = "LEGACY_SESSION_A_SNAPSHOT_TOKEN"
	legacyMD := []byte(legacyMarker)
	legacyJSON := []byte(`[{"content":"` + legacyMarker + `"}]`)
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.md"), legacyMD, 0o644); err != nil {
		t.Fatalf("write legacy snapshot.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.json"), legacyJSON, 0o644); err != nil {
		t.Fatalf("write legacy snapshot.json: %v", err)
	}
	if HasValidWorkspace(dataDir, cardID) {
		t.Fatalf("workspace containing only denied memories/ snapshot must not be considered valid")
	}
	if listOnlyMem, err := WorkspaceList(wsRoot, ""); err != nil || len(listOnlyMem) != 0 {
		t.Fatalf("WorkspaceList must omit memories/: err=%v files=%+v", err, listOnlyMem)
	}
	if _, err := WorkspaceRead(wsRoot, "memories/snapshot.md", 0); !errors.Is(err, ErrWorkspacePathForbidden) {
		t.Fatalf("expected ErrWorkspacePathForbidden for historical memories/snapshot.md, got %v", err)
	}
	if hits, err := WorkspaceSearch(wsRoot, legacyMarker, 5); err != nil || len(hits) != 0 {
		t.Fatalf("WorkspaceSearch must not match historical memories/snapshot.md: err=%v hits=%+v", err, hits)
	}

	sidecar := []byte(`{"version":1,"rules":[{"id":"c","kind":"clock"}]}`)
	res, err := ExportCardToWorkspace(ExportWorkspaceOptions{
		DataDir:          dataDir,
		CardID:           cardID,
		ParsedCard:       pc,
		SourceCardPath:   srcPath,
		SidecarRulesJSON: sidecar,
	})
	if err != nil {
		t.Fatalf("ExportCardToWorkspace: %v", err)
	}
	if res.LoreExported != 2 || !res.SidecarExported {
		t.Fatalf("unexpected export result: %+v", res)
	}
	// Normal export must be non-destructive: existing files under memories/ remain
	// untouched byte-for-byte on disk, while staying invisible/denied to all read/list/search APIs.
	gotMD, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.md"))
	if err != nil || !bytes.Equal(gotMD, legacyMD) {
		t.Fatalf("expected ExportCardToWorkspace to preserve memories/snapshot.md byte-for-byte, err=%v got=%q", err, gotMD)
	}
	gotJSON, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.json"))
	if err != nil || !bytes.Equal(gotJSON, legacyJSON) {
		t.Fatalf("expected ExportCardToWorkspace to preserve memories/snapshot.json byte-for-byte, err=%v got=%q", err, gotJSON)
	}
	if listAfter, err := WorkspaceList(wsRoot, ""); err != nil {
		t.Fatalf("WorkspaceList after export failed: %v", err)
	} else {
		for _, f := range listAfter {
			if strings.HasPrefix(f.Path, "memories") {
				t.Fatalf("WorkspaceList must continue omitting memories/ after export, got %+v", f)
			}
		}
	}
	if _, err := WorkspaceRead(wsRoot, "memories/snapshot.md", 0); !errors.Is(err, ErrWorkspacePathForbidden) {
		t.Fatalf("expected ErrWorkspacePathForbidden for memories/snapshot.md after export, got %v", err)
	}
	if _, err := WorkspaceRead(wsRoot, "memories/snapshot.json", 0); !errors.Is(err, ErrWorkspacePathForbidden) {
		t.Fatalf("expected ErrWorkspacePathForbidden for memories/snapshot.json after export, got %v", err)
	}
	if hits, err := WorkspaceSearch(wsRoot, legacyMarker, 5); err != nil || len(hits) != 0 {
		t.Fatalf("WorkspaceSearch must not match memories/ after export: err=%v hits=%+v", err, hits)
	}
	if !HasValidWorkspace(dataDir, cardID) {
		t.Fatalf("expected HasValidWorkspace=true after export")
	}

	// Verify source card file checksum is untouched
	afterRaw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read source card: %v", err)
	}
	if sha256.Sum256(afterRaw) != beforeHash {
		t.Fatalf("source card file was mutated during workspace export")
	}

	// Verify lossless entries.json round-trip
	entriesRaw, err := WorkspaceRead(res.WorkspaceDir, "world/entries.json", 0)
	if err != nil {
		t.Fatalf("WorkspaceRead entries.json: %v", err)
	}
	var roundTrip []LoreEntrySummary
	if err := json.Unmarshal([]byte(entriesRaw), &roundTrip); err != nil {
		t.Fatalf("unmarshal entries.json: %v", err)
	}
	if len(roundTrip) != 2 || roundTrip[0].Content != pc.LoreEntries[0].Content || roundTrip[1].Content != pc.LoreEntries[1].Content {
		t.Fatalf("lossless round-trip mismatch: %+v", roundTrip)
	}

	// Verify WorkspaceList and WorkspaceSearch
	files, err := WorkspaceList(res.WorkspaceDir, "world")
	if err != nil || len(files) < 3 {
		t.Fatalf("WorkspaceList(world) failed: err=%v files=%+v", err, files)
	}
	hits, err := WorkspaceSearch(res.WorkspaceDir, "northern sea", 5)
	if err != nil || len(hits) == 0 || !strings.Contains(hits[0].Snippet, "Silver Citadel") {
		t.Fatalf("WorkspaceSearch failed: err=%v hits=%+v", err, hits)
	}

	// Security: reject path traversal and symlink escapes
	if _, err := WorkspaceRead(res.WorkspaceDir, "../world_rules.json", 0); !errors.Is(err, ErrWorkspacePathForbidden) {
		t.Fatalf("expected ErrWorkspacePathForbidden for .. traversal, got %v", err)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("top-secret"), 0o600)
	symlinkPath := filepath.Join(res.WorkspaceDir, "escape.md")
	if err := os.Symlink(outsideFile, symlinkPath); err == nil {
		if _, err := WorkspaceRead(res.WorkspaceDir, "escape.md", 0); !errors.Is(err, ErrWorkspacePathForbidden) {
			t.Fatalf("expected ErrWorkspacePathForbidden for symlink escape, got %v", err)
		}
	}
}

func TestWorkspaceExportPreservesExistingUserNotesByteForByte(t *testing.T) {
	dataDir := t.TempDir()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "notes_card.json")
	rawCard := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "Archivist",
			"description": "Keeps lore without touching user notes.",
			"first_mes": "Hello.",
			"character_book": {
				"entries": [
					{
						"uid": 1,
						"comment": "Library Wing",
						"keys": ["library"],
						"content": "Quiet reading hall.",
						"constant": false,
						"enabled": true,
						"order": 10
					}
				]
			}
		}
	}`)
	if err := os.WriteFile(srcPath, rawCard, 0o644); err != nil {
		t.Fatalf("write source card: %v", err)
	}
	beforeHash := sha256.Sum256(rawCard)

	pc, err := ParseFile(srcPath)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	const cardID = "card_user_notes_preserved"
	wsRoot, err := WorkspaceDir(dataDir, cardID)
	if err != nil {
		t.Fatalf("WorkspaceDir: %v", err)
	}

	// Manually create user-authored files with the same names as legacy memory snapshots
	// (no snapshot was ever exported into this fresh workspace).
	userFiles := map[string][]byte{
		"memories/snapshot.md":   []byte("# Personal Campaign Notes\r\n\nDo NOT delete — hand-written by user.\nUTF-8: 霜降日记 ❄️\n"),
		"memories/snapshot.json": []byte("{\n  \"owner\": \"user\",\n  \"tags\": [\"draft\", \"keep-exact-bytes\"],\n  \"spacing\":   42\n}\n"),
		"memories/outline.md":    []byte("Chapter 1 user outline.\n"),
	}
	for rel, content := range userFiles {
		dst := filepath.Join(wsRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Execute static export twice (initial + repeated) and confirm every user file is preserved byte-for-byte.
	for attempt := 1; attempt <= 2; attempt++ {
		var sidecar []byte
		if attempt == 2 {
			sidecar = []byte(`{"version":1,"rules":[{"id":"c","kind":"clock"}]}`)
		}
		res, err := ExportCardToWorkspace(ExportWorkspaceOptions{
			DataDir:          dataDir,
			CardID:           cardID,
			ParsedCard:       pc,
			SourceCardPath:   srcPath,
			SidecarRulesJSON: sidecar,
		})
		if err != nil {
			t.Fatalf("attempt %d ExportCardToWorkspace: %v", attempt, err)
		}
		if res.LoreExported != 1 {
			t.Fatalf("attempt %d unexpected LoreExported=%d", attempt, res.LoreExported)
		}
		for rel, want := range userFiles {
			got, readErr := os.ReadFile(filepath.Join(wsRoot, filepath.FromSlash(rel)))
			if readErr != nil {
				t.Fatalf("attempt %d non-exported user file %s lost: %v", attempt, rel, readErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("attempt %d user file %s mutated:\nwant=%q\ngot =%q", attempt, rel, want, got)
			}
		}

		// Confirm memories/** remains completely invisible/denied to model-facing workspace helpers.
		listed, err := WorkspaceList(wsRoot, "")
		if err != nil {
			t.Fatalf("attempt %d WorkspaceList: %v", attempt, err)
		}
		for _, f := range listed {
			if strings.HasPrefix(f.Path, "memories") {
				t.Fatalf("attempt %d WorkspaceList leaked memories/ entry: %+v", attempt, f)
			}
		}
		for rel := range userFiles {
			if _, err := WorkspaceRead(wsRoot, rel, 0); !errors.Is(err, ErrWorkspacePathForbidden) {
				t.Fatalf("attempt %d WorkspaceRead(%s) expected ErrWorkspacePathForbidden, got %v", attempt, rel, err)
			}
		}
		if hits, err := WorkspaceSearch(wsRoot, "keep-exact-bytes", 5); err != nil || len(hits) != 0 {
			t.Fatalf("attempt %d WorkspaceSearch leaked memories/ content: err=%v hits=%+v", attempt, err, hits)
		}
		if hits, err := WorkspaceSearch(wsRoot, "霜降日记", 5); err != nil || len(hits) != 0 {
			t.Fatalf("attempt %d WorkspaceSearch leaked memories/ markdown content: err=%v hits=%+v", attempt, err, hits)
		}
	}

	afterRaw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read source card: %v", err)
	}
	if sha256.Sum256(afterRaw) != beforeHash {
		t.Fatalf("source card file was mutated during repeated workspace exports")
	}
}
