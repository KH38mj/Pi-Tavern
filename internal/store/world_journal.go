package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// worldSchema is installed by the mainline migration in one transaction and
// is safe to re-run. Rows are append-only world events scoped to a session;
// deleting a session removes its rows through the trigger. No existing table
// changes.
const worldSchema = `
CREATE TABLE IF NOT EXISTS world_event (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 session_id TEXT NOT NULL,
 event_id TEXT NOT NULL UNIQUE,
 operation_id TEXT NOT NULL UNIQUE,
 turn_id INTEGER NOT NULL,
 candidate_id TEXT NOT NULL,
 event_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_world_event_session_seq ON world_event(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_world_event_session_turn ON world_event(session_id, turn_id, seq);
CREATE TRIGGER IF NOT EXISTS world_event_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM world_event WHERE session_id = OLD.id;
END;
`

var (
	ErrWorldJournalCorrupt = errors.New("world journal: corrupt event")
	ErrWorldJournalInvalid = errors.New("world journal: invalid event")
)

// decodeWorldEvent strictly parses persisted JSON without echoing payload text
// in errors. Callers compare the decoded identity with the row columns.
func decodeWorldEvent(raw string) (world.Event, error) {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.ValidString(raw) {
		return world.Event{}, ErrWorldJournalCorrupt
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var e world.Event
	if err := dec.Decode(&e); err != nil {
		return world.Event{}, ErrWorldJournalCorrupt
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return world.Event{}, ErrWorldJournalCorrupt
	}
	if e.Version != world.RuleVersion || e.SessionID == "" || e.ID == "" ||
		e.Command.OperationID == "" || e.Command.CandidateID == "" || e.Command.TurnID <= 0 {
		return world.Event{}, ErrWorldJournalCorrupt
	}
	return e, nil
}

// appendWorldEvent stores one planned event in the caller's transaction. It
// does not validate candidates or causality; the mainline owns those checks.
func appendWorldEvent(ctx context.Context, tx *sql.Tx, e world.Event) error {
	if e.Version != world.RuleVersion || e.SessionID == "" || e.ID == "" ||
		e.Command.OperationID == "" || e.Command.CandidateID == "" || e.Command.TurnID <= 0 {
		return ErrWorldJournalInvalid
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return ErrWorldJournalInvalid
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO world_event(session_id,event_id,operation_id,turn_id,candidate_id,event_json)
 VALUES(?,?,?,?,?,?)`, e.SessionID, e.ID, e.Command.OperationID, e.Command.TurnID, e.Command.CandidateID, string(raw))
	return err
}

// loadWorldEvents reads a session's events in append order. A zero through
// returns the whole journal; otherwise only rows whose evidence turn is at or
// before through are returned. SQL errors are returned unchanged.
func loadWorldEvents(ctx context.Context, tx *sql.Tx, sid string, through int64) ([]world.Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id,event_id,operation_id,turn_id,candidate_id,event_json
 FROM world_event WHERE session_id=? AND (?=0 OR turn_id<=?) ORDER BY seq`, sid, through, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []world.Event{}
	for rows.Next() {
		var rowSID, rowEID, rowOp, rowCand, raw string
		var rowTurn int64
		if err := rows.Scan(&rowSID, &rowEID, &rowOp, &rowTurn, &rowCand, &raw); err != nil {
			return nil, err
		}
		e, err := decodeWorldEvent(raw)
		if err != nil {
			return nil, err
		}
		if rowSID != e.SessionID || rowEID != e.ID || rowOp != e.Command.OperationID ||
			rowTurn != e.Command.TurnID || rowCand != e.Command.CandidateID {
			return nil, ErrWorldJournalCorrupt
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
