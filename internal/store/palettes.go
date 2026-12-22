package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"unicode/utf8"
)

// Palette is the bounded THEME-1 v1 visual overlay package. Only two classic
// UI accent colors are accepted; arbitrary paths, CSS, HTML, JS and URLs are
// rejected by strict field and character validation.
type Palette struct {
	APIVersion int              `json:"apiVersion"`
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Version    string           `json:"version"`
	Resources  PaletteResources `json:"resources"`
}

type PaletteResources struct {
	Dark  string `json:"dark"`
	Light string `json:"light"`
}

// PaletteState is the shared tavern-level preference, stored separately from
// chat sessions so packs cannot bind to cards.
type PaletteState struct {
	Revision int64     `json:"revision"`
	Active   string    `json:"active"`
	Packs    []Palette `json:"packs"`
}

var (
	ErrInvalidPalette          = errors.New("invalid palette")
	ErrPaletteRevisionConflict = errors.New("palette revision conflict")
	ErrPaletteExists           = errors.New("palette id already exists")
	ErrPaletteLimit            = errors.New("palette limit reached")
	ErrPaletteNotFound         = errors.New("palette not found")
)

const (
	paletteSettingsKey = "palettes"
	maxPaletteBytes    = 4096
	maxPalettePacks    = 12
	paletteDarkBG      = "#1f1c19"
	paletteLightBG     = "#faf7f0"
	paletteMinContrast = 4.5
)

