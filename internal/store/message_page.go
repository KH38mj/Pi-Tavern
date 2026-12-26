package store

import (
	"encoding/json"
	"errors"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

var (
	ErrMessageDenied    = errors.New("denied")
	ErrMessageStale     = errors.New("stale_target")
	ErrMessageConflict  = errors.New("revision_conflict")
	ErrMessageOperation = errors.New("operation_conflict")
	ErrMessageInit      = errors.New("init_required")
	ErrMessageFork      = errors.New("needs_fork")
)

// MessagePage is a detached view; CandidateID, not the position, identifies a page.
type MessagePage struct {
	SessionID      string          `json:"sessionId"`
	TurnID         int64           `json:"turnId"`
	CandidateID    string          `json:"candidateId"`
	SelectionEpoch int64           `json:"selectionEpoch"`
	Selected       bool            `json:"selected"`
	Revision       int64           `json:"revision"`
	Origin         string          `json:"origin"`
	Value          json.RawMessage `json:"value"`
}

type MessageReceipt struct {
	OperationID string `json:"operationId"`
	Revision    int64  `json:"revision"`
	Origin      string `json:"origin"`
}
type pageOperation struct {
	MessageReceipt
	Actor, Digest string
}

// Caller holds the transaction or ephemeral lock. Never return a receipt for a
// stale frame, a non-selected page, a different actor or a new session.
func planPageWrite(p MessagePage, m MessageWrite, current, presented MessageBinding, now int64, tail bool, prior *pageOperation) (pageOperation, error) {
	return planPageWriteWithWorld(p, m, current, presented, now, tail, prior, nil)
}

func planPageWriteWithWorld(p MessagePage, m MessageWrite, current, presented MessageBinding, now int64, tail bool, prior *pageOperation, spec *world.Spec) (pageOperation, error) {
	var zero pageOperation
	digest, err := m.Fingerprint()
	if err != nil {
		return zero, ErrMessageShape
	}
	if !current.Allows(presented, m.SessionID, now) || p.SessionID != m.SessionID || p.TurnID != m.TurnID {
		return zero, ErrMessageDenied
	}
	if !p.Selected || p.CandidateID != m.CandidateID || p.SelectionEpoch != m.SelectionEpoch {
		return zero, ErrMessageStale
	}
	if !tail {
		return zero, ErrMessageFork
	}
	if prior != nil {
		if prior.Actor != current.ActorID || prior.Digest != digest || prior.OperationID != m.OperationID {
			return zero, ErrMessageOperation
		}
		return *prior, nil
	}
	if err := world.CheckMessageWriteOwnership(spec, m.Value); err != nil {
		return zero, err
	}
	if p.Revision != m.BaseRevision {
		return zero, ErrMessageConflict
	}
	if m.Action == "message.initialize" {
		if p.Revision != 0 {
			return zero, ErrMessageConflict
		}
	} else if p.Revision == 0 {
		return zero, ErrMessageInit
	}
	return pageOperation{MessageReceipt{m.OperationID, p.Revision + 1, "stored"}, current.ActorID, digest}, nil
}
