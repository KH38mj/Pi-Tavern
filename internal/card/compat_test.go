package card

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestCharx(t *testing.T, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.charx")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create charx: %v", err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}
	return p
}

func buildMinimalPNGWithCardJSON(t *testing.T, cardJSON []byte) string {
	t.Helper()
	var buf bytes.Buffer
	buf.Write(pngMagic)

	writeChunk := func(typ string, data []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		buf.Write(lenBuf[:])
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.ChecksumIEEE(append([]byte(typ), data...))
		var crcBuf [4]byte
		binary.BigEndian.PutUint32(crcBuf[:], crc)
		buf.Write(crcBuf[:])
	}

	b64 := base64.StdEncoding.EncodeToString(cardJSON)
	writeChunk("tEXt", append([]byte("ccv3\x00"), []byte(b64)...))
	writeChunk("IEND", nil)

	p := filepath.Join(t.TempDir(), "card.png")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
	return p
}

func TestParseCharxCompatibilityReportAndAvatarExtraction(t *testing.T) {
	avatarBytes := append([]byte{}, pngMagic...)
	avatarBytes = append(avatarBytes, []byte("fake-avatar-payload")...)

	cardJSON := []byte(`{
		"spec": "chara_card_v3",
		"spec_version": "3.0",
		"data": {
			"name": "CharxHero",
			"description": "A hero from a charx bundle",
			"first_mes": "Hello!",
			"assets": [
				{"type": "icon", "uri": "embeded://assets/icon/images/main.png", "name": "main", "ext": "png"}
			],
			"character_book": {
				"entries": [
					{
						"uid": 1,
						"comment": "[initvar] base",
						"content": "{\"stat_data\":{\"coins\":50,\"clock\":{\"minute\":0}}}",
						"constant": true,
						"enabled": true
					}
				]
			},
			"extensions": {
				"unknown_vendor_ext": {"foo": "bar"},
				"tavern_helper": {
					"scripts": [
						{
							"type": "script",
							"id": "th1",
							"name": "HookScript",
							"enabled": true,
							"content": "eventOn(tavern_events.CHAT_COMPLETION_SETTINGS_READY, () => { TavernHelper.setVariables({stat_data: {hp: 10}}); });"
						}
					]
				},
				"LittleWhiteBox": {"enabled": true, "tasks": [{"name": "t1"}]},
				"SPreset": {
					"FinalRequestProcessing": {
						"enabled": true,
						"script": "({request}) => { TavernHelper.getVariables(); return request; }"
					}
				}
			}
		}
	}`)

	charxPath := buildTestCharx(t, map[string][]byte{
		"card.json":                   cardJSON,
		"assets/icon/images/main.png": avatarBytes,
		"assets/audio/theme.mp3":      []byte("mp3-data"),
		"assets/scripts/custom.js":    []byte("console.log('hi')"),
		"assets/notes/lore.md":        []byte("# Extra Lore"),
	})

	pc, err := ParseFile(charxPath)
	if err != nil {
		t.Fatalf("ParseFile(.charx): %v", err)
	}
	rep := pc.Compatibility
	if rep == nil {
		t.Fatalf("expected Compatibility report on ParsedCard")
	}
	if pc.Summary.Compatibility == nil {
		t.Fatalf("expected Compatibility report on CardSummary")
	}
	if rep.Format != "charx" {
		t.Fatalf("format=%q, want charx", rep.Format)
	}
	if !rep.HasEmbeddedAvatar || rep.AvatarAssetPath != "assets/icon/images/main.png" {
		t.Fatalf("unexpected avatar status: has=%v path=%q", rep.HasEmbeddedAvatar, rep.AvatarAssetPath)
	}
	if len(rep.CharxAssets) != 4 {
		t.Fatalf("charxAssets=%d, want 4: %+v", len(rep.CharxAssets), rep.CharxAssets)
	}
	if len(rep.DroppedAssets) != 3 {
		t.Fatalf("droppedAssets=%d, want 3: %+v", len(rep.DroppedAssets), rep.DroppedAssets)
	}
	// Verify unknown extensions detected
	if len(rep.UnknownExtensions) != 1 || rep.UnknownExtensions[0] != "unknown_vendor_ext" {
		t.Fatalf("unknownExtensions=%v, want [unknown_vendor_ext]", rep.UnknownExtensions)
	}
	// Verify MVU stat_data paths detected
	wantPaths := map[string]bool{"stat_data.coins": false, "stat_data.clock.minute": false}
	for _, p := range rep.MVUStatPaths {
		if _, ok := wantPaths[p]; ok {
			wantPaths[p] = true
		}
	}
	for p, ok := range wantPaths {
		if !ok {
			t.Fatalf("missing MVU stat path %q in %v", p, rep.MVUStatPaths)
		}
	}
	// Verify script diagnostics for TavernHelper, LittleWhiteBox, FinalRequestProcessing
	var sawTH, sawLWB, sawFRP bool
	for _, sd := range rep.ScriptDiagnostics {
		switch sd.Source {
		case "card_tavern_helper":
			sawTH = true
			if sd.PiRPCStatus != "skipped_pi_rpc" || sd.DirectStatus != "partial_noop_apis" {
				t.Fatalf("unexpected card_tavern_helper status: %+v", sd)
			}
			if !strings.Contains(strings.Join(sd.StubbedAPIs, ","), "setVariables") {
				t.Fatalf("expected setVariables in stubbedApis: %+v", sd.StubbedAPIs)
			}
		case "card_little_white_box":
			sawLWB = true
			if sd.DirectStatus != "skipped_browser_only" || sd.PiRPCStatus != "skipped_browser_only" {
				t.Fatalf("unexpected LittleWhiteBox status: %+v", sd)
			}
		case "preset_final_request_processing":
			sawFRP = true
			if sd.DirectStatus != "fallback_on_error" || sd.PiRPCStatus != "fallback_on_error" {
				t.Fatalf("unexpected FinalRequestProcessing status: %+v", sd)
			}
			if !strings.Contains(strings.Join(sd.StubbedAPIs, ","), "TavernHelper(empty_object)") {
				t.Fatalf("expected empty TavernHelper warning: %+v", sd)
			}
		}
	}
	if !sawTH || !sawLWB || !sawFRP {
		t.Fatalf("missing script diagnostics: th=%v lwb=%v frp=%v (%+v)", sawTH, sawLWB, sawFRP, rep.ScriptDiagnostics)
	}

	// Verify ExtractCharxAvatar returns exact embedded bytes
	gotAvatar, ct, entryPath, err := ExtractCharxAvatar(charxPath)
	if err != nil {
		t.Fatalf("ExtractCharxAvatar: %v", err)
	}
	if ct != "image/png" || entryPath != "assets/icon/images/main.png" || !bytes.Equal(gotAvatar, avatarBytes) {
		t.Fatalf("unexpected extracted avatar: ct=%q path=%q len=%d", ct, entryPath, len(gotAvatar))
	}
}