var (
	paletteIDRe        = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	paletteVersionRe   = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$`)
	reservedPaletteIDs = map[string]bool{
		"dark": true, "light": true, "cassette": true, "crimson": true, "sky": true, "default": true,
	}
)

// ParsePalette validates one UTF-8, BOM-free THEME-1 v1 pack (max 4096 bytes)
// with strict JSON parsing: no duplicate keys, unknown fields, case variants,
// nulls or extra data.
func ParsePalette(raw []byte) (Palette, error) {
	if len(raw) == 0 || len(raw) > maxPaletteBytes || !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return Palette{}, fmt.Errorf("%w: bytes", ErrInvalidPalette)
	}
	root, err := decodeStrictPaletteJSON(raw)
	if err != nil {
		return Palette{}, err
	}
	obj, ok := root.(map[string]any)
	if !ok || !hasExactKeys(obj, "apiVersion", "id", "name", "version", "resources") {
		return Palette{}, fmt.Errorf("%w: fields", ErrInvalidPalette)
	}
	apiVersion, ok := obj["apiVersion"].(json.Number)
	if !ok || string(apiVersion) != "1" {
		return Palette{}, fmt.Errorf("%w: apiVersion", ErrInvalidPalette)
	}
	id, okID := obj["id"].(string)
	name, okName := obj["name"].(string)
	version, okVersion := obj["version"].(string)
	resources, okResources := obj["resources"].(map[string]any)
	if !okID || !okName || !okVersion || !okResources || !hasExactKeys(resources, "dark", "light") {
		return Palette{}, fmt.Errorf("%w: fields", ErrInvalidPalette)
	}
	dark, okDark := resources["dark"].(string)
	light, okLight := resources["light"].(string)
	if !okDark || !okLight {
		return Palette{}, fmt.Errorf("%w: resources", ErrInvalidPalette)
	}
	p := Palette{
		APIVersion: 1,
		ID:         id,
		Name:       name,
		Version:    version,
		Resources:  PaletteResources{Dark: dark, Light: light},
	}
	if err := validatePalette(p); err != nil {
		return Palette{}, err
	}
	return p, nil
}

func decodeStrictPaletteJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := decodeStrictPaletteValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalidPalette)
	}
	return value, nil
}

func decodeStrictPaletteValue(dec *json.Decoder, depth int) (any, error) {
	if depth > 8 {
		return nil, fmt.Errorf("%w: nesting", ErrInvalidPalette)
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: json syntax", ErrInvalidPalette)
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("%w: json syntax", ErrInvalidPalette)
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("%w: object key", ErrInvalidPalette)
			}
			if _, duplicate := obj[key]; duplicate {
				return nil, fmt.Errorf("%w: duplicate field", ErrInvalidPalette)
			}
			value, err := decodeStrictPaletteValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = value
		}
		end, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: json syntax", ErrInvalidPalette)
		}
		if endDelim, ok := end.(json.Delim); !ok || endDelim != '}' {
			return nil, fmt.Errorf("%w: object end", ErrInvalidPalette)
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			value, err := decodeStrictPaletteValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, value)
		}
		end, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: json syntax", ErrInvalidPalette)
		}
		if endDelim, ok := end.(json.Delim); !ok || endDelim != ']' {
			return nil, fmt.Errorf("%w: array end", ErrInvalidPalette)
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("%w: delimiter", ErrInvalidPalette)
	}
}

func hasExactKeys(obj map[string]any, keys ...string) bool {
	if len(obj) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := obj[key]; !ok {
			return false
		}
	}
	return true
}

func validatePalette(p Palette) error {
	if p.APIVersion != 1 {
		return fmt.Errorf("%w: apiVersion", ErrInvalidPalette)
	}
	if !paletteIDRe.MatchString(p.ID) || reservedPaletteIDs[p.ID] {
		return fmt.Errorf("%w: id", ErrInvalidPalette)
	}
	if err := validatePaletteName(p.Name); err != nil {
		return err
	}
	if !paletteVersionRe.MatchString(p.Version) {
		return fmt.Errorf("%w: version", ErrInvalidPalette)
	}
	if err := validatePaletteColor(p.Resources.Dark, paletteDarkBG); err != nil {
		return err
	}
	if err := validatePaletteColor(p.Resources.Light, paletteLightBG); err != nil {
		return err
	}
	return nil
}

func validatePaletteName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: name", ErrInvalidPalette)
	}
	runes := []rune(name)
	if len(runes) > 32 || runes[0] == ' ' || runes[len(runes)-1] == ' ' {
		return fmt.Errorf("%w: name", ErrInvalidPalette)
	}
	for _, r := range runes {
		allowed := r == ' ' || r == '-' ||
			(r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
			(r >= 0x4E00 && r <= 0x9FFF)
		if !allowed {
			return fmt.Errorf("%w: name", ErrInvalidPalette)
		}
	}
	return nil
}

func validatePaletteColor(color, background string) error {
	fg, ok := parsePaletteHex(color)
	if !ok {
		return fmt.Errorf("%w: color", ErrInvalidPalette)
	}
	bg, ok := parsePaletteHex(background)
	if !ok {
		return fmt.Errorf("%w: background", ErrInvalidPalette)
	}
	fgLum := paletteLuminance(fg)
	bgLum := paletteLuminance(bg)
	high, low := fgLum, bgLum
	if high < low {
		high, low = low, high
	}
	if (high+0.05)/(low+0.05) < paletteMinContrast {
		return fmt.Errorf("%w: contrast", ErrInvalidPalette)
	}
	return nil
}

func parsePaletteHex(s string) ([3]uint8, bool) {
	var rgb [3]uint8
	if len(s) != 7 || s[0] != '#' {
		return rgb, false
	}
	for i := 0; i < 3; i++ {
		hi, okHi := paletteHexDigit(s[1+i*2])
		lo, okLo := paletteHexDigit(s[2+i*2])
		if !okHi || !okLo {
			return rgb, false
		}
		rgb[i] = hi<<4 | lo
	}
	return rgb, true
}

func paletteHexDigit(c byte) (uint8, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func paletteLuminance(rgb [3]uint8) float64 {
	return 0.2126*paletteLinearChannel(rgb[0]) + 0.7152*paletteLinearChannel(rgb[1]) + 0.0722*paletteLinearChannel(rgb[2])
}

func paletteLinearChannel(c uint8) float64 {
	value := float64(c) / 255
	if value <= 0.03928 {
		return value / 12.92
	}
	return math.Pow((value+0.055)/1.055, 2.4)
}

func defaultPaletteState() PaletteState {
	return PaletteState{Packs: []Palette{}}
}

// Palettes returns the shared palette preference. Missing or corrupt stored
// values fall back to the default state so a later save can replace them.
func (s *Store) Palettes(ctx context.Context) (PaletteState, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='palettes'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultPaletteState(), nil
	}
	if err != nil {
		return PaletteState{}, err
	}
	if state, ok := decodePaletteState([]byte(raw)); ok {
		return state, nil
	}
	return defaultPaletteState(), nil
}

func decodePaletteState(raw []byte) (PaletteState, bool) {
	var state PaletteState
	if err := json.Unmarshal(raw, &state); err != nil || !paletteStateValid(state) {
		return PaletteState{}, false
	}
	return state, true
}

func paletteStateValid(state PaletteState) bool {
	if state.Revision < 0 || state.Packs == nil || len(state.Packs) > maxPalettePacks {
		return false
	}
	seen := make(map[string]bool, len(state.Packs))
	for _, pack := range state.Packs {
		if validatePalette(pack) != nil || seen[pack.ID] {
			return false
		}
		seen[pack.ID] = true
	}
	return state.Active == "" || seen[state.Active]
}

func clonePaletteState(in PaletteState) PaletteState {
	out := PaletteState{Revision: in.Revision, Active: in.Active, Packs: make([]Palette, len(in.Packs))}
	copy(out.Packs, in.Packs)
	return out
}

// updatePalettes performs a single-transaction compare-and-swap on revision.
func (s *Store) updatePalettes(ctx context.Context, expectedRevision int64, apply func(*PaletteState) error) (PaletteState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PaletteState{}, err
	}
	defer tx.Rollback()

	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='palettes'`).Scan(&raw)
	var current PaletteState
	switch {
	case errors.Is(err, sql.ErrNoRows):
		current = defaultPaletteState()
	case err != nil:
		return PaletteState{}, err
	default:
		if state, ok := decodePaletteState([]byte(raw)); ok {
			current = state
		} else {
			current = defaultPaletteState()
		}
	}
	if current.Revision != expectedRevision {
		return PaletteState{}, ErrPaletteRevisionConflict
	}
	next := clonePaletteState(current)
	if err := apply(&next); err != nil {
		return PaletteState{}, err
	}
	next.Revision = current.Revision + 1
	if !paletteStateValid(next) {
		return PaletteState{}, fmt.Errorf("%w: state", ErrInvalidPalette)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return PaletteState{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('palettes',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(encoded)); err != nil {
		return PaletteState{}, err
	}
	if err := tx.Commit(); err != nil {
		return PaletteState{}, err
	}
	return next, nil
}

func (s *Store) InstallPalette(ctx context.Context, expectedRevision int64, pack Palette) (PaletteState, error) {
	if err := validatePalette(pack); err != nil {
		return PaletteState{}, err
	}
	return s.updatePalettes(ctx, expectedRevision, func(state *PaletteState) error {
		for _, existing := range state.Packs {
			if existing.ID == pack.ID {
				return ErrPaletteExists
			}
		}
		if len(state.Packs) >= maxPalettePacks {
			return ErrPaletteLimit
		}
		state.Packs = append(state.Packs, pack)
		return nil
	})
}

func (s *Store) SelectPalette(ctx context.Context, expectedRevision int64, id string) (PaletteState, error) {
	return s.updatePalettes(ctx, expectedRevision, func(state *PaletteState) error {
		if id == "" {
			state.Active = ""
			return nil
		}
		for _, pack := range state.Packs {
			if pack.ID == id {
				state.Active = id
				return nil
			}
		}
		return ErrPaletteNotFound
	})
}

func (s *Store) RemovePalette(ctx context.Context, expectedRevision int64, id string) (PaletteState, error) {
	if id == "" {
		return PaletteState{}, ErrPaletteNotFound
	}
	return s.updatePalettes(ctx, expectedRevision, func(state *PaletteState) error {
		index := -1
		for i, pack := range state.Packs {
			if pack.ID == id {
				index = i
				break
			}
		}
		if index < 0 {
			return ErrPaletteNotFound
		}
		state.Packs = append(state.Packs[:index], state.Packs[index+1:]...)
		if state.Active == id {
			state.Active = ""
		}
		return nil
	})
}
