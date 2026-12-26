package card

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func writePNGChunk(buf *bytes.Buffer, ctype string, data []byte) {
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

func buildMinimalPNGWithChunk(keyword string, jsonPayload string) []byte {
	var buf bytes.Buffer
	buf.Write(pngMagic)

	// Minimal 1x1 IHDR
	ihdr := []byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0}
	writePNGChunk(&buf, "IHDR", ihdr)

	b64 := base64.StdEncoding.EncodeToString([]byte(jsonPayload))
	txt := append([]byte(keyword), 0)
	txt = append(txt, []byte(b64)...)
	writePNGChunk(&buf, "tEXt", txt)
	writePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func zlibCompress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildPNGWithRawChunk(ctype string, chunkData []byte) []byte {
	var buf bytes.Buffer
	buf.Write(pngMagic)
	ihdr := []byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0}
	writePNGChunk(&buf, "IHDR", ihdr)
	writePNGChunk(&buf, ctype, chunkData)
	writePNGChunk(&buf, "IEND", nil)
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

func TestRejectNonCardJSON(t *testing.T) {
	cases := []string{
		`{"secret":"token"}`,
		`{"name":"just-a-config"}`,
		`{}`,
	}
	for _, raw := range cases {
		pc, err := ParseCardBytes([]byte(raw), "canary.json", int64(len(raw)), 0)
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", raw, err)
		}
		if pc.Summary.Kind != KindUnknown {
			t.Fatalf("expected KindUnknown for %s, got %s", raw, pc.Summary.Kind)
		}
	}
}

func TestRejectForgedPNGTextChunkLength(t *testing.T) {
	tmp := t.TempDir()

	// 16-byte truncated PNG with forged 128 MiB tEXt chunk length header
	var forged bytes.Buffer
	forged.Write(pngMagic)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 128<<20)
	forged.Write(lenBuf[:])
	forged.WriteString("tEXt")

	forgedPath := filepath.Join(tmp, "forged128m.png")
	if err := os.WriteFile(forgedPath, forged.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractPNGCardJSON(forgedPath); !errors.Is(err, errCardDataTooLarge) {
		t.Fatalf("expected errCardDataTooLarge for 128 MiB forged tEXt header, got %v", err)
	}

	// Truncated PNG claiming 1 MiB (under maxCardDataBytes) in a 16-byte file
	var trunc bytes.Buffer
	trunc.Write(pngMagic)
	binary.BigEndian.PutUint32(lenBuf[:], 1<<20)
	trunc.Write(lenBuf[:])
	trunc.WriteString("tEXt")
	truncPath := filepath.Join(tmp, "truncated.png")
	if err := os.WriteFile(truncPath, trunc.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractPNGCardJSON(truncPath); err == nil {
		t.Fatal("expected error for truncated PNG chunk exceeding remaining file size")
	}
}

func TestPNGZtxtAndItxtLimitsAndValidParsing(t *testing.T) {
	tmp := t.TempDir()
	bombPayload := append(bytes.Repeat([]byte(" "), int(maxCardDataBytes)+4096), []byte(`{"name":"bomb","first_mes":"boom"}`)...)
	bombCompressed := zlibCompress(t, bombPayload)

	// zTXt bomb: keyword + NUL + compressionMethod(0) + zlib stream
	ztxtBombData := append([]byte("chara\x00\x00"), bombCompressed...)
	ztxtBombPath := filepath.Join(tmp, "ztxt_bomb.png")
	if err := os.WriteFile(ztxtBombPath, buildPNGWithRawChunk("zTXt", ztxtBombData), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractPNGCardJSON(ztxtBombPath); !errors.Is(err, errCardDataTooLarge) {
		t.Fatalf("expected errCardDataTooLarge for zTXt bomb, got %v", err)
	}

	// Compressed iTXt bomb: keyword + NUL + compFlag(1) + compMethod(0) + lang("") + NUL + trans("") + NUL + zlib stream
	itxtBombData := append([]byte("chara\x00\x01\x00\x00\x00"), bombCompressed...)
	itxtBombPath := filepath.Join(tmp, "itxt_bomb.png")
	if err := os.WriteFile(itxtBombPath, buildPNGWithRawChunk("iTXt", itxtBombData), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractPNGCardJSON(itxtBombPath); !errors.Is(err, errCardDataTooLarge) {
		t.Fatalf("expected errCardDataTooLarge for compressed iTXt bomb, got %v", err)
	}

	// Valid zTXt and compressed iTXt cards should still parse cleanly
	validJSON := `{"name":"ZCard","first_mes":"Hello from zlib"}`
	validCompressed := zlibCompress(t, []byte(validJSON))
	ztxtValidPath := filepath.Join(tmp, "ztxt_valid.png")
	if err := os.WriteFile(ztxtValidPath, buildPNGWithRawChunk("zTXt", append([]byte("chara\x00\x00"), validCompressed...)), 0644); err != nil {
		t.Fatal(err)
	}
	pc, err := ParseFile(ztxtValidPath)
	if err != nil || pc.Summary.Kind != KindCharacterCard || pc.Summary.Name != "ZCard" {
		t.Fatalf("expected valid zTXt card to parse, got pc=%+v err=%v", pc, err)
	}

	itxtValidPath := filepath.Join(tmp, "itxt_valid.png")
	if err := os.WriteFile(itxtValidPath, buildPNGWithRawChunk("iTXt", append([]byte("chara\x00\x01\x00\x00\x00"), validCompressed...)), 0644); err != nil {
		t.Fatal(err)
	}
	pc, err = ParseFile(itxtValidPath)
	if err != nil || pc.Summary.Kind != KindCharacterCard || pc.Summary.Name != "ZCard" {
		t.Fatalf("expected valid iTXt card to parse, got pc=%+v err=%v", pc, err)
	}
}

func TestCharxLimitsAndValidParsing(t *testing.T) {
	tmp := t.TempDir()

	writeCharx := func(name string, payload []byte) string {
		p := filepath.Join(tmp, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		w, err := zw.Create("card.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	bombPayload := append(bytes.Repeat([]byte(" "), int(maxCardDataBytes)+4096), []byte(`{"name":"charx-bomb","first_mes":"boom"}`)...)
	bombPath := writeCharx("bomb.charx", bombPayload)
	if _, err := ParseFile(bombPath); !errors.Is(err, errCardDataTooLarge) {
		t.Fatalf("expected errCardDataTooLarge for charx bomb, got %v", err)
	}

	validPath := writeCharx("valid.charx", []byte(`{"spec":"chara_card_v3","data":{"name":"CharxHero","first_mes":"Hi!"}}`))
	pc, err := ParseFile(validPath)
	if err != nil || pc.Summary.Kind != KindCharacterCard || pc.Summary.Name != "CharxHero" {
		t.Fatalf("expected valid charx card to parse, got pc=%+v err=%v", pc, err)
	}
}

func TestRejectOversizedJSONCard(t *testing.T) {
	tmp := t.TempDir()
	bigPath := filepath.Join(tmp, "huge.json")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxCardDataBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if _, err := ParseFile(bigPath); !errors.Is(err, errCardDataTooLarge) {
		t.Fatalf("expected errCardDataTooLarge for oversized json, got %v", err)
	}
}
