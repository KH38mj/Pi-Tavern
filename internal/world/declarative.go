package world

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// DeclarativeManifestVersion is the only supported W5 sidecar manifest schema version.
	DeclarativeManifestVersion = 1
	// MaxDeclarativeManifestBytes bounds untrusted sidecar manifest input size.
	MaxDeclarativeManifestBytes = 64 << 10 // 64 KiB
	// MaxDeclarativeRules caps the number of declarative W5 rules per card.
	MaxDeclarativeRules = 64
	// MaxDeclarativeMirrors caps the number of stat_data read-only mirrors per card.
	MaxDeclarativeMirrors = 64

	PrimitiveClock     = "clock"
	PrimitiveItem      = "item"
	PrimitiveTask      = "task"
	PrimitiveLetter    = "letter"
	PrimitiveKnowledge = "knowledge"
)

var (
	ErrManifestInvalid = errors.New("world: invalid declarative manifest")
	ErrManifestTooBig  = errors.New("world: declarative manifest exceeds size limit")

	manifestIDRe     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	manifestSubjRe   = regexp.MustCompile(`^[\p{Han}a-zA-Z0-9_-]{1,64}$`)
	statPathSegRe    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	cardIDSafeRe     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	forbiddenPathSeg = map[string]bool{
		"__proto__":   true,
		"prototype":   true,
		"constructor": true,
	}
)

// FieldError describes a deterministic field-level validation failure.
type FieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DeclarativeRule declares one host-validated W5 fixed primitive without arbitrary scripting.
type DeclarativeRule struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"` // clock | item | task | letter | knowledge
	Subject       string `json:"subject,omitempty"`
	InitialAmount int64  `json:"initialAmount,omitempty"`
	DelayMinutes  int64  `json:"delayMinutes,omitempty"`
	Description   string `json:"description,omitempty"`
}

// StatDataMirror binds one stat_data.* path to a read-only projection of a W5 world primitive.
// Any path listed here is exclusively owned by the world ledger (single-writer invariant).
type StatDataMirror struct {
	StatPath  string `json:"statPath"`  // e.g. "stat_data.clock.minute", "stat_data.items.coins"
	Primitive string `json:"primitive"` // clock | item | task | letter | knowledge
	Subject   string `json:"subject,omitempty"`
	Field     string `json:"field"` // minute | count | status | dueAt | known
}

// DeclarativeManifest is the per-card sidecar rule manifest stored under managed app data
// (<dataDir>/cards/<cardId>/world_rules.json), keeping original card files immutable.
type DeclarativeManifest struct {
	Version int               `json:"version"`
	CardID  string            `json:"cardId,omitempty"`
	Rules   []DeclarativeRule `json:"rules,omitempty"`
	Mirrors []StatDataMirror  `json:"mirrors,omitempty"`
}

func validPrimitiveKind(k string) bool {
	switch k {
	case PrimitiveClock, PrimitiveItem, PrimitiveTask, PrimitiveLetter, PrimitiveKnowledge:
		return true
	default:
		return false
	}
}

func validMirrorField(primitive, field string) bool {
	switch primitive {
	case PrimitiveClock:
		return field == "minute"
	case PrimitiveItem:
		return field == "count"
	case PrimitiveTask, PrimitiveLetter:
		return field == "status" || field == "dueAt"
	case PrimitiveKnowledge:
		return field == "known"
	default:
		return false
	}
}

func validateStatPath(p string) ([]string, string) {
	if !strings.HasPrefix(p, "stat_data.") {
		return nil, "statPath must start with 'stat_data.'"
	}
	segs := strings.Split(p, ".")
	if len(segs) < 2 || len(segs) > 8 {
		return nil, "statPath must have between 2 and 8 dot-separated segments"
	}
	for _, seg := range segs[1:] {
		if forbiddenPathSeg[seg] {
			return nil, fmt.Sprintf("forbidden path segment %q", seg)
		}
		if !statPathSegRe.MatchString(seg) {
			return nil, fmt.Sprintf("invalid path segment %q", seg)
		}
	}
	return segs, ""
}

func statDataPathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
}

