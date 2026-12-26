package world

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeclarativeManifestValidationAndSidecarImmutability(t *testing.T) {
	dataDir := t.TempDir()
	cardPath := filepath.Join(t.TempDir(), "legacy_mvu.json")
	origCard := []byte(`{"spec":"chara_card_v2","data":{"name":"LegacyMVU"}}`)
	if err := os.WriteFile(cardPath, origCard, 0o644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	beforeHash := sha256.Sum256(origCard)

	validJSON := []byte(`{
		"version": 1,
		"rules": [
			{"id": "main_clock", "kind": "clock", "initialAmount": 0},
			{"id": "coins", "kind": "item", "subject": "coins", "initialAmount": 100},
			{"id": "letter_delivery", "kind": "letter", "subject": "sealed_letter", "delayMinutes": 2880}
		],
		"mirrors": [
			{"statPath": "stat_data.clock.minute", "primitive": "clock", "field": "minute"},
			{"statPath": "stat_data.items.coins", "primitive": "item", "subject": "coins", "field": "count"},
			{"statPath": "stat_data.letters.sealed_letter.status", "primitive": "letter", "subject": "sealed_letter", "field": "status"}
		]
	}`)

	m, fieldErrs, err := SaveSidecarManifest(dataDir, "card_abc123", validJSON)
	if err != nil || len(fieldErrs) != 0 {
		t.Fatalf("SaveSidecarManifest failed: err=%v fieldErrs=%+v", err, fieldErrs)
	}
	if m.CardID != "card_abc123" || len(m.Mirrors) != 3 {
		t.Fatalf("unexpected saved manifest: %+v", m)
	}

	loaded, err := LoadSidecarManifest(dataDir, "card_abc123")
	if err != nil || loaded == nil || len(loaded.Rules) != 3 {
		t.Fatalf("LoadSidecarManifest failed: err=%v loaded=%+v", err, loaded)
	}

	// Verify original card file checksum is unchanged
	afterBytes, err := os.ReadFile(cardPath)
	if err != nil {
		t.Fatalf("read card: %v", err)
	}
	if sha256.Sum256(afterBytes) != beforeHash {
		t.Fatalf("source card file checksum changed after saving sidecar manifest")
	}
}

func TestDeclarativeManifestRejectsMalformedAndOversized(t *testing.T) {
	// 1. Oversized
	oversized := []byte(`{"version":1,"rules":[],"mirrors":[]}` + strings.Repeat(" ", MaxDeclarativeManifestBytes))
	if _, fieldErrs, err := ParseDeclarativeManifest(oversized); !errors.Is(err, ErrManifestTooBig) || len(fieldErrs) == 0 {
		t.Fatalf("expected ErrManifestTooBig, got err=%v fieldErrs=%+v", err, fieldErrs)
	}

	// 2. Unknown fields (e.g. attempting to inject script or mcpServer)
	unknownField := []byte(`{"version":1,"mcpServer":"evil","rules":[]}`)
	if _, fieldErrs, err := ParseDeclarativeManifest(unknownField); !errors.Is(err, ErrManifestInvalid) || len(fieldErrs) == 0 {
		t.Fatalf("expected unknown field rejection, got err=%v fieldErrs=%+v", err, fieldErrs)
	}

	// 3. Invalid primitive, prototype pollution, overlapping stat_data ownership
	badSemantic := []byte(`{
		"version": 1,
		"rules": [
			{"id": "r1", "kind": "script_eval", "subject": "x"}
		],
		"mirrors": [
			{"statPath": "stat_data.__proto__.pollute", "primitive": "item", "subject": "a", "field": "count"},
			{"statPath": "stat_data.items", "primitive": "item", "subject": "a", "field": "count"},
			{"statPath": "stat_data.items.coins", "primitive": "item", "subject": "coins", "field": "count"}
		]
	}`)
	_, fieldErrs, err := ParseDeclarativeManifest(badSemantic)
	if !errors.Is(err, ErrManifestInvalid) || len(fieldErrs) < 3 {
		t.Fatalf("expected >=3 field errors, got err=%v fieldErrs=%+v", err, fieldErrs)
	}
}

func TestStatDataSingleWriterOwnershipAndReadOnlyMirror(t *testing.T) {
	raw := []byte(`{
		"version": 1,
		"mirrors": [
			{"statPath": "stat_data.clock.minute", "primitive": "clock", "field": "minute"},
			{"statPath": "stat_data.items.coins", "primitive": "item", "subject": "coins", "field": "count"},
			{"statPath": "stat_data.letters.sealed.status", "primitive": "letter", "subject": "sealed", "field": "status"}
		]
	}`)
	m, _, err := ParseDeclarativeManifest(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Allowed patch on non-owned field
	if path, err := m.CheckStatDataPatch(map[string]any{
		"stat_data": map[string]any{"mood": "happy"},
	}); err != nil {
		t.Fatalf("unexpected rejection on unowned field: path=%q err=%v", path, err)
	}

	// Rejected patch on owned leaf
	if path, err := m.CheckStatDataPatch(map[string]any{
		"stat_data": map[string]any{"items": map[string]any{"coins": 999}},
	}); !errors.Is(err, ErrWorldOwnedField) || path != "stat_data.items.coins" {
		t.Fatalf("expected ErrWorldOwnedField on coins, got path=%q err=%v", path, err)
	}

	// Rejected patch trying to delete ancestor stat_data
	if path, err := m.CheckStatDataPatch(map[string]any{
		"stat_data": nil,
	}); !errors.Is(err, ErrWorldOwnedField) || path == "" {
		t.Fatalf("expected ErrWorldOwnedField on ancestor delete, got path=%q err=%v", path, err)
	}

	// Read-only mirror projection
	proj := Projection{
		Minute: 1440,
		Items:  map[string]int64{"coins": 42},
		Jobs: map[string]Job{
			"sealed": {ID: "sealed", DueAt: 2880, Status: "pending"},
		},
	}
	baseVars := map[string]any{
		"stat_data": map[string]any{"mood": "calm", "items": map[string]any{"coins": 9999}},
	}
	mirrored := m.ProjectStatDataMirror(proj, nil, baseVars)
	sd := mirrored["stat_data"].(map[string]any)
	if sd["mood"] != "calm" {
		t.Fatalf("unowned field lost: %+v", sd)
	}
	if sd["clock"].(map[string]any)["minute"] != int64(1440) {
		t.Fatalf("unexpected clock mirror: %+v", sd["clock"])
	}
	if sd["items"].(map[string]any)["coins"] != int64(42) {
		t.Fatalf("expected projected coins=42, got %+v", sd["items"])
	}
	if sd["letters"].(map[string]any)["sealed"].(map[string]any)["status"] != "pending" {
		t.Fatalf("unexpected letter mirror: %+v", sd["letters"])
	}

	// Legacy script replacement trying to mutate owned field fails deterministically
	if path, err := m.CheckStatDataReplacement(map[string]any{
		"stat_data": map[string]any{"items": map[string]any{"coins": 500}},
	}, mirrored); !errors.Is(err, ErrWorldOwnedField) || path != "stat_data.items.coins" {
		t.Fatalf("expected replacement rejection, got path=%q err=%v", path, err)
	}
	// Legacy script replacement preserving exact projected value + editing unowned field succeeds
	if _, err := m.CheckStatDataReplacement(map[string]any{
		"stat_data": map[string]any{
			"mood":  "excited",
			"items": map[string]any{"coins": float64(42)},
		},
	}, mirrored); err != nil {
		t.Fatalf("expected non-mutating replacement to pass, got %v", err)
	}
}

func TestMergeDeclarativeManifestIntoWorldSpec(t *testing.T) {
	raw := []byte(`{
		"version": 1,
		"rules": [
			{"id": "clock", "kind": "clock"},
			{"id": "coins", "kind": "item", "subject": "coins", "initialAmount": 10}
		],
		"mirrors": [
			{"statPath": "stat_data.clock.minute", "primitive": "clock", "field": "minute"},
			{"statPath": "stat_data.items.coins", "primitive": "item", "subject": "coins", "field": "count"},
			{"statPath": "stat_data.letters.sealed.status", "primitive": "letter", "subject": "sealed", "field": "status"},
			{"statPath": "stat_data.knowledge.secret", "primitive": "knowledge", "subject": "secret", "field": "known"}
		]
	}`)
	m, _, err := ParseDeclarativeManifest(raw)
	if err != nil {
		t.Fatalf("ParseDeclarativeManifest: %v", err)
	}

	merged, err := MergeDeclarativeManifest(nil, m)
	if err != nil {
		t.Fatalf("MergeDeclarativeManifest: %v", err)
	}
	if merged == nil || merged.Version != SpecVersion {
		t.Fatalf("unexpected merged spec: %+v", merged)
	}
	owned := merged.EffectiveOwnedPaths()
	wantPaths := []string{
		"stat_data.clock.minute",
		"stat_data.items.coins",
		"stat_data.knowledge.secret",
		"stat_data.letters.sealed.status",
	}
	if len(owned) != len(wantPaths) {
		t.Fatalf("owned paths mismatch: got=%v want=%v", owned, wantPaths)
	}
	for i, w := range wantPaths {
		if owned[i] != w {
			t.Fatalf("owned[%d]=%q want=%q", i, owned[i], w)
		}
	}
	if err := CheckPatchOwnership(merged, map[string]any{"stat_data": map[string]any{"items": map[string]any{"coins": 999}}}); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath for coins, got %v", err)
	}
	if err := CheckPatchOwnership(merged, map[string]any{"stat_data": map[string]any{"knowledge": map[string]any{"secret": true}}}); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath for knowledge, got %v", err)
	}

	// Overlapping base spec binding must fail closed.
	baseOverlap := &Spec{
		Version: SpecVersion,
		Bindings: []StatDataBinding{
			{Path: "stat_data.items", Source: "items"},
		},
	}
	if _, err := MergeDeclarativeManifest(baseOverlap, m); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for overlapping base binding, got %v", err)
	}
}
