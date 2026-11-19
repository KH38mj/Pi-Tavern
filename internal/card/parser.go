package card

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// FileKind distinguishes character cards from standalone worldbooks and presets.
type FileKind string

const (
	KindCharacterCard FileKind = "character_card"
	KindWorldbook     FileKind = "worldbook"
	KindPreset        FileKind = "preset"
	KindUnknown       FileKind = "unknown"
)

// CardSummary holds fast-indexed metadata and capability flags for shelf display & routing.
type CardSummary struct {
	ID              string   `json:"id"`
	FilePath        string   `json:"filePath"`
	FileSize        int64    `json:"fileSize"`
	ModTimeUnixNano int64    `json:"modTimeUnixNano"`
	Kind            FileKind `json:"kind"`
	Spec            string   `json:"spec"`
	Name            string   `json:"name"`
	Creator         string   `json:"creator,omitempty"`
	Version         string   `json:"version,omitempty"`
	Tags            []string `json:"tags,omitempty"`
	ExternalWorld   string   `json:"externalWorld,omitempty"`
	GreetingCount   int      `json:"greetingCount"`
	LoreEntryCount  int      `json:"loreEntryCount"`
	RegexCount      int      `json:"regexCount"`
	HasWorldbook    bool     `json:"hasWorldbook"`
	HasEJS          bool     `json:"hasEjs"`
	HasMVU          bool     `json:"hasMvu"`
	HasRegexHTML    bool     `json:"hasRegexHtml"`
	HasTavernHelper bool     `json:"hasTavernHelper"`
}

// RegexRule represents a card-embedded SillyTavern regex_script item.
type RegexRule struct {
	ID            string `json:"id,omitempty"`
	ScriptName    string `json:"scriptName"`
	FindRegex     string `json:"findRegex"`
	ReplaceString string `json:"replaceString"`
	MarkdownOnly  bool   `json:"markdownOnly"`
	PromptOnly    bool   `json:"promptOnly"`
	Disabled      bool   `json:"disabled"`
}

// LoreEntrySummary represents a normalized worldbook entry for inspector & agent lore lookup.
type LoreEntrySummary struct {
	UID        any      `json:"uid,omitempty"`
	Comment    string   `json:"comment"`
	Keys       []string `json:"keys,omitempty"`
	Constant   bool     `json:"constant"`
	Enabled    bool     `json:"enabled"`
	CharLength int      `json:"charLength"`
	Preview    string   `json:"preview,omitempty"`
	Content    string   `json:"content,omitempty"`
}

// ParsedCard contains both fast summary metadata and full normalized CCv1/V2/V3 payload.
type ParsedCard struct {
	Summary          CardSummary        `json:"summary"`
	Description      string             `json:"description"`
	Personality      string             `json:"personality"`
	Scenario         string             `json:"scenario"`
	FirstMessage     string             `json:"firstMessage"`
	AltGreetings     []string           `json:"altGreetings,omitempty"`
	MesExample       string             `json:"mesExample,omitempty"`
	SystemPrompt     string             `json:"systemPrompt,omitempty"`
	PostHistoryInstr string             `json:"postHistoryInstructions,omitempty"`
	RegexScripts     []RegexRule        `json:"regexScripts,omitempty"`
	LoreEntries      []LoreEntrySummary `json:"loreEntries,omitempty"`
	RawJSON          json.RawMessage    `json:"rawJson,omitempty"`
}

// ParseFile parses a .png (tEXt/zTXt/iTXt chara/ccv3), .json, or .charx file.
func ParseFile(path string) (*ParsedCard, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	var rawJSON []byte

	switch ext {
	case ".png":
		rawJSON, err = ExtractPNGCardJSON(path)
		if err != nil {
			return nil, err
		}
	case ".json":
		rawJSON, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	case ".charx":
		rawJSON, err = extractCharxJSON(path)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported file extension: %s", ext)
	}

	return ParseCardBytes(rawJSON, path, info.Size(), info.ModTime().UnixNano())
}

