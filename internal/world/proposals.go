package world

import (
	"errors"
	"slices"
)

// Proposal is a structured check item for one fact revision supplied by the
// trusted host after authorization. It never edits the fact directly.
// Status moves proposed -> accepted | rejected | expired; terminal statuses
// never change. Scope may only narrow the intersection of the fact scope and
// the evidence source scope.
type Proposal struct {
	ID           string
	Target       string
	Value        string
	Evidence     string
	Status       string
	BaseRevision int64
	Scope        Audience
}

const (
	proposalProposed = "proposed"
	proposalAccepted = "accepted"
	proposalRejected = "rejected"
	proposalExpired  = "expired"
)

var (
	ErrProposalShape     = errors.New("world: invalid proposal shape")
	ErrProposalFact      = errors.New("world: invalid proposal target fact")
	ErrProposalStatus    = errors.New("world: unknown proposal status")
	ErrProposalDuplicate = errors.New("world: duplicate proposal id")
	ErrProposalDecision  = errors.New("world: invalid proposal decision")
	ErrProposalTerminal  = errors.New("world: proposal is already final")
	ErrProposalConflict  = errors.New("world: multiple accepted proposals")
)

func (p Proposal) clone() Proposal {
	p.Scope.Readers = slices.Clone(p.Scope.Readers)
	return p
}

func audienceWithin(inner, outer Audience) bool {
	if !inner.Valid() || !outer.Valid() {
		return false
	}
	if outer.Public {
		return true
	}
	if inner.Public {
		return false
	}
	allowed := make(map[string]struct{}, len(outer.Readers))
	for _, id := range outer.Readers {
		allowed[id] = struct{}{}
	}
	for _, id := range inner.Readers {
		if _, ok := allowed[id]; !ok {
			return false
		}
	}
	return true
}

func proposalEligible(p *Proposal, current FactRevision, evidence map[string]Audience, factScope Audience, acceptedBase map[int64]bool) bool {
	if current.Locked || p.BaseRevision != current.Revision || p.Value == current.Value {
		return false
	}
	if acceptedBase[p.BaseRevision] {
		return false
	}
	source, ok := evidence[p.Evidence]
	if !ok || !source.Valid() || !factScope.Valid() || !p.Scope.Valid() {
		return false
	}
	return audienceWithin(p.Scope, CommonAudience([]Audience{factScope, source}))
}

// ResolveProposals refreshes one fact's proposal group and applies at most one
// host decision. An empty decision only refreshes; otherwise decision is
// exactly accepted or rejected and decisionID names one proposed item.
// Proposed items expire when the fact is locked, BaseRevision differs from
// current.Revision, the value equals the current value, the evidence source is
// missing or invalid, the scope is invalid or exceeds the intersection of
// factScope and the evidence scope, or a same-version proposal was accepted.
// Accepting expires same-version competitors and never yields two accepted
// items for the same revision; rejecting leaves other proposals unchanged. Terminal statuses never
// change. Outputs are independent copies and errors never echo input values.
func ResolveProposals(in []Proposal, current FactRevision, evidence map[string]Audience, factScope Audience, decisionID, decision string) ([]Proposal, error) {
	if decision == "" {
		if decisionID != "" {
			return nil, ErrProposalDecision
		}
	} else if (decision != proposalAccepted && decision != proposalRejected) || !validKey(decisionID) {
		return nil, ErrProposalDecision
	}
	if !validKey(current.ID) || current.Revision <= 0 || !validKey(current.Value) {
		return nil, ErrProposalShape
	}
	out := make([]Proposal, len(in))
	seen := make(map[string]struct{}, len(in))
	acceptedBase := make(map[int64]bool)
	for i := range in {
		p := &in[i]
		if !validKey(p.ID) || !validKey(p.Target) || !validKey(p.Value) || !validKey(p.Evidence) || p.BaseRevision <= 0 {
			return nil, ErrProposalShape
		}
		if p.Target != current.ID {
			return nil, ErrProposalFact
		}
		switch p.Status {
		case proposalProposed, proposalExpired, proposalRejected:
		case proposalAccepted:
			if acceptedBase[p.BaseRevision] {
				return nil, ErrProposalConflict
			}
			acceptedBase[p.BaseRevision] = true
		default:
			return nil, ErrProposalStatus
		}
		if _, dup := seen[p.ID]; dup {
			return nil, ErrProposalDuplicate
		}
		seen[p.ID] = struct{}{}
		out[i] = p.clone()
	}
	for i := range out {
		if out[i].Status == proposalProposed && !proposalEligible(&out[i], current, evidence, factScope, acceptedBase) {
			out[i].Status = proposalExpired
		}
	}
	if decision == "" {
		return out, nil
	}
	idx := -1
	for i := range out {
		if out[i].ID == decisionID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, ErrProposalDecision
	}
	if out[idx].Status != proposalProposed {
		return nil, ErrProposalTerminal
	}
	if decision == proposalRejected {
		out[idx].Status = proposalRejected
		return out, nil
	}
	out[idx].Status = proposalAccepted
	for i := range out {
		if i != idx && out[i].Status == proposalProposed && out[i].BaseRevision == out[idx].BaseRevision {
			out[i].Status = proposalExpired
		}
	}
	return out, nil
}
