// Package world holds pure world-state rules shared by trusted host adapters.
package world

import "errors"

// Edge is one world event ancestry link as supplied by callers.
// Parent is the event id this edge extends ("" for a root event).
// CompensationOf optionally names the strict ancestor it compensates.
// Causes optionally name strict ancestors that caused this edge.
type Edge struct {
	SessionID      string
	ID             string
	Parent         string
	CompensationOf string
	Causes         []string
}

var (
	ErrCrossSession            = errors.New("world: edge from another session")
	ErrEmptyEventID            = errors.New("world: empty event id")
	ErrDuplicateEventID        = errors.New("world: duplicate event id")
	ErrMissingHead             = errors.New("world: missing head event")
	ErrBrokenChain             = errors.New("world: broken parent chain")
	ErrCycle                   = errors.New("world: parent cycle")
	ErrEmptyCause              = errors.New("world: empty cause id")
	ErrDuplicateCause          = errors.New("world: duplicate cause id")
	ErrCauseNotAncestor        = errors.New("world: cause is not a strict ancestor on the chain")
	ErrCompensationNotAncestor = errors.New("world: compensation target is not a strict ancestor on the chain")
	ErrDuplicateCompensation   = errors.New("world: duplicate compensation target")
)

// Ancestors walks from head back to its root through Parent links and returns
// the edges indices in root-to-head order as a fresh slice. It is pure,
// non-recursive and linear in the input size; edges is never mutated.
// Every edge in the slice must belong to session and carry a non-empty,
// globally unique ID, otherwise the whole input is rejected. An empty head
// yields an empty result after those input checks. Parent links of the
// selected chain must reach a root without missing events or cycles.
// Only edges on the selected chain are checked for Causes and CompensationOf:
// causes must be non-empty unique IDs naming strict ancestors on that chain,
// and CompensationOf must name a strict ancestor compensated at most once on
// that chain. Errors are fixed categories and never echo input values.
func Ancestors(session, head string, edges []Edge) ([]int, error) {
	byID := make(map[string]int, len(edges))
	for i := range edges {
		e := &edges[i]
		if e.SessionID != session {
			return nil, ErrCrossSession
		}
		if e.ID == "" {
			return nil, ErrEmptyEventID
		}
		if _, ok := byID[e.ID]; ok {
			return nil, ErrDuplicateEventID
		}
		byID[e.ID] = i
	}
	if head == "" {
		return []int{}, nil
	}
	idx, ok := byID[head]
	if !ok {
		return nil, ErrMissingHead
	}
	chain := make([]int, 0, 8)
	visited := make(map[int]struct{}, 8)
	for {
		if _, seen := visited[idx]; seen {
			return nil, ErrCycle
		}
		visited[idx] = struct{}{}
		chain = append(chain, idx)
		parent := edges[idx].Parent
		if parent == "" {
			break
		}
		next, ok := byID[parent]
		if !ok {
			return nil, ErrBrokenChain
		}
		idx = next
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	if err := validateChain(edges, chain); err != nil {
		return nil, err
	}
	return chain, nil
}

// validateChain checks Causes and CompensationOf on the root-to-head chain.
// ancestors grows only after an edge's own fields are checked, so referenced
// IDs are always strict ancestors and self or future references fail.
func validateChain(edges []Edge, chain []int) error {
	ancestors := make(map[string]struct{}, len(chain))
	compensated := make(map[string]struct{})
	for _, idx := range chain {
		e := &edges[idx]
		if len(e.Causes) > 0 {
			seen := make(map[string]struct{}, len(e.Causes))
			for _, cause := range e.Causes {
				if cause == "" {
					return ErrEmptyCause
				}
				if _, dup := seen[cause]; dup {
					return ErrDuplicateCause
				}
				seen[cause] = struct{}{}
				if _, ok := ancestors[cause]; !ok {
					return ErrCauseNotAncestor
				}
			}
		}
		if target := e.CompensationOf; target != "" {
			if _, ok := ancestors[target]; !ok {
				return ErrCompensationNotAncestor
			}
			if _, dup := compensated[target]; dup {
				return ErrDuplicateCompensation
			}
			compensated[target] = struct{}{}
		}
		ancestors[e.ID] = struct{}{}
	}
	return nil
}
