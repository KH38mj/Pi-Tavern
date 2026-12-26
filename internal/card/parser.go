package card

import (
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

	"github.com/pi-tavern/pi-tavern/internal/world"
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// maxCardDataBytes caps metadata chunks, decompressed card payloads, and JSON card files.
const maxCardDataBytes int64 = 16 << 20 // 16 MiB

var errCardDataTooLarge = errors.New("card data exceeds maximum allowed size")

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errCardDataTooLarge
	}
	return data, nil
}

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
	ID              string                   `json:"id"`
	FilePath        string                   `json:"filePath"`
	FileSize        int64                    `json:"fileSize"`
	ModTimeUnixNano int64                    `json:"modTimeUnixNano"`
	Kind            FileKind                 `json:"kind"`
	Spec            string                   `json:"spec"`
	Name            string                   `json:"name"`
	Creator         string                   `json:"creator,omitempty"`
	Version         string                   `json:"version,omitempty"`
	Tags            []string                 `json:"tags,omitempty"`
	ExternalWorld   string                   `json:"externalWorld,omitempty"`
	GreetingCount   int                      `json:"greetingCount"`
	LoreEntryCount  int                      `json:"loreEntryCount"`
	RegexCount      int                      `json:"regexCount"`
	HasWorldbook    bool                     `json:"hasWorldbook"`
	HasEJS          bool                     `json:"hasEjs"`
	HasMVU          bool                     `json:"hasMvu"`
	HasRegexHTML    bool                     `json:"hasRegexHtml"`
	HasTavernHelper bool                     `json:"hasTavernHelper"`
	Compatibility   *CardCompatibilityReport `json:"compatibility,omitempty"`
	WorldSpec       *world.Spec              `json:"worldSpec,omitempty"`
}

// RegexRule represents a card-embedded SillyTavern regex_script item (1:1 with extensions/regex/engine.js).
type RegexRule struct {
	ID              string   `json:"id,omitempty"`
	ScriptName      string   `json:"scriptName"`
	FindRegex       string   `json:"findRegex"`
	ReplaceString   string   `json:"replaceString"`
	TrimStrings     []string `json:"trimStrings,omitempty"`
	Placement       []int    `json:"placement,omitempty"`
	MarkdownOnly    bool     `json:"markdownOnly"`
	PromptOnly      bool     `json:"promptOnly"`
	RunOnEdit       bool     `json:"runOnEdit,omitempty"`
	SubstituteRegex int      `json:"substituteRegex,omitempty"`
	MinDepth        *int     `json:"minDepth,omitempty"`
	MaxDepth        *int     `json:"maxDepth,omitempty"`
	Disabled        bool     `json:"disabled"`
}

// ScriptButton represents a TavernHelper quick-action button declared by a character script.
type ScriptButton struct {
	Name    string `json:"name"`
	Visible bool   `json:"visible"`
}

// TavernScript represents a normalized JS-Slash-Runner script (from modern tavern_helper or legacy TavernHelper_scripts).
type TavernScript struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Content       string         `json:"content,omitempty"`
	Info          string         `json:"info,omitempty"`
	Enabled       bool           `json:"enabled"`
	ButtonEnabled bool           `json:"buttonEnabled"`
	Buttons       []ScriptButton `json:"buttons,omitempty"`
	Data          map[string]any `json:"data,omitempty"`
}

// DepthPrompt represents SillyTavern character note (extensions.depth_prompt).
type DepthPrompt struct {
	Prompt string `json:"prompt"`
	Depth  int    `json:"depth"`
	Role   string `json:"role,omitempty"`
}

// LoreEntrySummary represents a normalized worldbook entry with full SillyTavern world-info.js fields.
type LoreEntrySummary struct {
	UID                       any             `json:"uid,omitempty"`
	World                     string          `json:"world,omitempty"`
	Comment                   string          `json:"comment"`
	Keys                      []string        `json:"keys,omitempty"`
	SecondaryKeys             []string        `json:"secondaryKeys,omitempty"`
	Selective                 bool            `json:"selective,omitempty"`
	SelectiveLogic            int             `json:"selectiveLogic,omitempty"`
	Constant                  bool            `json:"constant"`
	Enabled                   bool            `json:"enabled"`
	Order                     int             `json:"order,omitempty"`
	Position                  int             `json:"position,omitempty"`
	Depth                     int             `json:"depth,omitempty"`
	Role                      int             `json:"role,omitempty"`
	Probability               int             `json:"probability,omitempty"`
	UseProbability            bool            `json:"useProbability,omitempty"`
	ExcludeRecursion          bool            `json:"excludeRecursion,omitempty"`
	PreventRecursion          bool            `json:"preventRecursion,omitempty"`
	DelayUntilRecursion       int             `json:"delayUntilRecursion,omitempty"`
	ScanDepth                 *int            `json:"scanDepth,omitempty"`
	CaseSensitive             *bool           `json:"caseSensitive,omitempty"`
	MatchWholeWords           *bool           `json:"matchWholeWords,omitempty"`
	Sticky                    int             `json:"sticky,omitempty"`
	Cooldown                  int             `json:"cooldown,omitempty"`
	Delay                     int             `json:"delay,omitempty"`
	Group                     string          `json:"group,omitempty"`
	GroupOverride             bool            `json:"groupOverride,omitempty"`
	GroupWeight               int             `json:"groupWeight,omitempty"`
	UseGroupScoring           *bool           `json:"useGroupScoring,omitempty"`
	IgnoreBudget              bool            `json:"ignoreBudget,omitempty"`
	OutletName                string          `json:"outletName,omitempty"`
	Triggers                  []string        `json:"triggers,omitempty"`
	MatchPersonaDescription   bool            `json:"matchPersonaDescription,omitempty"`
	MatchCharacterDescription bool            `json:"matchCharacterDescription,omitempty"`
	MatchCharacterPersonality bool            `json:"matchCharacterPersonality,omitempty"`
	MatchCharacterDepthPrompt bool            `json:"matchCharacterDepthPrompt,omitempty"`
	MatchScenario             bool            `json:"matchScenario,omitempty"`
	MatchCreatorNotes         bool            `json:"matchCreatorNotes,omitempty"`
	CharLength                int             `json:"charLength"`
	Preview                   string          `json:"preview,omitempty"`
	Content                   string          `json:"content,omitempty"`
	Audience                  *world.Audience `json:"audience,omitempty"`
}

