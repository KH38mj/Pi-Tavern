package world

import "errors"

// Selection is one non-system turn on the candidate path: its positive TurnID,
// the currently selected CandidateID and every stable candidate ID of that turn.
type Selection struct {
	TurnID      int64
	CandidateID string
	Candidates  []string
}

var (
	ErrInvalidPath     = errors.New("world: invalid candidate path")
	ErrMissingEvidence = errors.New("world: event lacks path evidence")
	ErrWrongParentHead = errors.New("world: event parent is not the candidate head")
	ErrEventOrder      = errors.New("world: events out of evidence turn order")
)

type pathTurn struct {
	id         int64
	selected   string
	candidates []string
}

func validatePath(path []Selection) ([]pathTurn, error) {
	turns := make([]pathTurn, 0, len(path))
	for i := range path {
		s := &path[i]
		if s.TurnID <= 0 || (i > 0 && s.TurnID <= path[i-1].TurnID) {
			return nil, ErrInvalidPath
		}
		if s.CandidateID == "" || len(s.Candidates) == 0 {
			return nil, ErrInvalidPath
		}
		seen := make(map[string]struct{}, len(s.Candidates))
		for _, c := range s.Candidates {
			if c == "" {
				return nil, ErrInvalidPath
			}
			if _, dup := seen[c]; dup {
				return nil, ErrInvalidPath
			}
			seen[c] = struct{}{}
		}
		if _, ok := seen[s.CandidateID]; !ok {
			return nil, ErrInvalidPath
		}
		turns = append(turns, pathTurn{id: s.TurnID, selected: s.CandidateID, candidates: s.Candidates})
	}
	return turns, nil
}

// ResolveHead returns the world head selected by the last path turn, or "" for
// an empty path. path turns carry positive strictly increasing TurnIDs and
// non-empty unique candidate IDs mapped to their selected head; candidates are
// tracked by stable ID only, never by slot. events are same-session append
// order with non-decreasing evidence turns, and each event must name a turn
// and candidate present on path. A candidate's first event extends the previous
// turn's selected head (inherited when it has no event), and later events extend
// that candidate's own head, so sibling candidates may interleave. The scan is
// linear, never mutates inputs and does not re-check rule semantics; callers
// replay the chosen head separately.
func ResolveHead(session string, path []Selection, events []Event) (string, error) {
	turns, err := validatePath(path)
	if err != nil {
		return "", err
	}
	index := make(map[int64]int, len(turns))
	for i := range turns {
		index[turns[i].id] = i
	}
	seen := make(map[string]struct{}, len(events))
	heads := make(map[string]string, 8)
	head := ""
	current := -1
	var lastTurn int64
	for i := range events {
		e := &events[i]
		if e.SessionID != session {
			return "", ErrCrossSession
		}
		if e.ID == "" {
			return "", ErrEmptyEventID
		}
		if _, dup := seen[e.ID]; dup {
			return "", ErrDuplicateEventID
		}
		seen[e.ID] = struct{}{}
		turn := e.Command.TurnID
		if i > 0 && turn < lastTurn {
			return "", ErrEventOrder
		}
		lastTurn = turn
		idx, ok := index[turn]
		if !ok {
			return "", ErrMissingEvidence
		}
		if idx > current {
			if current >= 0 {
				head = heads[turns[current].selected]
			}
			current = idx
			heads = make(map[string]string, len(turns[idx].candidates))
			for _, c := range turns[idx].candidates {
				heads[c] = head
			}
		}
		expected, ok := heads[e.Command.CandidateID]
		if !ok {
			return "", ErrMissingEvidence
		}
		if e.Parent != expected {
			return "", ErrWrongParentHead
		}
		heads[e.Command.CandidateID] = e.ID
	}
	if current >= 0 {
		head = heads[turns[current].selected]
	}
	return head, nil
}
