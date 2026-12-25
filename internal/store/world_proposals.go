package store

import (
	"context"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// WorldKnowledgeDetail returns the desktop-inspectable facts, speech,
// exclusive-predicate conflicts, and refreshed proposals visible to every
// member in present on the exact verified anchor.
func (s *Store) WorldKnowledgeDetail(ctx context.Context, base WorldAnchor, minute int64, exclusive, present []string) (world.KnowledgeDetail, error) {
	l, err := s.snapshotWorld(ctx, base.SessionID)
	if err != nil {
		return world.KnowledgeDetail{}, err
	}
	a, err := l.anchor()
	if err != nil {
		return world.KnowledgeDetail{}, err
	}
	if a != base {
		return world.KnowledgeDetail{}, ErrTurnConflict
	}
	return world.ReplayKnowledgeDetail(a.SessionID, a.Head, l.events, minute, exclusive, present)
}

// WorldFactConflicts returns only conflicts whose both sides are visible to
// every present member. Hidden conflicts are omitted completely (no counts/IDs).
func (s *Store) WorldFactConflicts(ctx context.Context, base WorldAnchor, minute int64, exclusive, present []string) ([]world.FactConflict, error) {
	d, err := s.WorldKnowledgeDetail(ctx, base, minute, exclusive, present)
	if err != nil {
		return nil, err
	}
	return d.Conflicts, nil
}

// WorldFactProposals returns refreshed proposals visible to every present member.
func (s *Store) WorldFactProposals(ctx context.Context, base WorldAnchor, minute int64, present []string) ([]world.VisibleProposal, error) {
	d, err := s.WorldKnowledgeDetail(ctx, base, minute, nil, present)
	if err != nil {
		return nil, err
	}
	return d.Proposals, nil
}

type FactRecordRequest struct {
	Kind         string
	FactID       string
	Subject      string
	Predicate    string
	Value        string
	BaseRevision int64
	Scope        world.Audience
}

func (s *Store) RecordWorldFact(ctx context.Context, base WorldAnchor, opID, actor string, req FactRecordRequest) (WorldReceipt, error) {
	if actor != "desktop" {
		return WorldReceipt{}, world.ErrInvalidCommand
	}
	raw, err := world.EncodeNote(world.Note{
		Kind:         req.Kind,
		FactID:       req.FactID,
		Subject:      req.Subject,
		Predicate:    req.Predicate,
		Value:        req.Value,
		BaseRevision: req.BaseRevision,
		Scope:        req.Scope,
	})
	if err != nil {
		return WorldReceipt{}, err
	}
	return s.ApplyWorld(ctx, WorldWrite{
		Base:  base,
		Actor: actor,
		Command: world.Command{
			OperationID: opID,
			TriggerID:   opID,
			TurnID:      base.TurnID,
			CandidateID: base.CandidateID,
			Rule:        world.RecordNote,
			Knowledge:   raw,
		},
	})
}

type SpeechRecordRequest struct {
	Speaker   string
	Text      string
	Listeners []string
	Scope     world.Audience
}

func (s *Store) RecordWorldSpeech(ctx context.Context, base WorldAnchor, opID, actor string, req SpeechRecordRequest) (WorldReceipt, error) {
	if actor != "desktop" {
		return WorldReceipt{}, world.ErrInvalidCommand
	}
	raw, err := world.EncodeNote(world.Note{
		Kind:      "speech",
		Scope:     req.Scope,
		Speaker:   req.Speaker,
		Text:      req.Text,
		Listeners: req.Listeners,
	})
	if err != nil {
		return WorldReceipt{}, err
	}
	return s.ApplyWorld(ctx, WorldWrite{
		Base:  base,
		Actor: actor,
		Command: world.Command{
			OperationID: opID,
			TriggerID:   opID,
			TurnID:      base.TurnID,
			CandidateID: base.CandidateID,
			Rule:        world.RecordNote,
			Knowledge:   raw,
		},
	})
}

func (s *Store) SetWorldFactLock(ctx context.Context, base WorldAnchor, opID, actor, factID string, baseRev int64, locked bool, scope world.Audience) (WorldReceipt, error) {
	kind := "unlock"
	if locked {
		kind = "lock"
	}
	return s.RecordWorldFact(ctx, base, opID, actor, FactRecordRequest{
		Kind:         kind,
		FactID:       factID,
		BaseRevision: baseRev,
		Scope:        scope,
	})
}

type FactProposalRequest struct {
	ProposalID   string
	TargetFactID string
	BaseRevision int64
	Value        string
	Scope        world.Audience
}

func (s *Store) ProposeFactChange(ctx context.Context, base WorldAnchor, opID, actor string, req FactProposalRequest) (WorldReceipt, error) {
	if actor != "desktop" {
		return WorldReceipt{}, world.ErrInvalidCommand
	}
	raw, err := world.EncodeProposalNote(world.ProposalNote{
		ProposalID:   req.ProposalID,
		TargetFactID: req.TargetFactID,
		BaseRevision: req.BaseRevision,
		Value:        req.Value,
		Scope:        req.Scope,
	})
	if err != nil {
		return WorldReceipt{}, err
	}
	return s.ApplyWorld(ctx, WorldWrite{
		Base:  base,
		Actor: actor,
		Command: world.Command{
			OperationID: opID,
			TriggerID:   opID,
			TurnID:      base.TurnID,
			CandidateID: base.CandidateID,
			Rule:        world.RecordProposal,
			Knowledge:   raw,
		},
	})
}

func (s *Store) DecideFactProposal(ctx context.Context, base WorldAnchor, opID, actor, proposalID, targetFactID string, baseRev int64, decision string) (WorldReceipt, error) {
	if actor != "desktop" {
		return WorldReceipt{}, world.ErrInvalidCommand
	}
	raw, err := world.EncodeDecisionNote(world.DecisionNote{
		ProposalID:   proposalID,
		TargetFactID: targetFactID,
		BaseRevision: baseRev,
		Decision:     decision,
	})
	if err != nil {
		return WorldReceipt{}, err
	}
	return s.ApplyWorld(ctx, WorldWrite{
		Base:  base,
		Actor: actor,
		Command: world.Command{
			OperationID: opID,
			TriggerID:   opID,
			TurnID:      base.TurnID,
			CandidateID: base.CandidateID,
			Rule:        world.DecideProposal,
			Knowledge:   raw,
		},
	})
}