// ParsedCard contains both fast summary metadata and full normalized CCv1/V2/V3 payload.
type ParsedCard struct {
	Summary          CardSummary              `json:"summary"`
	Description      string                   `json:"description"`
	Personality      string                   `json:"personality"`
	Scenario         string                   `json:"scenario"`
	CreatorNotes     string                   `json:"creatorNotes,omitempty"`
	FirstMessage     string                   `json:"firstMessage"`
	AltGreetings     []string                 `json:"altGreetings,omitempty"`
	MesExample       string                   `json:"mesExample,omitempty"`
	SystemPrompt     string                   `json:"systemPrompt,omitempty"`
	PostHistoryInstr string                   `json:"postHistoryInstructions,omitempty"`
	DepthPrompt      *DepthPrompt             `json:"depthPrompt,omitempty"`
	RegexScripts     []RegexRule              `json:"regexScripts,omitempty"`
	LoreEntries      []LoreEntrySummary       `json:"loreEntries,omitempty"`
	TavernScripts    []TavernScript           `json:"tavernScripts,omitempty"`
	TavernScriptVars map[string]any           `json:"tavernScriptVars,omitempty"`
	ExtraWorlds      []string                 `json:"extraWorlds,omitempty"`
	CharxEntries     []CharxEntry             `json:"charxEntries,omitempty"`
	Compatibility    *CardCompatibilityReport `json:"compatibility,omitempty"`
	RawJSON          json.RawMessage          `json:"rawJson,omitempty"`
	WorldSpec        *world.Spec              `json:"worldSpec,omitempty"`
}

// ParseFile parses a .png (tEXt/zTXt/iTXt chara/ccv3), .json, or .charx file.
func ParseFile(path string) (*ParsedCard, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	var rawJSON []byte
	var charx *charxInspection

	switch ext {
	case ".png":
		rawJSON, err = ExtractPNGCardJSON(path)
		if err != nil {
			return nil, err
		}
	case ".json":
		if info.Size() > maxCardDataBytes {
			return nil, errCardDataTooLarge
		}
		f, openErr := os.Open(path)
		if openErr != nil {
			return nil, openErr
		}
		rawJSON, err = readLimited(f, maxCardDataBytes)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	case ".charx":
		charx, err = inspectCharxArchive(path, false)
		if err != nil {
			return nil, err
		}
		rawJSON = charx.CardJSON
	default:
		return nil, fmt.Errorf("unsupported file extension: %s", ext)
	}

	return parseCardBytesWithCharx(rawJSON, path, info.Size(), info.ModTime().UnixNano(), charx)
}