// ParseDeclarativeManifest strictly validates an untrusted W5 sidecar manifest JSON payload.
// It rejects unknown fields, oversized payloads, dynamic scripts, invalid primitives, and
// overlapping stat_data ownership paths with structured field-level errors.
func ParseDeclarativeManifest(raw []byte) (*DeclarativeManifest, []FieldError, error) {
	if len(raw) == 0 {
		errs := []FieldError{{Field: "$", Code: "empty", Message: "manifest payload is empty"}}
		return nil, errs, ErrManifestInvalid
	}
	if len(raw) > MaxDeclarativeManifestBytes {
		errs := []FieldError{{Field: "$", Code: "too_large", Message: fmt.Sprintf("manifest exceeds %d bytes limit", MaxDeclarativeManifestBytes)}}
		return nil, errs, ErrManifestTooBig
	}

	var m DeclarativeManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		errs := []FieldError{{Field: "$", Code: "invalid_json", Message: err.Error()}}
		return nil, errs, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		errs := []FieldError{{Field: "$", Code: "trailing_data", Message: "unexpected trailing tokens after JSON object"}}
		return nil, errs, ErrManifestInvalid
	}

	var fieldErrs []FieldError
	addErr := func(field, code, msg string) {
		fieldErrs = append(fieldErrs, FieldError{Field: field, Code: code, Message: msg})
	}

	if m.Version != DeclarativeManifestVersion {
		addErr("version", "unsupported_version", fmt.Sprintf("version must be %d", DeclarativeManifestVersion))
	}
	if m.CardID != "" && !cardIDSafeRe.MatchString(m.CardID) {
		addErr("cardId", "invalid_id", "cardId contains disallowed characters")
	}
	if len(m.Rules) > MaxDeclarativeRules {
		addErr("rules", "too_many_rules", fmt.Sprintf("at most %d rules allowed", MaxDeclarativeRules))
	}
	if len(m.Mirrors) > MaxDeclarativeMirrors {
		addErr("mirrors", "too_many_mirrors", fmt.Sprintf("at most %d mirrors allowed", MaxDeclarativeMirrors))
	}

	seenRuleIDs := make(map[string]bool, len(m.Rules))
	for i, r := range m.Rules {
		prefix := fmt.Sprintf("rules[%d]", i)
		if !manifestIDRe.MatchString(r.ID) {
			addErr(prefix+".id", "invalid_id", "rule id must match [a-zA-Z0-9_-]{1,64}")
		} else if seenRuleIDs[r.ID] {
			addErr(prefix+".id", "duplicate_id", fmt.Sprintf("duplicate rule id %q", r.ID))
		} else {
			seenRuleIDs[r.ID] = true
		}
		if !validPrimitiveKind(r.Kind) {
			addErr(prefix+".kind", "invalid_primitive", "kind must be one of clock, item, task, letter, knowledge")
			continue
		}
		if r.Kind == PrimitiveClock {
			if r.Subject != "" {
				addErr(prefix+".subject", "unexpected_subject", "clock rule must not specify subject")
			}
			if r.InitialAmount < 0 || r.InitialAmount > MaxAdvanceMinutes {
				addErr(prefix+".initialAmount", "out_of_range", "clock initialAmount out of range")
			}
		} else {
			if !manifestSubjRe.MatchString(r.Subject) {
				addErr(prefix+".subject", "invalid_subject", "subject is required and must be a valid identifier")
			}
		}
		if r.Kind == PrimitiveItem && (r.InitialAmount < -1000000 || r.InitialAmount > 1000000) {
			addErr(prefix+".initialAmount", "out_of_range", "item initialAmount must be between -1000000 and 1000000")
		}
		if (r.Kind == PrimitiveTask || r.Kind == PrimitiveLetter) && (r.DelayMinutes < 0 || r.DelayMinutes > MaxAdvanceMinutes) {
			addErr(prefix+".delayMinutes", "out_of_range", fmt.Sprintf("delayMinutes must be between 0 and %d", MaxAdvanceMinutes))
		}
		if len(r.Description) > 256 {
			addErr(prefix+".description", "too_long", "description exceeds 256 bytes")
		}
	}

	owned := make([]string, 0, len(m.Mirrors))
	for i, mir := range m.Mirrors {
		prefix := fmt.Sprintf("mirrors[%d]", i)
		if _, msg := validateStatPath(mir.StatPath); msg != "" {
			addErr(prefix+".statPath", "invalid_path", msg)
		} else {
			for _, prev := range owned {
				if statDataPathsOverlap(prev, mir.StatPath) {
					addErr(prefix+".statPath", "overlapping_ownership", fmt.Sprintf("statPath %q overlaps with %q", mir.StatPath, prev))
					break
				}
			}
			owned = append(owned, mir.StatPath)
		}
		if !validPrimitiveKind(mir.Primitive) {
			addErr(prefix+".primitive", "invalid_primitive", "primitive must be one of clock, item, task, letter, knowledge")
			continue
		}
		if !validMirrorField(mir.Primitive, mir.Field) {
			addErr(prefix+".field", "invalid_field", fmt.Sprintf("field %q is not valid for primitive %q", mir.Field, mir.Primitive))
		}
		if mir.Primitive == PrimitiveClock {
			if mir.Subject != "" {
				addErr(prefix+".subject", "unexpected_subject", "clock mirror must not specify subject")
			}
		} else if !manifestSubjRe.MatchString(mir.Subject) {
			addErr(prefix+".subject", "invalid_subject", "subject is required for non-clock mirror")
		}
	}

	if len(fieldErrs) > 0 {
		return nil, fieldErrs, ErrManifestInvalid
	}
	return &m, nil, nil
}

