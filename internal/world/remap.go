package world

import "errors"

var (
	ErrInvalidSession   = errors.New("world: remap requires distinct non-empty sessions")
	ErrInvalidGenerator = errors.New("world: remap requires an id generator")
	ErrInvalidMapping   = errors.New("world: invalid mapping target")
	ErrMissingMapping   = errors.New("world: missing turn or candidate mapping")
	ErrDuplicateTarget  = errors.New("world: duplicate mapping target")
	ErrUnknownReference = errors.New("world: unknown event reference")
	ErrForwardReference = errors.New("world: reference points to self or a later event")
	ErrInvalidFreshID   = errors.New("world: invalid generated id")
	ErrFreshCollision   = errors.New("world: generated id collides with another generated id")
	ErrReusedOldID      = errors.New("world: generated id reuses a source id")
)

// Remap copies a branch prefix onto another session, issuing fresh event and
// operation ids and rewriting every local reference. Event carries no
// authorization or receipt fields, so none are copied; rule validity is left
// to Replay. The maps and source events are never mutated, and the returned
// events own independent Causes and Effects slices.
func Remap(src, dst string, events []Event, turns map[int64]int64, candidates map[string]string, fresh func() string) ([]Event, error) {
	if src == "" || dst == "" || src == dst {
		return nil, ErrInvalidSession
	}
	if fresh == nil {
		return nil, ErrInvalidGenerator
	}
	if err := validateMapTargets(turns, candidates); err != nil {
		return nil, err
	}
	index := make(map[string]int, len(events))
	oldIDs := make(map[string]struct{}, 2*len(events))
	oldOps := make(map[string]struct{}, len(events))
	notes := make(map[int]Note)
	propNotes := make(map[int]ProposalNote)
	decNotes := make(map[int]DecisionNote)
	factIDs := make(map[string]string)
	propIDs := make(map[string]string)
	for i := range events {
		e := &events[i]
		if e.SessionID != src {
			return nil, ErrCrossSession
		}
		if e.ID == "" {
			return nil, ErrEmptyEventID
		}
		if _, dup := index[e.ID]; dup {
			return nil, ErrDuplicateEventID
		}
		index[e.ID] = i
		oldIDs[e.ID] = struct{}{}
		if e.Command.OperationID == "" {
			return nil, ErrInvalidCommand
		}
		if _, dup := oldOps[e.Command.OperationID]; dup {
			return nil, ErrDuplicateOperation
		}
		oldOps[e.Command.OperationID] = struct{}{}
		oldIDs[e.Command.OperationID] = struct{}{}
		switch e.Command.Rule {
		case RecordNote:
			n, err := decodeNote(e.Command)
			if err != nil {
				return nil, err
			}
			if n.FactID != "" {
				notes[i] = n
				oldIDs[n.FactID] = struct{}{}
			}
		case RecordProposal:
			p, err := decodeProposalNote(e.Command)
			if err != nil {
				return nil, err
			}
			propNotes[i] = p
			oldIDs[p.ProposalID] = struct{}{}
			oldIDs[p.TargetFactID] = struct{}{}
		case DecideProposal:
			d, err := decodeDecisionNote(e.Command)
			if err != nil {
				return nil, err
			}
			decNotes[i] = d
			oldIDs[d.ProposalID] = struct{}{}
			oldIDs[d.TargetFactID] = struct{}{}
		}
	}
	out := make([]Event, len(events))
	newIDs := make(map[string]struct{}, 2*len(events))
	nextID := func() (string, error) {
		id := fresh()
		if !validKey(id) {
			return "", ErrInvalidFreshID
		}
		if _, ok := oldIDs[id]; ok {
			return "", ErrReusedOldID
		}
		if _, ok := newIDs[id]; ok {
			return "", ErrFreshCollision
		}
		newIDs[id] = struct{}{}
		return id, nil
	}
	for i := range events {
		e := events[i]
		newEventID, err := nextID()
		if err != nil {
			return nil, err
		}
		newOpID, err := nextID()
		if err != nil {
			return nil, err
		}
		ref := func(id string, allowEmpty bool) (string, error) {
			if id == "" {
				if allowEmpty {
					return "", nil
				}
				return "", ErrUnknownReference
			}
			j, ok := index[id]
			if !ok {
				return "", ErrUnknownReference
			}
			if j >= i {
				return "", ErrForwardReference
			}
			return out[j].ID, nil
		}
		parent, err := ref(e.Parent, true)
		if err != nil {
			return nil, err
		}
		comp, err := ref(e.CompensationOf, true)
		if err != nil {
			return nil, err
		}
		var causes []string
		if e.Causes != nil {
			causes = make([]string, len(e.Causes))
			seen := make(map[string]struct{}, len(e.Causes))
			for k, old := range e.Causes {
				if old == "" {
					return nil, ErrEmptyCause
				}
				mapped, err := ref(old, false)
				if err != nil {
					return nil, err
				}
				if _, dup := seen[mapped]; dup {
					return nil, ErrDuplicateCause
				}
				seen[mapped] = struct{}{}
				causes[k] = mapped
			}
		}
		turn, ok := turns[e.Command.TurnID]
		if !ok {
			return nil, ErrMissingMapping
		}
		cand, ok := candidates[e.Command.CandidateID]
		if !ok {
			return nil, ErrMissingMapping
		}
		target, err := ref(e.Command.Target, true)
		if err != nil {
			return nil, err
		}
		var effects []Effect
		if e.Effects != nil {
			effects = make([]Effect, len(e.Effects))
			for k, eff := range e.Effects {
				source, err := ref(eff.Source, false)
				if err != nil {
					return nil, err
				}
				effects[k] = Effect{Kind: eff.Kind, Subject: eff.Subject, Minute: eff.Minute, Source: source}
			}
		}
		cmd := e.Command
		if n, ok := notes[i]; ok {
			// A hidden candidate may revise the same ancestor as its sibling.
			// Reuse one new identity across all copies of that fact in this fork.
			mapped := factIDs[n.FactID]
			if mapped == "" {
				if n.Kind != factKindInitial {
					return nil, ErrMissingMapping
				}
				mapped, err = nextID()
				if err != nil {
					return nil, err
				}
				factIDs[n.FactID] = mapped
			}
			n.FactID = mapped
			cmd.Knowledge, err = EncodeNote(n)
			if err != nil {
				return nil, err
			}
		} else if p, ok := propNotes[i]; ok {
			mappedFact := factIDs[p.TargetFactID]
			if mappedFact == "" {
				return nil, ErrMissingMapping
			}
			mappedProp := propIDs[p.ProposalID]
			if mappedProp == "" {
				mappedProp, err = nextID()
				if err != nil {
					return nil, err
				}
				propIDs[p.ProposalID] = mappedProp
			}
			p.TargetFactID = mappedFact
			p.ProposalID = mappedProp
			cmd.Knowledge, err = EncodeProposalNote(p)
			if err != nil {
				return nil, err
			}
		} else if d, ok := decNotes[i]; ok {
			mappedFact := factIDs[d.TargetFactID]
			mappedProp := propIDs[d.ProposalID]
			if mappedFact == "" || mappedProp == "" {
				return nil, ErrMissingMapping
			}
			d.TargetFactID = mappedFact
			d.ProposalID = mappedProp
			cmd.Knowledge, err = EncodeDecisionNote(d)
			if err != nil {
				return nil, err
			}
		}
		cmd.OperationID, cmd.TurnID, cmd.CandidateID, cmd.Target = newOpID, turn, cand, target
		out[i] = Event{
			Edge:       Edge{SessionID: dst, ID: newEventID, Parent: parent, CompensationOf: comp, Causes: causes},
			Version:    e.Version,
			RecordedAt: e.RecordedAt,
			Minute:     e.Minute,
			Command:    cmd,
			Effects:    effects,
		}
	}
	return out, nil
}

func validateMapTargets(turns map[int64]int64, candidates map[string]string) error {
	seenTurn := make(map[int64]struct{}, len(turns))
	for _, v := range turns {
		if v <= 0 {
			return ErrInvalidMapping
		}
		if _, dup := seenTurn[v]; dup {
			return ErrDuplicateTarget
		}
		seenTurn[v] = struct{}{}
	}
	seenCand := make(map[string]struct{}, len(candidates))
	for _, v := range candidates {
		if !validKey(v) {
			return ErrInvalidMapping
		}
		if _, dup := seenCand[v]; dup {
			return ErrDuplicateTarget
		}
		seenCand[v] = struct{}{}
	}
	return nil
}