// ExtractPNGCardJSON reads only PNG metadata chunks (skipping IDAT pixel decompression!)
// so multi-megabyte PNG cards parse in microseconds.
func ExtractPNGCardJSON(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileSize := info.Size()

	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil, err
	}
	if !bytes.Equal(magic[:], pngMagic) {
		return nil, errors.New("invalid PNG signature")
	}

	var ccv3Raw, charaRaw []byte
	var hdr [8]byte
	offset := int64(len(magic))

	for {
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			break
		}
		offset += int64(len(hdr))
		length := binary.BigEndian.Uint32(hdr[0:4])
		chunkType := string(hdr[4:8])

		if chunkType == "IEND" {
			break
		}

		chunkLen := int64(length)
		remaining := fileSize - offset

		// Skip pixel & unrelated chunks via Seek without allocating memory!
		if chunkType != "tEXt" && chunkType != "zTXt" && chunkType != "iTXt" {
			if remaining < 4 || chunkLen > remaining-4 {
				break
			}
			if _, err := f.Seek(chunkLen+4, io.SeekCurrent); err != nil {
				break
			}
			offset += chunkLen + 4
			continue
		}

		if chunkLen > maxCardDataBytes {
			return nil, fmt.Errorf("png %s chunk length %d exceeds limit %d: %w", chunkType, length, maxCardDataBytes, errCardDataTooLarge)
		}
		if remaining < 4 || chunkLen > remaining-4 {
			return nil, fmt.Errorf("png %s chunk length %d exceeds remaining file size", chunkType, length)
		}

		data := make([]byte, length)
		if _, err := io.ReadFull(f, data); err != nil {
			return nil, err
		}
		// Skip 4-byte CRC
		if _, err := f.Seek(4, io.SeekCurrent); err != nil {
			return nil, err
		}
		offset += chunkLen + 4

		key, val, decErr := decodePNGTextChunk(chunkType, data)
		if decErr != nil {
			if errors.Is(decErr, errCardDataTooLarge) {
				return nil, decErr
			}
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

func decodePNGTextChunk(chunkType string, data []byte) (string, []byte, error) {
	nul := bytes.IndexByte(data, 0)
	if nul <= 0 {
		return "", nil, errors.New("invalid png text chunk header")
	}
	key := string(data[:nul])
	rest := data[nul+1:]

	switch chunkType {
	case "tEXt":
		return key, rest, nil
	case "zTXt":
		if len(rest) < 2 {
			return "", nil, errors.New("truncated zTXt chunk")
		}
		zr, err := zlib.NewReader(bytes.NewReader(rest[1:]))
		if err != nil {
			return "", nil, err
		}
		defer zr.Close()
		out, err := readLimited(zr, maxCardDataBytes)
		if err != nil {
			return "", nil, err
		}
		return key, out, nil
	case "iTXt":
		if len(rest) < 2 {
			return "", nil, errors.New("truncated iTXt chunk")
		}
		compFlag := rest[0]
		rem := rest[2:]
		// Skip language tag + translated keyword (2 NULs)
		for i := 0; i < 2; i++ {
			idx := bytes.IndexByte(rem, 0)
			if idx < 0 {
				return "", nil, errors.New("malformed iTXt chunk")
			}
			rem = rem[idx+1:]
		}
		if compFlag == 1 {
			zr, err := zlib.NewReader(bytes.NewReader(rem))
			if err != nil {
				return "", nil, err
			}
			defer zr.Close()
			out, err := readLimited(zr, maxCardDataBytes)
			if err != nil {
				return "", nil, err
			}
			return key, out, nil
		}
		return key, rem, nil
	}
	return "", nil, errors.New("unsupported png text chunk")
}

// ParseCardBytes normalizes V1 legacy, CCv2, CCv3, standalone worldbooks, and presets.
func ParseCardBytes(rawJSON []byte, filePath string, fileSize int64, mtimeNs int64) (*ParsedCard, error) {
	return parseCardBytesWithCharx(rawJSON, filePath, fileSize, mtimeNs, nil)
}

func parseCardBytesWithCharx(rawJSON []byte, filePath string, fileSize int64, mtimeNs int64, charx *charxInspection) (*ParsedCard, error) {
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
	hasDataObj := false
	if rawData, ok := top["data"]; ok {
		trimmedData := bytes.TrimSpace(rawData)
		if len(trimmedData) > 0 && trimmedData[0] == '{' {
			var inner map[string]json.RawMessage
			if err := json.Unmarshal(trimmedData, &inner); err == nil {
				dataMap = inner
				hasDataObj = true
			}
		}
	}

	hasCardField := spec != "" || hasDataObj
	if !hasCardField {
		for _, field := range []string{
			"first_mes",
			"description",
			"personality",
			"scenario",
			"mes_example",
			"character_book",
			"alternate_greetings",
			"system_prompt",
			"post_history_instructions",
		} {
			if _, ok := dataMap[field]; ok {
				hasCardField = true
				break
			}
		}
	}
	if !hasCardField {
		return &ParsedCard{Summary: sum}, nil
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
	_ = json.Unmarshal(dataMap["creator_notes"], &pc.CreatorNotes)
	if pc.CreatorNotes == "" {
		_ = json.Unmarshal(top["creatorcomment"], &pc.CreatorNotes)
	}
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
		defaultWorld := sum.Name
		pc.LoreEntries = inspectWorldbook(rawBook, &sum, defaultWorld)
	}

	// Inspect extensions (regex_scripts, external world, depth_prompt, both new & legacy TavernHelper keys)
	var extMap map[string]json.RawMessage
	if rawExt, ok := dataMap["extensions"]; ok && len(rawExt) > 2 {
		if json.Unmarshal(rawExt, &extMap) == nil {
			_ = json.Unmarshal(extMap["world"], &sum.ExternalWorld)
			_ = json.Unmarshal(extMap["extra_worlds"], &pc.ExtraWorlds)

			if dpRaw, ok := extMap["depth_prompt"]; ok && len(dpRaw) > 2 {
				var dp DepthPrompt
				if json.Unmarshal(dpRaw, &dp) == nil && strings.TrimSpace(dp.Prompt) != "" {
					if dp.Depth == 0 && !bytes.Contains(dpRaw, []byte(`"depth":0`)) && !bytes.Contains(dpRaw, []byte(`"depth": 0`)) {
						dp.Depth = 4
					}
					pc.DepthPrompt = &dp
				}
			}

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
				scripts, vars := parseModernTavernHelper(th)
				if len(scripts) > 0 {
					pc.TavernScripts = append(pc.TavernScripts, scripts...)
				}
				if len(vars) > 0 {
					pc.TavernScriptVars = vars
				}
			}
			if thOld, ok := extMap["TavernHelper_scripts"]; ok && len(thOld) > 4 {
				sum.HasTavernHelper = true
				if bytes.Contains(thOld, []byte("registerMvuSchema")) || bytes.Contains(thOld, []byte("MagVarUpdate")) {
					sum.HasMVU = true
				}
				if len(pc.TavernScripts) == 0 {
					pc.TavernScripts = parseLegacyTavernHelper(thOld)
				}
			}
			if thOldVars, ok := extMap["TavernHelper_characterScriptVariables"]; ok && len(thOldVars) > 2 && len(pc.TavernScriptVars) == 0 {
				var v map[string]any
				if json.Unmarshal(thOldVars, &v) == nil && len(v) > 0 {
					pc.TavernScriptVars = v
				}
			}
			if rawWorld, ok := extMap["pi_tavern_world"]; ok && len(bytes.TrimSpace(rawWorld)) > 0 {
				spec, err := world.ParseSpecJSON(rawWorld)
				if err != nil {
					return nil, fmt.Errorf("invalid extensions.pi_tavern_world: %w", err)
				}
				pc.WorldSpec = spec
				sum.WorldSpec = spec
			}
		}
	}

	pc.Summary = sum
	// Auto-attach external standalone worldbook (.json) when card has no embedded book, plus any extra_worlds
	if len(pc.LoreEntries) == 0 && sum.ExternalWorld != "" && filePath != "" {
		if extEntries := LoadExternalWorldbook(filePath, sum.ExternalWorld); len(extEntries) > 0 {
			pc.LoreEntries = extEntries
			pc.Summary.HasWorldbook = true
			pc.Summary.LoreEntryCount = len(extEntries)
			for _, e := range extEntries {
				if strings.Contains(e.Content, "<%") {
					pc.Summary.HasEJS = true
				}
				if strings.Contains(e.Content, "stat_data") || strings.Contains(strings.ToLower(e.Comment), "[initvar]") {
					pc.Summary.HasMVU = true
				}
			}
		}
	}
	if len(pc.ExtraWorlds) > 0 && filePath != "" {
		for _, wName := range pc.ExtraWorlds {
			if strings.EqualFold(wName, sum.ExternalWorld) {
				continue
			}
			if extra := LoadExternalWorldbook(filePath, wName); len(extra) > 0 {
				pc.LoreEntries = append(pc.LoreEntries, extra...)
				pc.Summary.HasWorldbook = true
				pc.Summary.LoreEntryCount = len(pc.LoreEntries)
			}
		}
	}
	if charx != nil {
		pc.CharxEntries = charx.Entries
	}
	pc.Compatibility = buildCardCompatibilityReport(&pc, filePath, extMap, charx)
	pc.Summary.Compatibility = pc.Compatibility
	pc.RawJSON = rawJSON
	return &pc, nil
}

