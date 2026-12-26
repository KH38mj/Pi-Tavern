package world

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	SpecVersion          = 1
	DefaultDeliveryDelay = 48 * 60
	DefaultMaxItemDelta  = 1000000
	maxSpecBytes         = 64 * 1024
	maxBindings          = 128
	maxOwnedPaths        = 128
	maxPathDepth         = 16
	maxRuleEntries       = 16
)

var (
	ErrInvalidSpec    = errors.New("world: invalid declarative world spec")
	ErrWorldOwnedPath = errors.New("world: path is owned by world state")
)

// Spec is the validated, versioned declarative world configuration parsed from
// a character card's extensions.pi_tavern_world field. It contains pure data
// only and never executes code or grants host capabilities.
type Spec struct {
	Version    int                 `json:"version"`
	Rules      map[string]RuleSpec `json:"rules,omitempty"`
	Bindings   []StatDataBinding   `json:"bindings,omitempty"`
	OwnedPaths []string            `json:"ownedPaths,omitempty"`
}

// RuleSpec holds validated numeric parameters for one built-in v1 host rule.
type RuleSpec struct {
	DeliveryDelay  *int64 `json:"deliveryDelay,omitempty"`
	MaxDelta       *int64 `json:"maxDelta,omitempty"`
	MaxSettlements *int   `json:"maxSettlements,omitempty"`
	MaxDelay       *int64 `json:"maxDelay,omitempty"`
	MaxAbsDelta    *int64 `json:"maxAbsDelta,omitempty"`
}

// StatDataBinding maps a deterministic world projection field onto a read-only
// stat_data path. Every bound path is automatically world-owned.
type StatDataBinding struct {
	Path    string `json:"path"`
	Source  string `json:"source"`
	Subject string `json:"subject,omitempty"`
}

// RuleProfile is the host-owned, validated runtime rule profile evaluated by
// the deterministic world engine.
type RuleProfile struct {
	DeliveryDelay     int64
	MaxAdvanceMinutes int64
	MaxSettlements    int
	MaxTaskDelay      int64
	MaxItemDelta      int64
}

// DefaultRuleProfile returns the built-in v1 host rule profile.
func DefaultRuleProfile() RuleProfile {
	return RuleProfile{
		DeliveryDelay:     DefaultDeliveryDelay,
		MaxAdvanceMinutes: MaxAdvanceMinutes,
		MaxSettlements:    MaxSettlements,
		MaxTaskDelay:      MaxAdvanceMinutes,
		MaxItemDelta:      DefaultMaxItemDelta,
	}
}

// ProfileFromSpec binds a validated declarative Spec to a host-owned RuleProfile.
// A nil spec returns DefaultRuleProfile.
func ProfileFromSpec(spec *Spec) RuleProfile {
	p := DefaultRuleProfile()
	if spec == nil {
		return p
	}
	if r, ok := spec.Rules[LeaveLetter]; ok && r.DeliveryDelay != nil && *r.DeliveryDelay > 0 && *r.DeliveryDelay <= MaxAdvanceMinutes {
		p.DeliveryDelay = *r.DeliveryDelay
	}
	if r, ok := spec.Rules[AdvanceClock]; ok {
		if r.MaxDelta != nil && *r.MaxDelta > 0 && *r.MaxDelta <= MaxAdvanceMinutes {
			p.MaxAdvanceMinutes = *r.MaxDelta
		}
		if r.MaxSettlements != nil && *r.MaxSettlements > 0 && *r.MaxSettlements <= MaxSettlements {
			p.MaxSettlements = *r.MaxSettlements
		}
	}
	if r, ok := spec.Rules[ScheduleTask]; ok && r.MaxDelay != nil && *r.MaxDelay > 0 && *r.MaxDelay <= MaxAdvanceMinutes {
		p.MaxTaskDelay = *r.MaxDelay
	}
	if r, ok := spec.Rules[ChangeItem]; ok && r.MaxAbsDelta != nil && *r.MaxAbsDelta > 0 && *r.MaxAbsDelta <= DefaultMaxItemDelta {
		p.MaxItemDelta = *r.MaxAbsDelta
	}
	return p
}

var forbiddenSpecSubstrings = []string{
	"<script",
	"<%",
	"%>",
	"function(",
	"function (",
	"=>",
	"eval(",
	"new function",
	"import(",
	"require(",
}

func isForbiddenKey(k string) bool {
	switch k {
	case "__proto__", "constructor", "prototype":
		return true
	default:
		return false
	}
}