// ExtractPNGCardJSON reads only PNG metadata chunks (skipping IDAT pixel decompression!)
// so multi-megabyte PNG cards parse in microseconds.
func ExtractPNGCardJSON(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil, err
	}
	if !bytes.Equal(magic[:], pngMagic) {
		return nil, errors.New("invalid PNG signature")
	}

	var ccv3Raw, charaRaw []byte
	var hdr [8]byte

	for {
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			break
		}
		length := binary.BigEndian.Uint32(hdr[0:4])
		chunkType := string(hdr[4:8])

		if chunkType == "IEND" {
			break
		}

		// Skip pixel & unrelated chunks via Seek without allocating memory!
		if chunkType != "tEXt" && chunkType != "zTXt" && chunkType != "iTXt" {
			if _, err := f.Seek(int64(length)+4, io.SeekCurrent); err != nil {
				break
			}
			continue
		}

		data := make([]byte, length)
		if _, err := io.ReadFull(f, data); err != nil {
			break
		}
		// Skip 4-byte CRC
		_, _ = f.Seek(4, io.SeekCurrent)

		key, val, ok := decodePNGTextChunk(chunkType, data)
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "ccv3":
			ccv3Raw = val
		case "chara":
			charaRaw = val
		}
	}

	chosen := ccv3Raw
	if len(chosen) == 0 {
		chosen = charaRaw
	}
	if len(chosen) == 0 {
		return nil, errors.New("png contains no ccv3/chara metadata")
	}

	trimmed := bytes.TrimSpace(chosen)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return trimmed, nil
	}
	decoded := make([]byte, base64.StdEncoding.DecodedLen(len(trimmed)))
	n, err := base64.StdEncoding.Decode(decoded, trimmed)
	if err != nil {
		// Fallback to RawStdEncoding if unpadded
		n, err = base64.RawStdEncoding.Decode(decoded, bytes.TrimRight(trimmed, "="))
		if err != nil {
			return nil, fmt.Errorf("base64 decode card chunk: %w", err)
		}
	}
	return decoded[:n], nil
}

func decodePNGTextChunk(chunkType string, data []byte) (string, []byte, bool) {
	nul := bytes.IndexByte(data, 0)
	if nul <= 0 {
		return "", nil, false
	}
	key := string(data[:nul])
	rest := data[nul+1:]

	switch chunkType {
	case "tEXt":
		return key, rest, true
	case "zTXt":
		if len(rest) < 2 {
			return "", nil, false
		}
		zr, err := zlib.NewReader(bytes.NewReader(rest[1:]))
		if err != nil {
			return "", nil, false
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			return "", nil, false
		}
		return key, out, true
	case "iTXt":
		if len(rest) < 2 {
			return "", nil, false
		}
		compFlag := rest[0]
		rem := rest[2:]
		// Skip language tag + translated keyword (2 NULs)
		for i := 0; i < 2; i++ {
			idx := bytes.IndexByte(rem, 0)
			if idx < 0 {
				return "", nil, false
			}
			rem = rem[idx+1:]
		}
		if compFlag == 1 {
			zr, err := zlib.NewReader(bytes.NewReader(rem))
			if err != nil {
				return "", nil, false
			}
			defer zr.Close()
			out, err := io.ReadAll(zr)
			if err != nil {
				return "", nil, false
			}
			return key, out, true
		}
		return key, rem, true
	}
	return "", nil, false
}