// LoadExternalWorldbook resolves extensions.world against same-folder .json or SillyTavern ../worlds/.json.
func LoadExternalWorldbook(cardFilePath, worldName string) []LoreEntrySummary {
	cleanWorld := strings.TrimSpace(worldName)
	if cleanWorld == "" {
		return nil
	}
	name := cleanWorld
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
		if entries := inspectWorldbook(raw, &dummy, strings.TrimSuffix(cleanWorld, ".json")); len(entries) > 0 {
			return entries
		}
	}
	return nil
}

func parseModernTavernHelper(raw json.RawMessage) ([]TavernScript, map[string]any) {
	var objMap map[string]json.RawMessage
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	// Modern JS-Slash-Runner allows either { scripts: [...], variables: {...} } or [["scripts", [...]], ["variables", {...}]]
	if trimmed[0] == '[' {
		var pairs [][]json.RawMessage
		if json.Unmarshal(trimmed, &pairs) == nil {
			objMap = make(map[string]json.RawMessage, len(pairs))
			for _, p := range pairs {
				if len(p) == 2 {
					var k string
					if json.Unmarshal(p[0], &k) == nil && k != "" {
						objMap[k] = p[1]
					}
				}
			}
		}
	} else if trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &objMap)
	}
	if len(objMap) == 0 {
		return nil, nil
	}

	var vars map[string]any
	if vRaw, ok := objMap["variables"]; ok {
		_ = json.Unmarshal(vRaw, &vars)
	}

	var tree []json.RawMessage
	if sRaw, ok := objMap["scripts"]; ok {
		_ = json.Unmarshal(sRaw, &tree)
	}
	var out []TavernScript
	for _, nodeRaw := range tree {
		var header struct {
			Type    string            `json:"type"`
			Enabled *bool             `json:"enabled"`
			Scripts []json.RawMessage `json:"scripts"`
		}
		if json.Unmarshal(nodeRaw, &header) != nil {
			continue
		}
		if header.Type == "folder" {
			folderEnabled := header.Enabled == nil || *header.Enabled
			for _, childRaw := range header.Scripts {
				if sc, ok := decodeSingleModernScript(childRaw, folderEnabled); ok {
					out = append(out, sc)
				}
			}
		} else {
			if sc, ok := decodeSingleModernScript(nodeRaw, true); ok {
				out = append(out, sc)
			}
		}
	}
	return out, vars
}

