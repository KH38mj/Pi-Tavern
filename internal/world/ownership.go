package world

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// ErrWorldOwnedField is returned when update_vars or a legacy card script attempts
// to mutate a stat_data path exclusively owned by W5 declarative world rules.
var ErrWorldOwnedField = errors.New("world: stat_data path is owned by declarative world rules")

// OwnedStatPaths returns a sorted list of all stat_data.* paths owned by this manifest.
func (m *DeclarativeManifest) OwnedStatPaths() []string {
	if m == nil || len(m.Mirrors) == 0 {
		return nil
	}
	out := make([]string, 0, len(m.Mirrors))
	for _, mir := range m.Mirrors {
		out = append(out, mir.StatPath)
	}
	sort.Strings(out)
	return out
}

// CheckStatDataPatch enforces single-writer ownership on an update_vars patch object.
// If any key or nested path in patch touches, deletes, or overwrites a world-owned
// stat_data path (or replaces an ancestor object with a non-map / nil), it returns
// the offending path and ErrWorldOwnedField.
func (m *DeclarativeManifest) CheckStatDataPatch(patch map[string]any) (string, error) {
	if m == nil || len(m.Mirrors) == 0 || len(patch) == 0 {
		return "", nil
	}
	for _, mir := range m.Mirrors {
		segs := strings.Split(mir.StatPath, ".")
		if patchTouchesPath(patch, segs) {
			return mir.StatPath, fmt.Errorf("%w: %s", ErrWorldOwnedField, mir.StatPath)
		}
	}
	return "", nil
}

func patchTouchesPath(node map[string]any, segs []string) bool {
	if len(segs) == 0 {
		return true
	}
	val, exists := node[segs[0]]
	if !exists {
		return false
	}
	// If we reached the owned leaf, any presence (set, update, or null delete) is a mutation attempt.
	if len(segs) == 1 {
		return true
	}
	// If an ancestor is set to nil or a non-map value, it would clobber the owned descendant.
	sub, ok := val.(map[string]any)
	if !ok {
		return true
	}
	return patchTouchesPath(sub, segs[1:])
}

// CheckStatDataReplacement enforces single-writer ownership on full-object replacements
// from legacy scripts (e.g. message.initialize / message.replace).
// It rejects any attempt to set or mutate a world-owned path away from the read-only
// world projection (or any presence of a world-owned path when expectedMirror is nil).
func (m *DeclarativeManifest) CheckStatDataReplacement(candidate map[string]any, expectedMirror map[string]any) (string, error) {
	if m == nil || len(m.Mirrors) == 0 || len(candidate) == 0 {
		return "", nil
	}
	for _, mir := range m.Mirrors {
		segs := strings.Split(mir.StatPath, ".")
		gotVal, hasGot := lookupNestedValue(candidate, segs)
		if !hasGot {
			continue
		}
		if expectedMirror == nil {
			return mir.StatPath, fmt.Errorf("%w: %s", ErrWorldOwnedField, mir.StatPath)
		}
		wantVal, hasWant := lookupNestedValue(expectedMirror, segs)
		if !hasWant || !valuesEqualJSONLike(gotVal, wantVal) {
			return mir.StatPath, fmt.Errorf("%w: %s", ErrWorldOwnedField, mir.StatPath)
		}
	}
	return "", nil
}

func lookupNestedValue(root map[string]any, segs []string) (any, bool) {
	var cur any = root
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

func valuesEqualJSONLike(a, b any) bool {
	if af, ok := toFloat64(a); ok {
		if bf, ok := toFloat64(b); ok {
			return af == bf
		}
	}
	return reflect.DeepEqual(a, b)
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

// ProjectStatDataMirror returns a shallow-cloned copy of vars with read-only world
// projections overlaid onto every mirrored stat_data.* path.
// The projection is strictly derived from committed world state and never acts as
// a second write source.
func (m *DeclarativeManifest) ProjectStatDataMirror(proj Projection, knowledgeKnown map[string]bool, vars map[string]any) map[string]any {
	out := cloneMapDeep(vars)
	if out == nil {
		out = make(map[string]any)
	}
	if m == nil || len(m.Mirrors) == 0 {
		return out
	}
	for _, mir := range m.Mirrors {
		val := resolveMirrorValue(mir, proj, knowledgeKnown)
		setNestedValue(out, strings.Split(mir.StatPath, "."), val)
	}
	return out
}

func resolveMirrorValue(mir StatDataMirror, proj Projection, knowledgeKnown map[string]bool) any {
	switch mir.Primitive {
	case PrimitiveClock:
		return proj.Minute
	case PrimitiveItem:
		if proj.Items == nil {
			return int64(0)
		}
		return proj.Items[mir.Subject]
	case PrimitiveTask, PrimitiveLetter:
		if proj.Jobs != nil {
			if job, ok := proj.Jobs[mir.Subject]; ok {
				if mir.Field == "dueAt" {
					return job.DueAt
				}
				return job.Status
			}
		}
		if mir.Field == "dueAt" {
			return int64(0)
		}
		return "none"
	case PrimitiveKnowledge:
		if knowledgeKnown != nil {
			return knowledgeKnown[mir.Subject]
		}
		return false
	default:
		return nil
	}
}

func setNestedValue(root map[string]any, segs []string, val any) {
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

func cloneMapDeep(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			dst[k] = cloneMapDeep(sub)
		} else {
			dst[k] = v
		}
	}
	return dst
}
