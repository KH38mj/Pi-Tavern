package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// A send can span several locally revoked plans, archive requests and a final
// story turn. Link only the latest plan, in the same transaction as its stage.
// Counts come from charge and commit receipts, never from streamed previews.
const catchupCursorSchema = `
CREATE TABLE IF NOT EXISTS catchup_cursors (
 session_id TEXT NOT NULL,
 operation_id TEXT NOT NULL,
 latest_run TEXT NOT NULL,
 closed INTEGER NOT NULL DEFAULT 0 CHECK(closed IN (0,1)),
 PRIMARY KEY(session_id, operation_id)
);
CREATE TRIGGER IF NOT EXISTS catchup_cursor_cleanup AFTER DELETE ON sessions BEGIN
 DELETE FROM catchup_cursors WHERE session_id=OLD.id;
END;`

type catchupCursorKey struct{}

// WithCatchupCursor is supplied only by the host, never from request JSON.
func WithCatchupCursor(ctx context.Context, op string) context.Context {
	return context.WithValue(ctx, catchupCursorKey{}, op)
}
func linkCatchupPlan(ctx context.Context, tx *sql.Tx, sid, run string) error {
	op, _ := ctx.Value(catchupCursorKey{}).(string)
	if op == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO catchup_cursors(session_id,operation_id,latest_run) VALUES(?,?,?)
 ON CONFLICT(session_id,operation_id) DO UPDATE SET latest_run=excluded.latest_run WHERE closed=0`, sid, op, run)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrCatchupDenied
	}
	return nil
}

// CloseCatchupCursor must survive HTTP disconnect. On a crash, startup closes
// abandoned cursors in the transaction revoking unfinished story runs.
func (s *Store) CloseCatchupCursor(sid, op string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `UPDATE catchup_cursors SET closed=1 WHERE session_id=? AND operation_id=?`, sid, op)
	return err
}
func (s *Store) catchupProgress(ctx context.Context, sid, run, op string, after int64) ([]TurnProgress, error) {
	out := []TurnProgress{}
	p := TurnProgress{RunID: run}
	err := s.db.QueryRowContext(ctx, `SELECT
 CASE WHEN t.status='committed' AND EXISTS (SELECT 1 FROM activity a WHERE a.session_id=t.session_id AND a.run_id=t.run_id AND a.action='story.commit' AND a.turn_id=t.turn_id AND t.turn_id>0) THEN 'committed'
 WHEN t.status='revoked' AND c.closed=1 THEN 'revoked' ELSE 'staging' END,
 t.turn_id,COUNT(b.run_id),COUNT(r.run_id)
 FROM catchup_cursors c JOIN turn_transactions t ON t.session_id=c.session_id AND t.run_id=c.latest_run
 LEFT JOIN catchup_charges b ON b.session_id=c.session_id AND b.operation_id=c.operation_id
 LEFT JOIN catchup_results r ON r.run_id=b.run_id
 WHERE c.session_id=? AND c.operation_id=? GROUP BY c.session_id,c.operation_id`, sid, op).Scan(&p.Status, &p.TurnID, &p.Batches, &p.Archived)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	// One step per irreversible receipt, plus the final outcome.
	p.Seq = 1 + p.Batches + p.Archived
	if p.Status != "staging" {
		p.Seq++
	}
	if p.Status != "committed" {
		p.TurnID = 0
	}
	if p.Seq <= after {
		return out, nil
	}
	return append(out, p), nil
}