func containsExecutablePayload(s string) bool {
	low := strings.ToLower(s)
	for _, pat := range forbiddenSpecSubstrings {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

func walkRawJSONForSafety(v any, depth int) error {
	if depth > 24 {
		return fmt.Errorf("%w: nesting too deep", ErrInvalidSpec)
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if isForbiddenKey(k) {
				return fmt.Errorf("%w: forbidden key %q", ErrInvalidSpec, k)
			}
			if containsExecutablePayload(k) {
				return fmt.Errorf("%w: executable payload in key", ErrInvalidSpec)
			}
			if err := walkRawJSONForSafety(val, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, elem := range x {
			if err := walkRawJSONForSafety(elem, depth+1); err != nil {
				return err
			}
		}
	case string:
		if !utf8.ValidString(x) || containsExecutablePayload(x) {
			return fmt.Errorf("%w: executable or invalid string payload", ErrInvalidSpec)
		}
	}
	return nil
}

// ParseSpecJSON parses and strictly validates a declarative world spec from JSON.
func ParseSpecJSON(raw []byte) (*Spec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > maxSpecBytes {
		return nil, fmt.Errorf("%w: spec exceeds max size", ErrInvalidSpec)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: spec must be a JSON object", ErrInvalidSpec)
	}
	// First scan raw JSON for prototype pollution keys and executable payloads.
	var generic any
	if err := json.Unmarshal(trimmed, &generic); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSpec, err)
	}
	if err := walkRawJSONForSafety(generic, 0); err != nil {
		return nil, err
	}
	// Strict typed decode rejecting unknown fields and trailing garbage.
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var spec Spec
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSpec, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing JSON data", ErrInvalidSpec)
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

func validateStatDataPath(path string) ([]string, error) {
	if path == "" || len(path) > 256 || !utf8.ValidString(path) || strings.TrimSpace(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return nil, fmt.Errorf("%w: invalid stat_data path %q", ErrInvalidSpec, path)
	}
	if containsExecutablePayload(path) {
		return nil, fmt.Errorf("%w: executable payload in path %q", ErrInvalidSpec, path)
	}
	parts := strings.Split(path, ".")
	if len(parts) < 2 || len(parts) > maxPathDepth {
		return nil, fmt.Errorf("%w: stat_data path %q must have 2..%d segments", ErrInvalidSpec, path, maxPathDepth)
	}
	if parts[0] != "stat_data" {
		return nil, fmt.Errorf("%w: world-owned path %q must be under stat_data", ErrInvalidSpec, path)
	}
	for _, seg := range parts {
		if seg == "" || strings.TrimSpace(seg) != seg || isForbiddenKey(seg) {
			return nil, fmt.Errorf("%w: invalid segment %q in path %q", ErrInvalidSpec, seg, path)
		}
	}
	return parts, nil
}

func pathsOverlap(a, b []string) bool {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Validate checks every field of Spec against host bounds and v1 primitives.
func (s *Spec) Validate() error {
	if s == nil {
		return nil
	}
	if s.Version != SpecVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidSpec, s.Version)
	}
	if len(s.Rules) > maxRuleEntries {
		return fmt.Errorf("%w: too many rule entries", ErrInvalidSpec)
	}
	for ruleName, rs := range s.Rules {
		switch ruleName {
		case AdvanceClock:
			if rs.DeliveryDelay != nil || rs.MaxDelay != nil || rs.MaxAbsDelta != nil {
				return fmt.Errorf("%w: unexpected parameter for %s", ErrInvalidSpec, ruleName)
			}
			if rs.MaxDelta != nil && (*rs.MaxDelta <= 0 || *rs.MaxDelta > MaxAdvanceMinutes) {
				return fmt.Errorf("%w: %s maxDelta out of range", ErrInvalidSpec, ruleName)
			}
			if rs.MaxSettlements != nil && (*rs.MaxSettlements <= 0 || *rs.MaxSettlements > MaxSettlements) {
				return fmt.Errorf("%w: %s maxSettlements out of range", ErrInvalidSpec, ruleName)
			}
		case LeaveLetter:
			if rs.MaxDelta != nil || rs.MaxSettlements != nil || rs.MaxDelay != nil || rs.MaxAbsDelta != nil {
				return fmt.Errorf("%w: unexpected parameter for %s", ErrInvalidSpec, ruleName)
			}
			if rs.DeliveryDelay != nil && (*rs.DeliveryDelay <= 0 || *rs.DeliveryDelay > MaxAdvanceMinutes) {
				return fmt.Errorf("%w: %s deliveryDelay out of range", ErrInvalidSpec, ruleName)
			}
		case ScheduleTask:
			if rs.DeliveryDelay != nil || rs.MaxDelta != nil || rs.MaxSettlements != nil || rs.MaxAbsDelta != nil {
				return fmt.Errorf("%w: unexpected parameter for %s", ErrInvalidSpec, ruleName)
			}
			if rs.MaxDelay != nil && (*rs.MaxDelay <= 0 || *rs.MaxDelay > MaxAdvanceMinutes) {
				return fmt.Errorf("%w: %s maxDelay out of range", ErrInvalidSpec, ruleName)
			}
		case ChangeItem:
			if rs.DeliveryDelay != nil || rs.MaxDelta != nil || rs.MaxSettlements != nil || rs.MaxDelay != nil {
				return fmt.Errorf("%w: unexpected parameter for %s", ErrInvalidSpec, ruleName)
			}
			if rs.MaxAbsDelta != nil && (*rs.MaxAbsDelta <= 0 || *rs.MaxAbsDelta > DefaultMaxItemDelta) {
				return fmt.Errorf("%w: %s maxAbsDelta out of range", ErrInvalidSpec, ruleName)
			}
		case RecallLetter, CancelTask, UndoItem:
			if rs.DeliveryDelay != nil || rs.MaxDelta != nil || rs.MaxSettlements != nil || rs.MaxDelay != nil || rs.MaxAbsDelta != nil {
				return fmt.Errorf("%w: %s accepts no parameters", ErrInvalidSpec, ruleName)
			}
		default:
			return fmt.Errorf("%w: unknown rule %q", ErrInvalidSpec, ruleName)
		}
	}
	if len(s.Bindings) > maxBindings {
		return fmt.Errorf("%w: too many stat_data bindings", ErrInvalidSpec)
	}
	if len(s.OwnedPaths) > maxOwnedPaths {
		return fmt.Errorf("%w: too many ownedPaths", ErrInvalidSpec)
	}
	bindingSegs := make([][]string, 0, len(s.Bindings))
	for _, b := range s.Bindings {
		segs, err := validateStatDataPath(b.Path)
		if err != nil {
			return err
		}
		for _, prev := range bindingSegs {
			if pathsOverlap(prev, segs) {
				return fmt.Errorf("%w: overlapping binding path %q", ErrInvalidSpec, b.Path)
			}
		}
		bindingSegs = append(bindingSegs, segs)
		switch b.Source {
		case "clock.minute", "items", "jobs":
			if b.Subject != "" {
				return fmt.Errorf("%w: source %q must not specify subject", ErrInvalidSpec, b.Source)
			}
		case "item", "job.status", "job.due_at":
			if !validKey(b.Subject) || containsExecutablePayload(b.Subject) {
				return fmt.Errorf("%w: source %q requires valid subject", ErrInvalidSpec, b.Source)
			}
		default:
			return fmt.Errorf("%w: unknown binding source %q", ErrInvalidSpec, b.Source)
		}
	}
	for _, p := range s.OwnedPaths {
		if _, err := validateStatDataPath(p); err != nil {
			return err
		}
	}
	return nil
}

// EffectiveOwnedPaths returns the deduplicated, sorted list of all stat_data
// paths owned by world state (explicit OwnedPaths plus all Binding paths).
func (s *Spec) EffectiveOwnedPaths() []string {
	if s == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(s.Bindings)+len(s.OwnedPaths))
	for _, b := range s.Bindings {
		seen[b.Path] = struct{}{}
	}
	for _, p := range s.OwnedPaths {
		seen[p] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (s *Spec) ownedSegments() [][]string {
	paths := s.EffectiveOwnedPaths()
	if len(paths) == 0 {
		return nil
	}
	out := make([][]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, strings.Split(p, "."))
	}
	return out
}

// CheckPatchOwnership rejects any patch object that touches (sets, deletes, or
// replaces an ancestor/descendant of) a world-owned stat_data path.
func CheckPatchOwnership(spec *Spec, patch map[string]any) error {
	owned := spec.ownedSegments()
	if len(owned) == 0 || len(patch) == 0 {
		return nil
	}
	return checkMapTouchesOwned(patch, nil, owned)
}

func checkMapTouchesOwned(m map[string]any, prefix []string, owned [][]string) error {
	for k, v := range m {
		curr := append(append([]string(nil), prefix...), k)
		for _, target := range owned {
			if len(curr) == len(target) && pathsOverlap(curr, target) {
				return fmt.Errorf("%w: %s", ErrWorldOwnedPath, strings.Join(target, "."))
			}
			// Setting a descendant of an owned path (e.g. owned stat_data.items, patch sets stat_data.items.sword)
			if len(curr) > len(target) && pathsOverlap(curr, target) {
				return fmt.Errorf("%w: %s", ErrWorldOwnedPath, strings.Join(target, "."))
			}
			// Setting an ancestor to a non-map (e.g. null/scalar/array) wipes out the owned path!
			if len(curr) < len(target) && pathsOverlap(curr, target) {
				sub, ok := v.(map[string]any)
				if !ok {
					return fmt.Errorf("%w: %s", ErrWorldOwnedPath, strings.Join(target, "."))
				}
				if err := checkMapTouchesOwned(sub, curr, owned); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CheckMessageWriteOwnership rejects any message_state payload (message.initialize
// or message.replace) that contains a world-owned stat_data path.
func CheckMessageWriteOwnership(spec *Spec, payloadJSON []byte) error {
	owned := spec.ownedSegments()
	if len(owned) == 0 || len(bytes.TrimSpace(payloadJSON)) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(payloadJSON, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	return checkMapTouchesOwned(obj, nil, owned)
}

func lookupPath(obj map[string]any, segs []string) (any, bool) {
	var cur any = obj
	for _, seg := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func jsonValuesEqual(a, b any) bool {
	ba, ea := json.Marshal(a)
	bb, eb := json.Marshal(b)
	return ea == nil && eb == nil && bytes.Equal(ba, bb)
}

// CheckVarsMutation rejects any full-object variable update (such as
// UpdateSessionVars or CommitTurnTransaction) that creates, alters, or deletes
// any world-owned stat_data path relative to beforeJSON.
func CheckVarsMutation(spec *Spec, beforeJSON, afterJSON string) error {
	owned := spec.ownedSegments()
	if len(owned) == 0 {
		return nil
	}
	var before, after map[string]any
	if strings.TrimSpace(beforeJSON) != "" {
		_ = json.Unmarshal([]byte(beforeJSON), &before)
	}
	if strings.TrimSpace(afterJSON) != "" {
		_ = json.Unmarshal([]byte(afterJSON), &after)
	}
	for _, segs := range owned {
		bv, bok := lookupPath(before, segs)
		av, aok := lookupPath(after, segs)
		if !bok && !aok {
			continue
		}
		if bok != aok || !jsonValuesEqual(bv, av) {
			return fmt.Errorf("%w: %s", ErrWorldOwnedPath, strings.Join(segs, "."))
		}
	}
	return nil
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneAny(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneAny(val)
		}
		return out
	default:
		return v
	}
}

func setNestedPath(root map[string]any, segs []string, val any) {
	cur := root
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[seg] = next
		}
		cur = next
	}
	cur[segs[len(segs)-1]] = val
}

func bindingValue(b StatDataBinding, proj Projection) any {
	switch b.Source {
	case "clock.minute":
		return proj.Minute
	case "item":
		return proj.Items[b.Subject]
	case "items":
		cp := make(map[string]int64, len(proj.Items))
		maps.Copy(cp, proj.Items)
		return cp
	case "job.status":
		return proj.Jobs[b.Subject].Status
	case "job.due_at":
		return proj.Jobs[b.Subject].DueAt
	case "jobs":
		out := make(map[string]any, len(proj.Jobs))
		for id, j := range proj.Jobs {
			out[id] = map[string]any{
				"status": j.Status,
				"dueAt":  j.DueAt,
			}
		}
		return out
	default:
		return nil
	}
}

// ProjectStatDataMap returns a read-only deep copy of base with all declarative
// world bindings projected from proj. Base is never mutated.
func ProjectStatDataMap(spec *Spec, proj Projection, base map[string]any) map[string]any {
	var out map[string]any
	if base != nil {
		out = cloneAny(base).(map[string]any)
	} else {
		out = make(map[string]any)
	}
	if spec == nil || len(spec.Bindings) == 0 {
		return out
	}
	for _, b := range spec.Bindings {
		segs := strings.Split(b.Path, ".")
		if len(segs) < 2 {
			continue
		}
		setNestedPath(out, segs, bindingValue(b, proj))
	}
	return out
}

// ProjectStatData overlays deterministic world projection fields onto baseVarsJSON
// at read time without mutating persisted variable storage.
func ProjectStatData(spec *Spec, proj Projection, baseVarsJSON string) string {
	if spec == nil || len(spec.Bindings) == 0 {
		if strings.TrimSpace(baseVarsJSON) == "" {
			return "{}"
		}
		return baseVarsJSON
	}
	var base map[string]any
	if strings.TrimSpace(baseVarsJSON) != "" {
		_ = json.Unmarshal([]byte(baseVarsJSON), &base)
	}
	projected := ProjectStatDataMap(spec, proj, base)
	raw, err := json.Marshal(projected)
	if err != nil {
		if strings.TrimSpace(baseVarsJSON) == "" {
			return "{}"
		}
		return baseVarsJSON
	}
	return string(raw)
}

// CloneVarsMap returns a deep copy of a decoded variables map.
func CloneVarsMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return cloneAny(m).(map[string]any)
}

func deleteNestedPath(root map[string]any, segs []string) {
	if len(segs) == 0 {
		return
	}
	parents := make([]map[string]any, 0, len(segs)-1)
	cur := root
	for i := 0; i < len(segs)-1; i++ {
		next, ok := cur[segs[i]].(map[string]any)
		if !ok {
			return
		}
		parents = append(parents, cur)
		cur = next
	}
	delete(cur, segs[len(segs)-1])
	for i := len(parents) - 1; i >= 0; i-- {
		child, ok := parents[i][segs[i]].(map[string]any)
		if ok && len(child) == 0 {
			delete(parents[i], segs[i])
			continue
		}
		break
	}
}

func pathTouchesOwned(path []string, owned [][]string) bool {
	for _, target := range owned {
		if pathsOverlap(path, target) {
			return true
		}
	}
	return false
}

// PersistableVarsAfterChange applies only the variable changes made by prompt
// or script evaluation (before -> after) onto persistedJSON, skipping every
// path that touches a world-owned stat_data path. Read-time projected world
// fields present in both before and after are never persisted.
func PersistableVarsAfterChange(spec *Spec, persistedJSON string, before, after map[string]any) string {
	var persisted map[string]any
	if strings.TrimSpace(persistedJSON) != "" {
		_ = json.Unmarshal([]byte(persistedJSON), &persisted)
	}
	if persisted == nil {
		persisted = make(map[string]any)
	}
	owned := spec.ownedSegments()
	changed := false
	mergeNonOwnedVarsDiff(persisted, before, after, nil, owned, &changed)
	if !changed {
		if strings.TrimSpace(persistedJSON) == "" {
			return "{}"
		}
		return persistedJSON
	}
	raw, err := json.Marshal(persisted)
	if err != nil {
		if strings.TrimSpace(persistedJSON) == "" {
			return "{}"
		}
		return persistedJSON
	}
	return string(raw)
}

func mergeNonOwnedVarsDiff(result, before, after map[string]any, prefix []string, owned [][]string, changed *bool) {
	for k, av := range after {
		path := append(append([]string(nil), prefix...), k)
		bv, existed := before[k]
		if !existed {
			if pathTouchesOwned(path, owned) {
				continue
			}
			setNestedPath(result, path, cloneAny(av))
			*changed = true
			continue
		}
		bm, bok := bv.(map[string]any)
		am, aok := av.(map[string]any)
		if bok && aok {
			mergeNonOwnedVarsDiff(result, bm, am, path, owned, changed)
			continue
		}
		if !jsonValuesEqual(bv, av) {
			if pathTouchesOwned(path, owned) {
				continue
			}
			setNestedPath(result, path, cloneAny(av))
			*changed = true
		}
	}
	for k := range before {
		if _, ok := after[k]; ok {
			continue
		}
		path := append(append([]string(nil), prefix...), k)
		if pathTouchesOwned(path, owned) {
			continue
		}
		deleteNestedPath(result, path)
		*changed = true
	}
}

// StripOwnedPathsJSON removes every world-owned stat_data path from a full
// variables object before it is persisted for the first time.
func StripOwnedPathsJSON(spec *Spec, rawVarsJSON string) string {
	if spec == nil || len(spec.EffectiveOwnedPaths()) == 0 || strings.TrimSpace(rawVarsJSON) == "" {
		return rawVarsJSON
	}
	var obj map[string]any
	if json.Unmarshal([]byte(rawVarsJSON), &obj) != nil || obj == nil {
		return rawVarsJSON
	}
	for _, segs := range spec.ownedSegments() {
		deleteNestedPath(obj, segs)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return rawVarsJSON
	}
	return string(out)
}
