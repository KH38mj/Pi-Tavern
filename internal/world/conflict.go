package world

import (
	"errors"
	"sort"
)

// FactConflict is one overlap between the effective intervals of two distinct
// facts that share a subject and an explicitly exclusive predicate. Left and
// Right are the evidence refs of each fact's effective revision during
// [From, To); a nil To means both intervals stay open.
type FactConflict struct {
	Left  string
	Right string
	From  int64
	To    *int64
}

const (
	maxFactConflictRevisions = 4096
	maxFactConflictPairs     = 1024
)

var (
	ErrFactConflictHistory           = errors.New("world: fact conflict history is empty")
	ErrFactConflictDuplicateID       = errors.New("world: duplicate fact id")
	ErrFactConflictDuplicateEvidence = errors.New("world: duplicate fact evidence")
	ErrFactConflictLimit             = errors.New("world: fact conflict limit exceeded")
)

type conflictFact struct {
	id       string
	subject  string
	pred     string
	segments []conflictSegment
}

type conflictSegment struct {
	from     int64
	to       int64
	hasTo    bool
	value    string
	evidence string
}

// FactConflicts validates every complete fact history once, then reports true
// overlaps between distinct fact IDs with the same subject, the same predicate
// listed in exclusive, and different values. Correct and Lock revisions replace
// the effective evidence on their interval instead of producing extra pairs.
// Inputs are never mutated or aliased; output is sorted, bounded to 4096
// revisions and 1024 pairs, and errors never echo input.
func FactConflicts(histories [][]FactRevision, exclusive []string) ([]FactConflict, error) {
	allowed := make(map[string]struct{}, len(exclusive))
	for _, p := range exclusive {
		allowed[p] = struct{}{}
	}
	seenID := make(map[string]struct{}, len(histories))
	seenEvidence := make(map[string]struct{})
	total := 0
	groups := make(map[string][]conflictFact)
	for _, history := range histories {
		if len(history) == 0 {
			return nil, ErrFactConflictHistory
		}
		total += len(history)
		if total > maxFactConflictRevisions {
			return nil, ErrFactConflictLimit
		}
		first := &history[0]
		if _, dup := seenID[first.ID]; dup {
			return nil, ErrFactConflictDuplicateID
		}
		seenID[first.ID] = struct{}{}
		if _, _, err := FactAt(history, 0); err != nil {
			return nil, err
		}
		for i := range history {
			ev := history[i].Evidence
			if _, dup := seenEvidence[ev]; dup {
				return nil, ErrFactConflictDuplicateEvidence
			}
			seenEvidence[ev] = struct{}{}
		}
		if _, ok := allowed[first.Predicate]; !ok {
			continue
		}
		segments := make([]factSegment, 0, len(history))
		for i := range history {
			next, err := appendFactRevision(history, segments, i)
			if err != nil {
				return nil, err
			}
			segments = next
		}
		fact := conflictFact{id: first.ID, subject: first.Subject, pred: first.Predicate}
		for _, seg := range segments {
			fact.segments = append(fact.segments, conflictSegment{
				from: seg.from, to: seg.to, hasTo: seg.hasTo,
				value: seg.value, evidence: history[seg.head].Evidence,
			})
		}
		key := first.Subject + "\x00" + first.Predicate
		groups[key] = append(groups[key], fact)
	}
	return collectFactConflicts(groups)
}

func collectFactConflicts(groups map[string][]conflictFact) ([]FactConflict, error) {
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]FactConflict, 0)
	for _, key := range keys {
		facts := groups[key]
		for i := 0; i < len(facts); i++ {
			for j := i + 1; j < len(facts); j++ {
				for _, a := range facts[i].segments {
					for _, b := range facts[j].segments {
						if a.value == b.value {
							continue
						}
						from, to, ok := conflictOverlap(a, b)
						if !ok {
							continue
						}
						if len(out) >= maxFactConflictPairs {
							return nil, ErrFactConflictLimit
						}
						left, right := a.evidence, b.evidence
						if left > right {
							left, right = right, left
						}
						out = append(out, FactConflict{Left: left, Right: right, From: from, To: to})
					}
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		if out[i].To == nil || out[j].To == nil {
			if out[i].To != out[j].To {
				return out[i].To != nil
			}
		} else if *out[i].To != *out[j].To {
			return *out[i].To < *out[j].To
		}
		if out[i].Left != out[j].Left {
			return out[i].Left < out[j].Left
		}
		return out[i].Right < out[j].Right
	})
	return out, nil
}

func conflictOverlap(a, b conflictSegment) (int64, *int64, bool) {
	start := a.from
	if b.from > start {
		start = b.from
	}
	end, hasEnd := a.to, a.hasTo
	if b.hasTo && (!hasEnd || b.to < end) {
		end, hasEnd = b.to, true
	}
	if hasEnd && start >= end {
		return 0, nil, false
	}
	if hasEnd {
		e := end
		return start, &e, true
	}
	return start, nil, true
}