func decodeSingleModernScript(raw json.RawMessage, parentEnabled bool) (TavernScript, bool) {
	var item struct {
		ID      string         `json:"id"`
		Name    string         `json:"name"`
		Content string         `json:"content"`
		Info    string         `json:"info"`
		Enabled *bool          `json:"enabled"`
		Data    map[string]any `json:"data"`
		Button  struct {
			Enabled *bool          `json:"enabled"`
			Buttons []ScriptButton `json:"buttons"`
		} `json:"button"`
		Buttons []ScriptButton `json:"buttons"`
	}
	if json.Unmarshal(raw, &item) != nil || (strings.TrimSpace(item.Content) == "" && len(item.Button.Buttons) == 0 && len(item.Buttons) == 0) {
		return TavernScript{}, false
	}
	enabled := parentEnabled && (item.Enabled == nil || *item.Enabled)
	btnEnabled := item.Button.Enabled == nil || *item.Button.Enabled
	btns := item.Button.Buttons
	if len(btns) == 0 {
		btns = item.Buttons
	}
	return TavernScript{
		ID:            item.ID,
		Name:          item.Name,
		Content:       item.Content,
		Info:          item.Info,
		Enabled:       enabled,
		ButtonEnabled: btnEnabled,
		Buttons:       btns,
		Data:          item.Data,
	}, true
}

func parseLegacyTavernHelper(raw json.RawMessage) []TavernScript {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	var out []TavernScript
	for _, elem := range list {
		var wrap struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		}
		if json.Unmarshal(elem, &wrap) == nil && len(wrap.Value) > 0 {
			if wrap.Type == "folder" {
				var sub []json.RawMessage
				if json.Unmarshal(wrap.Value, &sub) == nil {
					for _, child := range sub {
						if sc, ok := decodeSingleModernScript(child, true); ok {
							out = append(out, sc)
						}
					}
				}
				continue
			}
			if sc, ok := decodeSingleModernScript(wrap.Value, true); ok {
				out = append(out, sc)
				continue
			}
		}
		if sc, ok := decodeSingleModernScript(elem, true); ok {
			out = append(out, sc)
		}
	}
	return out
}

func parseIntOrBoolDelay(v any) int {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return int(x)
	case int:
		return x
	default:
		return 0
	}
}

func parsePositionValue(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "before_char", "0":
			return 0
		case "after_char", "1":
			return 1
		case "an_top", "before_an", "2":
			return 2
		case "an_bottom", "after_an", "3":
			return 3
		case "at_depth", "4":
			return 4
		case "em_top", "5":
			return 5
		case "em_bottom", "6":
			return 6
		case "outlet", "7":
			return 7
		}
	}
	return 0
}