func TestParsePNGAndJSONCompatibilityReport(t *testing.T) {
	cardJSON := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "PNGHero",
			"first_mes": "Hi",
			"extensions": {"mystery_ext": 123}
		}
	}`)

	pngPath := buildMinimalPNGWithCardJSON(t, cardJSON)
	pcPNG, err := ParseFile(pngPath)
	if err != nil {
		t.Fatalf("ParseFile(.png): %v", err)
	}
	if pcPNG.Compatibility == nil || pcPNG.Compatibility.Format != "png" || !pcPNG.Compatibility.HasEmbeddedAvatar {
		t.Fatalf("unexpected PNG compatibility report: %+v", pcPNG.Compatibility)
	}
	if len(pcPNG.Compatibility.UnknownExtensions) != 1 || pcPNG.Compatibility.UnknownExtensions[0] != "mystery_ext" {
		t.Fatalf("unexpected PNG unknownExtensions: %+v", pcPNG.Compatibility.UnknownExtensions)
	}

	jsonPath := filepath.Join(t.TempDir(), "card.json")
	if err := os.WriteFile(jsonPath, cardJSON, 0o644); err != nil {
		t.Fatalf("write json: %v", err)
	}
	pcJSON, err := ParseFile(jsonPath)
	if err != nil {
		t.Fatalf("ParseFile(.json): %v", err)
	}
	if pcJSON.Compatibility == nil || pcJSON.Compatibility.Format != "json" || pcJSON.Compatibility.HasEmbeddedAvatar {
		t.Fatalf("unexpected JSON compatibility report: %+v", pcJSON.Compatibility)
	}
}

func TestCharxEntryLimitProtection(t *testing.T) {
	files := map[string][]byte{
		"card.json": []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"ManyAssets","first_mes":"hi"}}`),
	}
	for i := 0; i < MaxCharxEntries+5; i++ {
		files["assets/extra/"+strings.Repeat("a", 3)+string(rune('0'+i%10))+"_"+string(rune('a'+(i/10)%26))+"_"+string(rune('a'+(i/260)%26))+".txt"] = []byte("x")
	}
	p := buildTestCharx(t, files)
	pc, err := ParseFile(p)
	if err != nil {
		t.Fatalf("ParseFile with many entries: %v", err)
	}
	var skipped int
	for _, a := range pc.Compatibility.CharxAssets {
		if a.Disposition == "skipped_limit" {
			skipped++
		}
	}
	if skipped == 0 {
		t.Fatalf("expected entries over MaxCharxEntries to be marked skipped_limit")
	}
}