func extractCharxJSON(path string) ([]byte, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == "card.json" {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, errors.New("card.json not found in .charx archive")
}

// ParseCardBytes normalizes V1 legacy, CCv2, CCv3, standalone worldbooks, and presets.
func ParseCardBytes(rawJSON []byte, filePath string, fileSize int64, mtimeNs int64) (*ParsedCard, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawJSON, &top); err != nil {
		return nil, err
	}

	sum := CardSummary{
		FilePath:        filePath,
		FileSize:        fileSize,
		ModTimeUnixNano: mtimeNs,
		Kind:            KindUnknown,
	}

	// Detect standalone SillyTavern preset or exported regex script JSON
	if _, hasPrompts := top["prompts"]; hasPrompts {
		if _, hasOrder := top["prompt_order"]; hasOrder {
			sum.Kind = KindPreset
			sum.Name = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
			return &ParsedCard{Summary: sum}, nil
		}
	}
	if _, hasScriptName := top["scriptName"]; hasScriptName {
		if _, hasFindRegex := top["findRegex"]; hasFindRegex {
			sum.Kind = KindPreset
			sum.Name = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
			return &ParsedCard{Summary: sum}, nil
		}
	}

	// Detect standalone Worldbook JSON
	_, hasEntries := top["entries"]
	_, hasName := top["name"]
	_, hasData := top["data"]
	if hasEntries && !hasData && !hasName {
		sum.Kind = KindWorldbook
		sum.Name = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
		return &ParsedCard{Summary: sum}, nil
	}

	var spec, specVer string
	_ = json.Unmarshal(top["spec"], &spec)
	_ = json.Unmarshal(top["spec_version"], &specVer)
	if spec == "" {
		sum.Spec = "chara_card_v1"
	} else if specVer != "" {
		sum.Spec = spec + ":" + specVer
	} else {
		sum.Spec = spec
	}

	dataMap := top
	if rawData, ok := top["data"]; ok && len(rawData) > 0 && rawData[0] == '{' {
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(rawData, &inner); err == nil {
			dataMap = inner
		}
	}

	var pc ParsedCard
	_ = json.Unmarshal(dataMap["name"], &sum.Name)
	if sum.Name == "" {
		sum.Name = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	}
	_ = json.Unmarshal(dataMap["creator"], &sum.Creator)
	_ = json.Unmarshal(dataMap["character_version"], &sum.Version)
	_ = json.Unmarshal(dataMap["tags"], &sum.Tags)
	_ = json.Unmarshal(dataMap["description"], &pc.Description)
	_ = json.Unmarshal(dataMap["personality"], &pc.Personality)
	_ = json.Unmarshal(dataMap["scenario"], &pc.Scenario)
	_ = json.Unmarshal(dataMap["first_mes"], &pc.FirstMessage)
	_ = json.Unmarshal(dataMap["alternate_greetings"], &pc.AltGreetings)
	_ = json.Unmarshal(dataMap["mes_example"], &pc.MesExample)
	_ = json.Unmarshal(dataMap["system_prompt"], &pc.SystemPrompt)
	_ = json.Unmarshal(dataMap["post_history_instructions"], &pc.PostHistoryInstr)

	sum.Kind = KindCharacterCard
	sum.GreetingCount = len(pc.AltGreetings)
	if pc.FirstMessage != "" {
		sum.GreetingCount++
	}

	// Inspect embedded character_book
	if rawBook, ok := dataMap["character_book"]; ok && len(rawBook) > 2 {
		pc.LoreEntries = inspectWorldbook(rawBook, &sum)
	}

	// Inspect extensions (regex_scripts, external world, both new & legacy TavernHelper keys)
	if rawExt, ok := dataMap["extensions"]; ok && len(rawExt) > 2 {
		var extMap map[string]json.RawMessage
		if json.Unmarshal(rawExt, &extMap) == nil {
			_ = json.Unmarshal(extMap["world"], &sum.ExternalWorld)
			if rsRaw, ok := extMap["regex_scripts"]; ok {
				var rules []RegexRule
				if json.Unmarshal(rsRaw, &rules) == nil && len(rules) > 0 {
					pc.RegexScripts = rules
					sum.RegexCount = len(rules)
					rsStr := strings.ToLower(string(rsRaw))
					if strings.Contains(rsStr, "<!doctype html") || strings.Contains(rsStr, "<html") || strings.Contains(rsStr, "<div") || strings.Contains(rsStr, "<style") {
						sum.HasRegexHTML = true
					}
				}
			}
			if th, ok := extMap["tavern_helper"]; ok && len(th) > 4 {
				sum.HasTavernHelper = true
				if bytes.Contains(th, []byte("registerMvuSchema")) || bytes.Contains(th, []byte("MagVarUpdate")) {
					sum.HasMVU = true
				}
			}
			if thOld, ok := extMap["TavernHelper_scripts"]; ok && len(thOld) > 4 {
				sum.HasTavernHelper = true
			}
		}
	}

	pc.Summary = sum
	// Auto-attach external standalone worldbook (.json) when card has no embedded book (or supplements it)
	if len(pc.LoreEntries) == 0 && sum.ExternalWorld != "" && filePath != "" {
		if extEntries := LoadExternalWorldbook(filePath, sum.ExternalWorld); len(extEntries) > 0 {
			pc.LoreEntries = extEntries
			pc.Summary.HasWorldbook = true
			pc.Summary.LoreEntryCount = len(extEntries)
		}
	}
	pc.RawJSON = rawJSON
	return &pc, nil
}