func inspectWorldbook(rawBook json.RawMessage, sum *CardSummary, fallbackWorld string) []LoreEntrySummary {
	var book struct {
		Name    string          `json:"name"`
		Entries json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(rawBook, &book) != nil || len(book.Entries) == 0 {
		return nil
	}
	worldName := strings.TrimSpace(book.Name)
	if worldName == "" {
		worldName = fallbackWorld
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
	if bytes.Contains(rawBook, []byte("stat_data")) || bytes.Contains(rawBook, []byte("[InitVar]")) || bytes.Contains(rawBook, []byte("[InitialVariables]")) || bytes.Contains(rawBook, []byte("@@initial_variables")) || bytes.Contains(rawBook, []byte("<status_current_variables>")) {
		sum.HasMVU = true
	}

	out := make([]LoreEntrySummary, 0, min(len(rawItems), 2500))
	for i, raw := range rawItems {
		if i >= 2500 {
			break
		}
		var item struct {
			UID                       any             `json:"uid"`
			ID                        any             `json:"id"`
			Comment                   string          `json:"comment"`
			Name                      string          `json:"name"`
			Keys                      []string        `json:"keys"`
			Key                       []string        `json:"key"`
			SecondaryKeys             []string        `json:"secondary_keys"`
			KeySecondary              []string        `json:"keysecondary"`
			Selective                 *bool           `json:"selective"`
			SelectiveLogic            *int            `json:"selectiveLogic"`
			Constant                  bool            `json:"constant"`
			Enabled                   *bool           `json:"enabled"`
			Disable                   bool            `json:"disable"`
			Order                     *int            `json:"order"`
			InsertionOrder            *int            `json:"insertion_order"`
			Position                  any             `json:"position"`
			Depth                     *int            `json:"depth"`
			Role                      *int            `json:"role"`
			Probability               *int            `json:"probability"`
			UseProbability            *bool           `json:"useProbability"`
			ExcludeRecursion          *bool           `json:"excludeRecursion"`
			PreventRecursion          *bool           `json:"preventRecursion"`
			DelayUntilRecursion       any             `json:"delayUntilRecursion"`
			ScanDepth                 *int            `json:"scanDepth"`
			CaseSensitive             *bool           `json:"caseSensitive"`
			CaseSensitiveSnake        *bool           `json:"case_sensitive"`
			MatchWholeWords           *bool           `json:"matchWholeWords"`
			Sticky                    *int            `json:"sticky"`
			Cooldown                  *int            `json:"cooldown"`
			Delay                     *int            `json:"delay"`
			Group                     string          `json:"group"`
			GroupOverride             *bool           `json:"groupOverride"`
			GroupWeight               *int            `json:"groupWeight"`
			UseGroupScoring           *bool           `json:"useGroupScoring"`
			IgnoreBudget              *bool           `json:"ignoreBudget"`
			OutletName                string          `json:"outletName"`
			Triggers                  []string        `json:"triggers"`
			MatchPersonaDescription   bool            `json:"matchPersonaDescription"`
			MatchCharacterDescription bool            `json:"matchCharacterDescription"`
			MatchCharacterPersonality bool            `json:"matchCharacterPersonality"`
			MatchCharacterDepthPrompt bool            `json:"matchCharacterDepthPrompt"`
			MatchScenario             bool            `json:"matchScenario"`
			MatchCreatorNotes         bool            `json:"matchCreatorNotes"`
			Content                   string          `json:"content"`
			Audience                  *world.Audience `json:"audience"`
			Extensions                struct {
				Position                  any             `json:"position"`
				Depth                     *int            `json:"depth"`
				Role                      *int            `json:"role"`
				SelectiveLogic            *int            `json:"selectiveLogic"`
				Probability               *int            `json:"probability"`
				UseProbability            *bool           `json:"useProbability"`
				ExcludeRecursion          *bool           `json:"exclude_recursion"`
				PreventRecursion          *bool           `json:"prevent_recursion"`
				DelayUntilRecursion       any             `json:"delay_until_recursion"`
				ScanDepth                 *int            `json:"scan_depth"`
				CaseSensitive             *bool           `json:"case_sensitive"`
				MatchWholeWords           *bool           `json:"match_whole_words"`
				Sticky                    *int            `json:"sticky"`
				Cooldown                  *int            `json:"cooldown"`
				Delay                     *int            `json:"delay"`
				Group                     string          `json:"group"`
				GroupOverride             *bool           `json:"group_override"`
				GroupWeight               *int            `json:"group_weight"`
				UseGroupScoring           *bool           `json:"use_group_scoring"`
				IgnoreBudget              *bool           `json:"ignore_budget"`
				OutletName                string          `json:"outlet_name"`
				Triggers                  []string        `json:"triggers"`
				MatchPersonaDescription   bool            `json:"match_persona_description"`
				MatchCharacterDescription bool            `json:"match_character_description"`
				MatchCharacterPersonality bool            `json:"match_character_personality"`
				MatchCharacterDepthPrompt bool            `json:"match_character_depth_prompt"`
				MatchScenario             bool            `json:"match_scenario"`
				MatchCreatorNotes         bool            `json:"match_creator_notes"`
				PiTavernAudience          *world.Audience `json:"pi_tavern_audience"`
			} `json:"extensions"`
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
		secKeys := item.SecondaryKeys
		if len(secKeys) == 0 {
			secKeys = item.KeySecondary
		}
		selective := len(secKeys) > 0
		if item.Selective != nil {
			selective = *item.Selective
		}
		selLogic := 0
		if item.SelectiveLogic != nil {
			selLogic = *item.SelectiveLogic
		} else if item.Extensions.SelectiveLogic != nil {
			selLogic = *item.Extensions.SelectiveLogic
		}
		order := 100
		if item.Order != nil {
			order = *item.Order
		} else if item.InsertionOrder != nil {
			order = *item.InsertionOrder
		}
		pos := parsePositionValue(item.Position)
		if item.Extensions.Position != nil {
			pos = parsePositionValue(item.Extensions.Position)
		}
		depth := 4
		if item.Depth != nil {
			depth = *item.Depth
		} else if item.Extensions.Depth != nil {
			depth = *item.Extensions.Depth
		}
		role := 0
		if item.Role != nil {
			role = *item.Role
		} else if item.Extensions.Role != nil {
			role = *item.Extensions.Role
		}
		prob := 100
		if item.Probability != nil {
			prob = *item.Probability
		} else if item.Extensions.Probability != nil {
			prob = *item.Extensions.Probability
		}
		useProb := false
		if item.UseProbability != nil {
			useProb = *item.UseProbability
		} else if item.Extensions.UseProbability != nil {
			useProb = *item.Extensions.UseProbability
		}
		exclRec := false
		if item.ExcludeRecursion != nil {
			exclRec = *item.ExcludeRecursion
		} else if item.Extensions.ExcludeRecursion != nil {
			exclRec = *item.Extensions.ExcludeRecursion
		}
		prevRec := false
		if item.PreventRecursion != nil {
			prevRec = *item.PreventRecursion
		} else if item.Extensions.PreventRecursion != nil {
			prevRec = *item.Extensions.PreventRecursion
		}
		delayRec := parseIntOrBoolDelay(item.DelayUntilRecursion)
		if delayRec == 0 && item.Extensions.DelayUntilRecursion != nil {
			delayRec = parseIntOrBoolDelay(item.Extensions.DelayUntilRecursion)
		}
		scanDepth := item.ScanDepth
		if scanDepth == nil {
			scanDepth = item.Extensions.ScanDepth
		}
		caseSens := item.CaseSensitive
		if caseSens == nil {
			caseSens = item.CaseSensitiveSnake
		}
		if caseSens == nil {
			caseSens = item.Extensions.CaseSensitive
		}
		wholeWords := item.MatchWholeWords
		if wholeWords == nil {
			wholeWords = item.Extensions.MatchWholeWords
		}
		sticky := 0
		if item.Sticky != nil {
			sticky = *item.Sticky
		} else if item.Extensions.Sticky != nil {
			sticky = *item.Extensions.Sticky
		}
		cooldown := 0
		if item.Cooldown != nil {
			cooldown = *item.Cooldown
		} else if item.Extensions.Cooldown != nil {
			cooldown = *item.Extensions.Cooldown
		}
		delay := 0
		if item.Delay != nil {
			delay = *item.Delay
		} else if item.Extensions.Delay != nil {
			delay = *item.Extensions.Delay
		}
		grp := item.Group
		if grp == "" {
			grp = item.Extensions.Group
		}
		grpOverride := false
		if item.GroupOverride != nil {
			grpOverride = *item.GroupOverride
		} else if item.Extensions.GroupOverride != nil {
			grpOverride = *item.Extensions.GroupOverride
		}
		grpWeight := 100
		if item.GroupWeight != nil {
			grpWeight = *item.GroupWeight
		} else if item.Extensions.GroupWeight != nil {
			grpWeight = *item.Extensions.GroupWeight
		}
		useGrpScoring := item.UseGroupScoring
		if useGrpScoring == nil {
			useGrpScoring = item.Extensions.UseGroupScoring
		}
		ignoreBudget := false
		if item.IgnoreBudget != nil {
			ignoreBudget = *item.IgnoreBudget
		} else if item.Extensions.IgnoreBudget != nil {
			ignoreBudget = *item.Extensions.IgnoreBudget
		}
		outlet := item.OutletName
		if outlet == "" {
			outlet = item.Extensions.OutletName
		}
		triggers := item.Triggers
		if len(triggers) == 0 {
			triggers = item.Extensions.Triggers
		}

		enabled := !item.Disable
		if item.Enabled != nil {
			enabled = *item.Enabled
		}
		uid := item.UID
		if uid == nil {
			uid = item.ID
		}
		if uid == nil {
			uid = i
		}
		runes := []rune(strings.TrimSpace(item.Content))
		preview := string(runes)
		if len(runes) > 180 {
			preview = string(runes[:180]) + "…"
		}
		var aud *world.Audience
		if item.Audience != nil && item.Audience.Valid() {
			cp := *item.Audience
			cp.Readers = append([]string(nil), item.Audience.Readers...)
			aud = &cp
		} else if item.Extensions.PiTavernAudience != nil && item.Extensions.PiTavernAudience.Valid() {
			cp := *item.Extensions.PiTavernAudience
			cp.Readers = append([]string(nil), item.Extensions.PiTavernAudience.Readers...)
			aud = &cp
		}
		out = append(out, LoreEntrySummary{
			UID:                       uid,
			World:                     worldName,
			Comment:                   title,
			Keys:                      keys,
			SecondaryKeys:             secKeys,
			Selective:                 selective,
			SelectiveLogic:            selLogic,
			Constant:                  item.Constant,
			Enabled:                   enabled,
			Order:                     order,
			Position:                  pos,
			Depth:                     depth,
			Role:                      role,
			Probability:               prob,
			UseProbability:            useProb,
			ExcludeRecursion:          exclRec,
			PreventRecursion:          prevRec,
			DelayUntilRecursion:       delayRec,
			ScanDepth:                 scanDepth,
			CaseSensitive:             caseSens,
			MatchWholeWords:           wholeWords,
			Sticky:                    sticky,
			Cooldown:                  cooldown,
			Delay:                     delay,
			Group:                     grp,
			GroupOverride:             grpOverride,
			GroupWeight:               grpWeight,
			UseGroupScoring:           useGrpScoring,
			IgnoreBudget:              ignoreBudget,
			OutletName:                outlet,
			Triggers:                  triggers,
			MatchPersonaDescription:   item.MatchPersonaDescription || item.Extensions.MatchPersonaDescription,
			MatchCharacterDescription: item.MatchCharacterDescription || item.Extensions.MatchCharacterDescription,
			MatchCharacterPersonality: item.MatchCharacterPersonality || item.Extensions.MatchCharacterPersonality,
			MatchCharacterDepthPrompt: item.MatchCharacterDepthPrompt || item.Extensions.MatchCharacterDepthPrompt,
			MatchScenario:             item.MatchScenario || item.Extensions.MatchScenario,
			MatchCreatorNotes:         item.MatchCreatorNotes || item.Extensions.MatchCreatorNotes,
			CharLength:                len(runes),
			Preview:                   preview,
			Content:                   strings.Trim(item.Content, "\r\n"),
			Audience:                  aud,
		})
	}
	return out
}

// LoreOverride defines per-session non-destructive overrides for a single worldbook entry.
type LoreOverride struct {
	Mode    string    `json:"mode,omitempty"` // "const" | "key" | "off" | ""
	Comment *string   `json:"comment,omitempty"`
	Keys    *[]string `json:"keys,omitempty"`
	Content *string   `json:"content,omitempty"`
}

// LoreEntryKey computes the deterministic per-card key shared between Go backend and WebUI (`${idx}:${uid}`).
func LoreEntryKey(idx int, uid any) string {
	if uid == nil {
		return fmt.Sprintf("%d:", idx)
	}
	if f, ok := uid.(float64); ok && f == float64(int64(f)) {
		return fmt.Sprintf("%d:%d", idx, int64(f))
	}
	return fmt.Sprintf("%d:%v", idx, uid)
}

// ApplyLoreOverrides returns a shallow-cloned slice of LoreEntrySummary with session-level status/key/content overrides applied.
func ApplyLoreOverrides(entries []LoreEntrySummary, overridesJSON string) []LoreEntrySummary {
	trimmed := strings.TrimSpace(overridesJSON)
	if len(entries) == 0 || trimmed == "" || trimmed == "{}" {
		return entries
	}
	var ovMap map[string]LoreOverride
	if err := json.Unmarshal([]byte(trimmed), &ovMap); err != nil || len(ovMap) == 0 {
		return entries
	}
	out := make([]LoreEntrySummary, len(entries))
	copy(out, entries)
	for i := range out {
		ov, ok := ovMap[LoreEntryKey(i, out[i].UID)]
		if !ok {
			continue
		}
		switch ov.Mode {
		case "const":
			out[i].Enabled = true
			out[i].Constant = true
		case "key":
			out[i].Enabled = true
			out[i].Constant = false
		case "off":
			out[i].Enabled = false
		}
		if ov.Comment != nil {
			out[i].Comment = strings.TrimSpace(*ov.Comment)
		}
		if ov.Keys != nil {
			cleaned := make([]string, 0, len(*ov.Keys))
			for _, k := range *ov.Keys {
				if kw := strings.TrimSpace(k); kw != "" {
					cleaned = append(cleaned, kw)
				}
			}
			out[i].Keys = cleaned
		}
		if ov.Content != nil {
			c := strings.Trim(*ov.Content, "\r\n")
			out[i].Content = c
			runes := []rune(c)
			out[i].CharLength = len(runes)
			if len(runes) > 140 {
				out[i].Preview = string(runes[:140]) + "…"
			} else {
				out[i].Preview = c
			}
		}
	}
	return out
}

// ParseWorldbookBytes parses a standalone SillyTavern World Info / Lorebook (.json) file.
// It supports standard `{ "entries": { ... } }`, `{ "entries": [ ... ] }`, and top-level `{ "name": "...", "entries": ... }`.
func ParseWorldbookBytes(rawJSON []byte, fallbackName string) (string, []LoreEntrySummary, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return "", nil, errors.New("不是有效的 JSON 对象文件")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return "", nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	if _, hasPrompts := probe["prompts"]; hasPrompts {
		return "", nil, errors.New("该文件是「酒馆预设 (Preset)」，请在设置 → 写作风格与酒馆预设中导入")
	}
	if _, hasSpec := probe["spec"]; hasSpec {
		return "", nil, errors.New("该文件是「角色卡 (Character Card)」，请在卡片库中导入")
	}
	if _, hasFind := probe["findRegex"]; hasFind {
		return "", nil, errors.New("该文件是「单条正则脚本」，而非世界书")
	}

	var meta struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(trimmed, &meta)
	wbName := strings.TrimSpace(meta.Name)
	if wbName == "" {
		wbName = strings.TrimSpace(fallbackName)
	}
	if wbName == "" {
		wbName = "未命名世界书"
	}

	var dummy CardSummary
	entries := inspectWorldbook(trimmed, &dummy, wbName)
	if len(entries) == 0 {
		return "", nil, errors.New("未识别到有效的世界书词条 (缺少 entries 字段或词条为空)")
	}
	return wbName, entries, nil
}