// SidecarManifestPath returns the managed sidecar rule path under <dataDir>/cards/<cardId>/world_rules.json.
func SidecarManifestPath(dataDir, cardID string) (string, error) {
	if strings.TrimSpace(dataDir) == "" || !cardIDSafeRe.MatchString(cardID) {
		return "", ErrManifestInvalid
	}
	return filepath.Join(dataDir, "cards", cardID, "world_rules.json"), nil
}

// LoadSidecarManifest loads and validates a card's sidecar manifest if present.
// Returns (nil, nil) when no sidecar manifest exists for the card.
func LoadSidecarManifest(dataDir, cardID string) (*DeclarativeManifest, error) {
	p, err := SidecarManifestPath(dataDir, cardID)
	if err != nil {
		return nil, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	m, _, err := ParseDeclarativeManifest(raw)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// SaveSidecarManifest validates raw JSON and writes it atomically to managed app data
// without ever touching the original card file.
func SaveSidecarManifest(dataDir, cardID string, raw []byte) (*DeclarativeManifest, []FieldError, error) {
	p, err := SidecarManifestPath(dataDir, cardID)
	if err != nil {
		return nil, []FieldError{{Field: "cardId", Code: "invalid_id", Message: "invalid cardId or dataDir"}}, ErrManifestInvalid
	}
	m, fieldErrs, err := ParseDeclarativeManifest(raw)
	if err != nil {
		return nil, fieldErrs, err
	}
	m.CardID = cardID
	normalized, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, nil, err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, normalized, 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return nil, nil, err
	}
	return m, nil, nil
}

// MergeDeclarativeManifest converts a validated DeclarativeManifest's stat_data mirrors
// into world.Spec bindings/ownedPaths and merges them with an optional base card world.Spec.
// The returned Spec is validated before returning so callers can pin it on session creation.
func MergeDeclarativeManifest(base *Spec, m *DeclarativeManifest) (*Spec, error) {
	if m == nil || len(m.Mirrors) == 0 {
		return base, nil
	}
	out := &Spec{Version: SpecVersion}
	if base != nil {
		if err := base.Validate(); err != nil {
			return nil, err
		}
		if len(base.Rules) > 0 {
			out.Rules = make(map[string]RuleSpec, len(base.Rules))
			for k, v := range base.Rules {
				out.Rules[k] = v
			}
		}
		if len(base.Bindings) > 0 {
			out.Bindings = append(out.Bindings, base.Bindings...)
		}
		if len(base.OwnedPaths) > 0 {
			out.OwnedPaths = append(out.OwnedPaths, base.OwnedPaths...)
		}
	}

	hasBinding := func(cand StatDataBinding) bool {
		for _, b := range out.Bindings {
			if b.Path == cand.Path && b.Source == cand.Source && b.Subject == cand.Subject {
				return true
			}
		}
		return false
	}
	hasOwned := func(p string) bool {
		for _, existing := range out.OwnedPaths {
			if existing == p {
				return true
			}
		}
		return false
	}

	for _, mir := range m.Mirrors {
		var binding *StatDataBinding
		switch mir.Primitive {
		case PrimitiveClock:
			if mir.Field == "minute" {
				binding = &StatDataBinding{Path: mir.StatPath, Source: "clock.minute"}
			}
		case PrimitiveItem:
			if mir.Field == "count" {
				binding = &StatDataBinding{Path: mir.StatPath, Source: "item", Subject: mir.Subject}
			}
		case PrimitiveTask, PrimitiveLetter:
			switch mir.Field {
			case "status":
				binding = &StatDataBinding{Path: mir.StatPath, Source: "job.status", Subject: mir.Subject}
			case "dueAt":
				binding = &StatDataBinding{Path: mir.StatPath, Source: "job.due_at", Subject: mir.Subject}
			}
		case PrimitiveKnowledge:
			if !hasOwned(mir.StatPath) {
				out.OwnedPaths = append(out.OwnedPaths, mir.StatPath)
			}
		default:
			return nil, fmt.Errorf("%w: unsupported sidecar mirror primitive %q", ErrInvalidSpec, mir.Primitive)
		}
		if binding != nil {
			if !hasBinding(*binding) {
				out.Bindings = append(out.Bindings, *binding)
			}
		} else if mir.Primitive != PrimitiveKnowledge {
			return nil, fmt.Errorf("%w: unsupported sidecar mirror field %q for primitive %q", ErrInvalidSpec, mir.Field, mir.Primitive)
		}
	}

	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

