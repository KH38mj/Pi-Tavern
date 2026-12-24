package world

import "errors"

// Source is one world-state record supplied by a trusted host adapter.
// Every record must carry an explicit Scope: an invalid or missing Audience
// grants no visibility and can never be widened by descendants. Parents is
// optional, unordered and may be arbitrarily deep; each entry names another
// record whose effective audience also constrains this record.
type Source struct {
	ID      string
	Scope   Audience
	Parents []string
}

var (
	ErrEmptySourceID         = errors.New("world: source id is empty")
	ErrDuplicateSourceID     = errors.New("world: duplicate source id")
	ErrMissingSourceParent   = errors.New("world: missing source parent")
	ErrDuplicateSourceParent = errors.New("world: duplicate source parent")
	ErrSourceCycle           = errors.New("world: source parent cycle")
)

// SourceScopes resolves the effective audience of every source. A record's
// effective audience is the CommonAudience of its own Scope and the effective
// audiences of all its parents, so descendants only narrow visibility along
// every path (diamonds included). Invalid or missing scopes resolve to the
// zero audience without affecting unrelated records. Empty IDs, duplicate
// IDs, duplicate parent references, missing parent references and cycles
// reject the whole input. The walk is non-recursive, never mutates or aliases
// inputs, and errors are fixed categories that never echo input values.
func SourceScopes(roots []Source) (map[string]Audience, error) {
	if len(roots) == 0 {
		return map[string]Audience{}, nil
	}
	index := make(map[string]int, len(roots))
	for i := range roots {
		id := roots[i].ID
		if id == "" {
			return nil, ErrEmptySourceID
		}
		if _, dup := index[id]; dup {
			return nil, ErrDuplicateSourceID
		}
		index[id] = i
	}
	indegree := make([]int, len(roots))
	children := make(map[string][]string, len(roots))
	for i := range roots {
		seen := make(map[string]struct{}, len(roots[i].Parents))
		for _, parent := range roots[i].Parents {
			if _, dup := seen[parent]; dup {
				return nil, ErrDuplicateSourceParent
			}
			seen[parent] = struct{}{}
			if _, ok := index[parent]; !ok || parent == "" {
				return nil, ErrMissingSourceParent
			}
			indegree[i]++
			children[parent] = append(children[parent], roots[i].ID)
		}
	}

	order := make([]int, 0, len(roots))
	queue := make([]string, 0, len(roots))
	for i := range roots {
		if indegree[i] == 0 {
			queue = append(queue, roots[i].ID)
		}
	}
	for head := 0; head < len(queue); head++ {
		id := queue[head]
		order = append(order, index[id])
		for _, child := range children[id] {
			indegree[index[child]]--
			if indegree[index[child]] == 0 {
				queue = append(queue, child)
			}
		}
	}
	if len(order) != len(roots) {
		return nil, ErrSourceCycle
	}

	effective := make(map[string]Audience, len(roots))
	for _, i := range order {
		src := &roots[i]
		if len(src.Parents) == 0 {
			effective[src.ID] = cloneAudience(src.Scope)
			continue
		}
		scopes := make([]Audience, 0, len(src.Parents)+1)
		scopes = append(scopes, src.Scope)
		for _, parent := range src.Parents {
			scopes = append(scopes, effective[parent])
		}
		effective[src.ID] = CommonAudience(scopes)
	}
	return effective, nil
}

func cloneAudience(a Audience) Audience {
	if !a.Valid() {
		return Audience{}
	}
	if a.Public {
		return Audience{Public: true}
	}
	readers := make([]string, len(a.Readers))
	copy(readers, a.Readers)
	return Audience{Readers: readers}
}
