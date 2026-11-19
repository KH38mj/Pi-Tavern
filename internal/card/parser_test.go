package card

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func buildMinimalPNGWithChunk(keyword string, jsonPayload string) []byte {
	var buf bytes.Buffer
	buf.Write(pngMagic)

	writeChunk := func(ctype string, data []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		buf.Write(lenBuf[:])
		buf.WriteString(ctype)
		buf.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(ctype))
		crc.Write(data)
		binary.BigEndian.PutUint32(lenBuf[:], crc.Sum32())
		buf.Write(lenBuf[:])
	}

	// Minimal 1x1 IHDR
	ihdr := []byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0}
	writeChunk("IHDR", ihdr)

	b64 := base64.StdEncoding.EncodeToString([]byte(jsonPayload))
	txt := append([]byte(keyword), 0)
	txt = append(txt, []byte(b64)...)
	writeChunk("tEXt", txt)
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestParseCCv3PNGAndLegacyV1(t *testing.T) {
	tmp := t.TempDir()

	ccv3JSON := `{
		"spec": "chara_card_v3",
		"spec_version": "3.0",
		"data": {
			"name": "Aria",
			"first_mes": "Hello {{user}}!",
			"alternate_greetings": ["Hi there!", "Welcome back!"],
			"character_book": {
				"entries": [{"keys": ["academy"], "content": "<%_ getvar('stat_data') _%>"}]
			},
			"extensions": {
				"world": "AcademyLore",
				"regex_scripts": [{"scriptName": "HUD", "replaceString": "<!doctype html><html></html>"}],
				"TavernHelper_scripts": [{"name": "legacy_era"}]
			}
		}
	}`
	pngPath := filepath.Join(tmp, "aria.png")
	if err := os.WriteFile(pngPath, buildMinimalPNGWithChunk("ccv3", ccv3JSON), 0644); err != nil {
		t.Fatal(err)
	}

	pc, err := ParseFile(pngPath)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	if pc.Summary.Name != "Aria" || pc.Summary.GreetingCount != 3 {
		t.Fatalf("unexpected summary: %+v", pc.Summary)
	}
	if !pc.Summary.HasWorldbook || !pc.Summary.HasEJS || !pc.Summary.HasMVU || !pc.Summary.HasRegexHTML || !pc.Summary.HasTavernHelper {
		t.Fatalf("missing capability flags: %+v", pc.Summary)
	}
	if pc.Summary.ExternalWorld != "AcademyLore" {
		t.Fatalf("expected ExternalWorld=AcademyLore, got %q", pc.Summary.ExternalWorld)
	}

	// V1 legacy top-level JSON card
	v1Path := filepath.Join(tmp, "v1.json")
	if err := os.WriteFile(v1Path, []byte(`{"name":"LegacyHero","description":"Old era card","first_mes":"Greetings"}`), 0644); err != nil {
		t.Fatal(err)
	}
	v1Card, err := ParseFile(v1Path)
	if err != nil || v1Card.Summary.Spec != "chara_card_v1" || v1Card.Summary.Name != "LegacyHero" {
		t.Fatalf("v1 parse mismatch: %+v, err=%v", v1Card, err)
	}
}
