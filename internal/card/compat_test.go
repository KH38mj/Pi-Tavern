package card

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func buildCompatTestCharx(t *testing.T, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.charx")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create charx: %v", err)
	}
	// Make the asset-limit fixture independent of map iteration: the card
	// manifest is inside the inspection budget, followed by sorted assets.
	names := make([]string, 0, len(files))
	for name := range files {
		if name != "card.json" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if _, ok := files["card.json"]; ok {
		names = append([]string{"card.json"}, names...)
	}
	zw := zip.NewWriter(f)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(files[name]); err != nil {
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

	charxPath := buildCompatTestCharx(t, map[string][]byte{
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
			// Card TavernHelper scripts run in the browser sandbox iframe on both
			// paths; window.TavernHelper there is bridged, not a no-op stub.
			if sd.DirectStatus != "executed" || sd.PiRPCStatus != "executed" {
				t.Fatalf("unexpected card_tavern_helper status: %+v", sd)
			}
			if len(sd.StubbedAPIs) != 0 {
				t.Fatalf("card scripts must not be reported as stubbed: %+v", sd.StubbedAPIs)
			}
			if !strings.Contains(strings.Join(sd.Warnings, " "), "CHAT_COMPLETION_SETTINGS_READY") {
				t.Fatalf("expected warning about unemitted request hook: %+v", sd.Warnings)
			}
		case "card_little_white_box":
			sawLWB = true
			if sd.DirectStatus != "skipped_browser_only" || sd.PiRPCStatus != "skipped_browser_only" {
				t.Fatalf("unexpected LittleWhiteBox status: %+v", sd)
			}
		case "preset_final_request_processing":
			sawFRP = true
			// Direct HTTP executes FinalRequestProcessing in goja; Pi RPC never runs it.
			if sd.DirectStatus != "fallback_on_error" || sd.PiRPCStatus != "skipped_pi_rpc" {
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
	p := buildCompatTestCharx(t, files)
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
	if skipped != maxCharxSkippedRecords || len(pc.Compatibility.CharxAssets)-skipped != MaxCharxEntries-1 {
		t.Fatalf("assets within limit=%d, reported overflow=%d; want %d and %d", len(pc.Compatibility.CharxAssets)-skipped, skipped, MaxCharxEntries-1, maxCharxSkippedRecords)
	}
}

func TestPresetScriptDiagnosticsSeparateDirectAndPiRPC(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "文风"},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  "({request}) => { TavernHelper.getVariables(); return request; }",
				},
			},
			"tavern_helper": map[string]any{
				"scripts": []map[string]any{
					{
						"id":      "th1",
						"name":    "SettingsHook",
						"enabled": true,
						"content": "eventOn(tavern_events.CHAT_COMPLETION_SETTINGS_READY, () => { getVariables(); });",
					},
					{
						"id":      "th2",
						"name":    "UiOnly",
						"enabled": true,
						"content": "document.querySelector('#send_textarea').addEventListener('input', () => {});",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal preset: %v", err)
	}
	preset, err := ParsePresetBytes(raw, "diag-preset.json")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	var sawFRP, sawHook, sawUI bool
	for _, sd := range preset.Compatibility.ScriptDiagnostics {
		switch {
		case sd.Source == "preset_final_request_processing":
			sawFRP = true
			if sd.DirectStatus != "fallback_on_error" || sd.PiRPCStatus != "skipped_pi_rpc" {
				t.Fatalf("FinalRequestProcessing must be direct-only, got %+v", sd)
			}
		case sd.Source == "preset_tavern_helper" && sd.Name == "SettingsHook":
			sawHook = true
			if sd.DirectStatus != "partial_noop_apis" || sd.PiRPCStatus != "skipped_pi_rpc" {
				t.Fatalf("SettingsHook status invalid: %+v", sd)
			}
			if !strings.Contains(strings.Join(sd.StubbedAPIs, ","), "getVariables") {
				t.Fatalf("expected getVariables no-op stub: %+v", sd.StubbedAPIs)
			}
		case sd.Source == "preset_tavern_helper" && sd.Name == "UiOnly":
			sawUI = true
			if sd.DirectStatus != "skipped_browser_only" || sd.PiRPCStatus != "skipped_browser_only" {
				t.Fatalf("UiOnly status invalid: %+v", sd)
			}
		}
	}
	if !sawFRP || !sawHook || !sawUI {
		t.Fatalf("missing preset diagnostics: frp=%v hook=%v ui=%v (%+v)", sawFRP, sawHook, sawUI, preset.Compatibility.ScriptDiagnostics)
	}
}

func TestCharxInspectionBoundedAndSafe(t *testing.T) {
	// Duplicate card.json entries fail closed.
	dupCard := filepath.Join(t.TempDir(), "dup-card.charx")
	{
		f, err := os.Create(dupCard)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		first, _ := zw.Create("card.json")
		_, _ = first.Write([]byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"First","first_mes":"hi"}}`))
		second, _ := zw.Create("./card.json")
		_, _ = second.Write([]byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Second","first_mes":"hi"}}`))
		_ = zw.Close()
		_ = f.Close()
	}
	if _, err := ParseFile(dupCard); err == nil {
		t.Fatal("expected duplicate card.json archive to fail closed")
	}
	if _, _, _, err := ExtractCharxAvatar(dupCard); err == nil {
		t.Fatal("expected ExtractCharxAvatar to reject duplicate card.json archive")
	}

	avatarBytes := append([]byte{}, pngMagic...)
	avatarBytes = append(avatarBytes, []byte("first-avatar")...)
	cardJSON := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"SafeHero","first_mes":"hi","assets":[{"type":"icon","uri":"embeded://assets/icon/main.png","name":"main"}]}}`)

	// Build archive with duplicate entry paths, traversal entry, and unsafe SVG avatar candidate.
	safePath := filepath.Join(t.TempDir(), "safe.charx")
	{
		f, err := os.Create(safePath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		write := func(name string, data []byte) {
			w, wErr := zw.Create(name)
			if wErr != nil {
				t.Fatalf("zip create %s: %v", name, wErr)
			}
			if _, wErr := w.Write(data); wErr != nil {
				t.Fatalf("zip write %s: %v", name, wErr)
			}
		}
		write("card.json", cardJSON)
		write("assets/icon/main.png", avatarBytes)
		write("assets/icon/main.png", []byte("second-should-be-ignored"))
		write("../escape.txt", []byte("escape"))
		write("assets/icon/main.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		_ = zw.Close()
		_ = f.Close()
	}
	pc, err := ParseFile(safePath)
	if err != nil {
		t.Fatalf("ParseFile(safe.charx): %v", err)
	}
	if !pc.Compatibility.HasEmbeddedAvatar || pc.Compatibility.AvatarAssetPath != "assets/icon/main.png" {
		t.Fatalf("unexpected avatar selection: %+v", pc.Compatibility)
	}
	if len(pc.CharxEntries) == 0 {
		t.Fatal("expected workspace virtual charx entries to be preserved")
	}
	seen := map[string]int{}
	for _, e := range pc.CharxEntries {
		seen[e.Path]++
		if strings.Contains(e.Path, "..") || strings.Contains(e.Path, "escape") {
			t.Fatalf("unsafe entry leaked into workspace virtual entries: %+v", e)
		}
	}
	for p, n := range seen {
		if n > 1 {
			t.Fatalf("duplicate entry %q indexed %d times", p, n)
		}
	}
	for _, a := range pc.Compatibility.CharxAssets {
		if strings.Contains(a.Path, "..") || strings.Contains(a.Path, "escape") {
			t.Fatalf("unsafe entry leaked into compatibility assets: %+v", a)
		}
	}
	gotAvatar, ct, entryPath, err := ExtractCharxAvatar(safePath)
	if err != nil {
		t.Fatalf("ExtractCharxAvatar(safe.charx): %v", err)
	}
	if ct != "image/png" || entryPath != "assets/icon/main.png" || !bytes.Equal(gotAvatar, avatarBytes) {
		t.Fatalf("unexpected avatar payload: ct=%q path=%q len=%d", ct, entryPath, len(gotAvatar))
	}
}

func TestCharxAvatarRejectsSVGAndSpoofedBytes(t *testing.T) {
	svgCard := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"SvgOnly","first_mes":"hi","assets":[{"type":"icon","uri":"embeded://assets/icon/main.svg","name":"main"}]}}`)
	svgPath := buildCompatTestCharx(t, map[string][]byte{
		"card.json":            svgCard,
		"assets/icon/main.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
	})
	pc, err := ParseFile(svgPath)
	if err != nil {
		t.Fatalf("ParseFile(svg charx): %v", err)
	}
	if pc.Compatibility.HasEmbeddedAvatar || pc.Compatibility.AvatarAssetPath != "" {
		t.Fatalf("SVG must not be selected as embedded avatar: %+v", pc.Compatibility)
	}
	if _, _, _, err := ExtractCharxAvatar(svgPath); err == nil {
		t.Fatal("expected SVG-only charx avatar extraction to fail closed")
	}

	spoofCardJSON := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Spoof","first_mes":"hi","assets":[{"type":"icon","uri":"embeded://assets/icon/main.png","name":"main"}]}}`)
	spoofPath := buildCompatTestCharx(t, map[string][]byte{
		"card.json":            spoofCardJSON,
		"assets/icon/main.png": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
	})
	if _, _, _, err := ExtractCharxAvatar(spoofPath); err == nil {
		t.Fatal("expected spoofed .png avatar bytes to fail closed")
	}
}