// LoadExternalWorldbook resolves extensions.world against same-folder .json or SillyTavern ../worlds/.json.
func LoadExternalWorldbook(cardFilePath, worldName string) []LoreEntrySummary {
	name := strings.TrimSpace(worldName)
	if name == "" {
		return nil
	}
	if !strings.HasSuffix(strings.ToLower(name), ".json") {
		name += ".json"
	}
	dir := filepath.Dir(cardFilePath)
	candidates := []string{
		filepath.Join(dir, name),
		filepath.Join(filepath.Dir(dir), "worlds", name),
	}
	for _, cand := range candidates {
		raw, err := os.ReadFile(cand)
		if err != nil || len(raw) < 4 {
			continue
		}
		var dummy CardSummary
		if entries := inspectWorldbook(raw, &dummy); len(entries) > 0 {
			return entries
		}
	}
	return nil
}

func inspectWorldbook(rawBook json.RawMessage, sum *CardSummary) []LoreEntrySummary {
	var book struct {
		Entries json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(rawBook, &book) != nil || len(book.Entries) == 0 {
		return nil
	}
	var rawItems []json.RawMessage
	if book.Entries[0] == '[' {
		_ = json.Unmarshal(book.Entries, &rawItems)
	} else if book.Entries[0] == '{' {
		var mp map[string]json.RawMessage
		if json.Unmarshal(book.Entries, &mp) == nil {
			for _, v := range mp {
				rawItems = append(rawItems, v)
			}
		}
	}
	if len(rawItems) == 0 {
		return nil
	}
	sum.HasWorldbook = true
	sum.LoreEntryCount = len(rawItems)
	if bytes.Contains(rawBook, []byte("<%")) {
		sum.HasEJS = true
	}
	if bytes.Contains(rawBook, []byte("stat_data")) || bytes.Contains(rawBook, []byte("[InitVar]")) || bytes.Contains(rawBook, []byte("<status_current_variables>")) {
		sum.HasMVU = true
	}

	out := make([]LoreEntrySummary, 0, min(len(rawItems), 500))
	for i, raw := range rawItems {
		if i >= 500 {
			break
		}
		var item struct {
			UID      any      `json:"uid"`
			ID       any      `json:"id"`
			Comment  string   `json:"comment"`
			Name     string   `json:"name"`
			Keys     []string `json:"keys"`
			Key      []string `json:"key"`
			Constant bool     `json:"constant"`
			Enabled  *bool    `json:"enabled"`
			Disable  bool     `json:"disable"`
			Content  string   `json:"content"`
		}
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		title := strings.TrimSpace(item.Comment)
		if title == "" {
			title = strings.TrimSpace(item.Name)
		}
		keys := item.Keys
		if len(keys) == 0 {
			keys = item.Key
		}
		enabled := !item.Disable
		if item.Enabled != nil {
			enabled = *item.Enabled
		}
		uid := item.UID
		if uid == nil {
			uid = item.ID
		}
		runes := []rune(strings.TrimSpace(item.Content))
		preview := string(runes)
		if len(runes) > 180 {
			preview = string(runes[:180]) + "…"
		}
		out = append(out, LoreEntrySummary{
			UID:        uid,
			Comment:    title,
			Keys:       keys,
			Constant:   item.Constant,
			Enabled:    enabled,
			CharLength: len(runes),
			Preview:    preview,
			Content:    strings.Trim(item.Content, "\r\n"),
		})
	}
	return out
}
