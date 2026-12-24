package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// MessageRead pins one page identity to the selection epoch and revision the
// commit observed. Legacy pages without a message_state row are revision 0.
type MessageRead struct {
	TurnID         int64  `json:"turnId"`
	CandidateID    string `json:"candidateId"`
	SelectionEpoch int64  `json:"selectionEpoch"`
	Revision       int64  `json:"revision"`
}

// MessageCommit carries the page read set and the initial object for a newly
// born assistant page. A nil Initial leaves the birth value unset.
type MessageCommit struct {
	Reads   []MessageRead   `json:"reads,omitempty"`
	Initial json.RawMessage `json:"initial,omitempty"`
}

// validateTx re-reads candidate epochs and page revisions inside the commit
// transaction. Any missing row, moved epoch or advanced revision is stale.
func (m MessageCommit) validateTx(ctx context.Context, tx *sql.Tx, sid string) error {
	if err := m.validateInitial(); err != nil {
		return err
	}
	for _, r := range m.Reads {
		var epoch, revision int64
		err := tx.QueryRowContext(ctx, `SELECT c.selection_epoch, COALESCE(s.revision, 0)
 FROM message_candidates c
 LEFT JOIN message_state s ON s.session_id=c.session_id AND s.turn_id=c.turn_id AND s.candidate_id=c.candidate_id
 WHERE c.session_id=? AND c.turn_id=? AND c.candidate_id=?`, sid, r.TurnID, r.CandidateID).Scan(&epoch, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTurnConflict
		}
		if err != nil {
			return err
		}
		if epoch != r.SelectionEpoch || revision != r.Revision {
			return ErrTurnConflict
		}
	}
	return nil
}

// validateRAM checks the same read set against ephemeral pages held in memory.
func (m MessageCommit) validateRAM(pages map[int64][]MessagePage) error {
	if err := m.validateInitial(); err != nil {
		return err
	}
	for _, r := range m.Reads {
		current := false
		for _, p := range pages[r.TurnID] {
			if p.TurnID != r.TurnID || p.CandidateID != r.CandidateID {
				continue
			}
			if p.SelectionEpoch != r.SelectionEpoch || p.Revision != r.Revision {
				return ErrTurnConflict
			}
			current = true
			break
		}
		if !current {
			return ErrTurnConflict
		}
	}
	return nil
}

func (m MessageCommit) validateInitial() error {
	if m.Initial == nil {
		return nil
	}
	if _, err := validateMessageWriteValue(m.Initial); err != nil {
		return ErrMessageShape
	}
	return nil
}
