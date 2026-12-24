package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// TurnProgress is a read-only watermark, not a second delivery of tool events.
// Only a committed transaction with its matching story receipt proves a save.
type TurnProgress struct {
	Batches  int64  `json:"batches,omitempty"`
	Archived int64  `json:"archived,omitempty"`
	RunID    string `json:"runId"`
	Seq      int64  `json:"seq"`
	Status   string `json:"status"`
	TurnID   int64  `json:"turnId,omitempty"`
}

func (s *Store) TurnProgressAfter(ctx context.Context, sid, run string, after int64) ([]TurnProgress, error) {
	if op, ok := strings.CutPrefix(run, "send_"); ok {
		return s.catchupProgress(ctx, sid, run, op, after)
	}
	out := []TurnProgress{}
	var p TurnProgress
	err := s.db.QueryRowContext(ctx, `SELECT t.run_id,a.seq,
 CASE WHEN t.status='committed' AND EXISTS (SELECT 1 FROM activity c WHERE c.session_id=t.session_id AND c.run_id=t.run_id AND c.action='story.commit' AND c.turn_id=t.turn_id AND t.turn_id>0) THEN 'committed'
 WHEN t.status='revoked' THEN 'revoked' ELSE 'staging' END, t.turn_id
 FROM turn_transactions t JOIN activity a ON t.session_id=a.session_id AND t.run_id=a.run_id
 WHERE t.session_id=? AND t.run_id=? AND a.seq>? ORDER BY a.seq DESC LIMIT 1`, sid, run, after).Scan(&p.RunID, &p.Seq, &p.Status, &p.TurnID)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if p.Status != "committed" {
		p.TurnID = 0
	}
	return append(out, p), nil
}
