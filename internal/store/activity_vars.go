package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// activityVarsSchema links one committed session_var_events row to the formal
// story run and turn that produced it. The mainline migration installs it;
// tests install it directly. Triggers clear links when the event or session is
// deleted so stale ids are never projected.
const activityVarsSchema = `
CREATE TABLE IF NOT EXISTS activity_vars (
 var_event_id INTEGER PRIMARY KEY CHECK(var_event_id > 0),
 session_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 turn_id INTEGER NOT NULL CHECK(turn_id > 0),
 created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_activity_vars_target ON activity_vars(session_id, run_id);
CREATE TRIGGER IF NOT EXISTS activity_vars_event_delete AFTER DELETE ON session_var_events BEGIN
 DELETE FROM activity_vars WHERE var_event_id = OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS activity_vars_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM activity_vars WHERE session_id = OLD.id;
END;
`

// recordActivityVarLinkTx associates a freshly inserted formal var event with
// its story run and turn. A missing mapping table is a migration failure.
func recordActivityVarLinkTx(ctx context.Context, tx *sql.Tx, varEventID int64, sessionID, runID string, turnID, now int64) error {
	if IsEphemeralSession(sessionID) {
		return nil
	}
	if varEventID <= 0 || sessionID == "" || runID == "" || turnID <= 0 {
		return fmt.Errorf("activity vars: invalid link identity")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO activity_vars(var_event_id,session_id,run_id,turn_id,created_at) VALUES(?,?,?,?,?)`,
		varEventID, sessionID, runID, turnID, now)
	return err
}

// loadRunActivityVarEvent fills VarEventID only for committed runs whose linked
// var event still belongs to the same session, run and floor. It never guesses
// by floor number or timestamp and returns no event text or values.
func (s *Store) loadRunActivityVarEvent(ctx context.Context, sid, runID string, item *RunActivity) error {
	if item.Story != "committed" || item.TurnID <= 0 {
		return nil
	}
	id, err := s.loadRunActivityVarEventID(ctx, sid, runID, item.TurnID)
	if err != nil {
		return err
	}
	item.VarEventID = id
	return nil
}

func (s *Store) loadRunActivityVarEventID(ctx context.Context, sid, runID string, turnID int64) (int64, error) {
	if sid == "" || runID == "" || turnID <= 0 {
		return 0, nil
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `
SELECT v.var_event_id
FROM activity_vars v
JOIN session_var_events e ON e.id = v.var_event_id
JOIN turns t ON t.id = v.turn_id AND t.session_id = v.session_id
WHERE v.session_id = ? AND v.run_id = ? AND v.turn_id = ?
  AND e.session_id = v.session_id AND e.turn_id = v.turn_id
LIMIT 1`, sid, runID, turnID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if id <= 0 {
		return 0, nil
	}
	return id, nil
}
