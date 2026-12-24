package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

// ErrActivityEphemeral rejects any attempt to persist activity for an in-memory
// ephemeral session into the formal table.
var ErrActivityEphemeral = errors.New("activity: ephemeral session is never persisted")

const (
	activityListDefault = 50
	activityListMax     = 200
)

// activitySchema is installed by the mainline migration. It stores only
// whitelisted opaque activity fields keyed by (session_id, run_id, seq), never
// raw tool input, results, chat text or paths. Rows are append-only and are
// removed when their owning session is deleted.
const activitySchema = `
CREATE TABLE IF NOT EXISTS activity (
 session_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 seq INTEGER NOT NULL CHECK(seq >= 1),
 operation_id TEXT NOT NULL,
 attempt INTEGER NOT NULL DEFAULT 0 CHECK(attempt >= 0),
 call_id TEXT NOT NULL DEFAULT '',
 turn_id INTEGER NOT NULL DEFAULT 0 CHECK(turn_id >= 0),
 candidate_id TEXT NOT NULL DEFAULT '',
 grant_id TEXT NOT NULL DEFAULT '',
 source_kind TEXT NOT NULL,
 source_version TEXT NOT NULL,
 permission_class TEXT NOT NULL,
 action TEXT NOT NULL,
 result_class TEXT NOT NULL,
 args_digest TEXT NOT NULL DEFAULT '',
 external_op_id TEXT NOT NULL DEFAULT '',
 usage_class TEXT NOT NULL DEFAULT '' CHECK(usage_class IN ('','unknown','zero','estimated','exact')),
 input_tokens INTEGER CHECK(input_tokens IS NULL OR input_tokens >= 0),
 output_tokens INTEGER CHECK(output_tokens IS NULL OR output_tokens >= 0),
 cost_micros INTEGER CHECK(cost_micros IS NULL OR cost_micros >= 0),
 related_seqs_json TEXT NOT NULL DEFAULT '[]',
 started_at INTEGER NOT NULL CHECK(started_at > 0),
 ended_at INTEGER NOT NULL DEFAULT 0 CHECK(ended_at >= 0),
 PRIMARY KEY (session_id, run_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_activity_run ON activity(run_id, session_id, seq);
CREATE INDEX IF NOT EXISTS idx_activity_session_seq ON activity(session_id, seq);
CREATE TRIGGER IF NOT EXISTS activity_run_single_session BEFORE INSERT ON activity
WHEN EXISTS (SELECT 1 FROM activity WHERE run_id = NEW.run_id AND session_id <> NEW.session_id) BEGIN
 SELECT RAISE(ABORT, 'activity run belongs to another session');
END;
CREATE TRIGGER IF NOT EXISTS activity_append_only BEFORE UPDATE ON activity BEGIN
 SELECT RAISE(ABORT, 'activity is append-only');
END;
CREATE TRIGGER IF NOT EXISTS activity_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM activity WHERE session_id = OLD.id;
END;
`

const activityColumns = `session_id, run_id, seq, operation_id, attempt, call_id,
 turn_id, candidate_id, grant_id, source_kind, source_version, permission_class,
 action, result_class, args_digest, external_op_id, usage_class, input_tokens,
 output_tokens, cost_micros, related_seqs_json, started_at, ended_at`

func activityEventEqual(a, b activity.Event) bool {
	if len(a.RelatedSeqs) == 0 {
		a.RelatedSeqs = nil
	}
	if len(b.RelatedSeqs) == 0 {
		b.RelatedSeqs = nil
	}
	if (a.Usage == nil) != (b.Usage == nil) {
		return false
	}
	if a.Usage != nil && !activityUsageEqual(*a.Usage, *b.Usage) {
		return false
	}
	a.Usage, b.Usage = nil, nil
	return reflect.DeepEqual(a, b)
}

func activityUsageEqual(a, b activity.Usage) bool {
	return a.Class == b.Class && slices.Equal(activityCount(a.InputTokens), activityCount(b.InputTokens)) &&
		slices.Equal(activityCount(a.OutputTokens), activityCount(b.OutputTokens)) &&
		slices.Equal(activityCount(a.CostMicros), activityCount(b.CostMicros))
}

func activityCount(p *int64) []int64 {
	if p == nil {
		return nil
	}
	return []int64{*p}
}

// appendActivityTx appends one validated activity event inside the caller's
// transaction. Seq 0 allocates the next cursor atomically; an explicit cursor
// must stay contiguous. Replaying an identical event at an existing cursor is
// an idempotent no-op, while different content at that cursor is a conflict.
func appendActivityTx(ctx context.Context, tx *sql.Tx, e activity.Event) error {
	if IsEphemeralSession(e.SessionID) {
		return fmt.Errorf("%w", ErrActivityEphemeral)
	}
	if e.Seq < 0 {
		return fmt.Errorf("%w: seq must be >= 1", activity.ErrInvalidShape)
	}
	var other string
	err := tx.QueryRowContext(ctx, `SELECT session_id FROM activity WHERE run_id = ? AND session_id <> ? LIMIT 1`, e.RunID, e.SessionID).Scan(&other)
	if err == nil {
		return fmt.Errorf("%w: run belongs to another session", activity.ErrIdentityMismatch)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var lastSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM activity WHERE session_id = ? AND run_id = ?`, e.SessionID, e.RunID).Scan(&lastSeq); err != nil {
		return err
	}
	if e.Seq == 0 {
		e.Seq = lastSeq + 1
	}
	// SQL retains the exact session key for ownership, idempotence and deletion.
	projected := e
	projected.SessionID = activity.SessionRef(e.SessionID)
	if err := projected.Validate(); err != nil {
		return err
	}
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, e.SessionID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: session not found", activity.ErrIdentityMismatch)
	}
	if err != nil {
		return err
	}
	if e.Seq <= lastSeq {
		existing, found, err := readActivityEventTx(ctx, tx, e.SessionID, e.RunID, e.Seq)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: cursor missing from stored log", activity.ErrCursorGap)
		}
		if !activityEventEqual(existing, e) {
			return fmt.Errorf("%w: seq %d already has different content", activity.ErrDuplicateConflict, e.Seq)
		}
		return nil
	}
	if e.Seq != lastSeq+1 {
		return fmt.Errorf("%w: expected seq %d", activity.ErrCursorGap, lastSeq+1)
	}
	return appendNewActivityTx(ctx, tx, e, lastSeq)
}

func appendNewActivityTx(ctx context.Context, tx *sql.Tx, e activity.Event, lastSeq int64) error {
	if lastSeq > 0 {
		var turnID int64
		err := tx.QueryRowContext(ctx, `SELECT turn_id FROM activity WHERE session_id = ? AND run_id = ? AND turn_id <> 0 LIMIT 1`, e.SessionID, e.RunID).Scan(&turnID)
		if err == nil && e.TurnID != 0 && e.TurnID != turnID {
			return fmt.Errorf("%w: run turn identity changed", activity.ErrIdentityMismatch)
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var candidate string
		err = tx.QueryRowContext(ctx, `SELECT candidate_id FROM activity WHERE session_id = ? AND run_id = ? AND candidate_id <> '' LIMIT 1`, e.SessionID, e.RunID).Scan(&candidate)
		if err == nil && e.CandidateID != "" && e.CandidateID != candidate {
			return fmt.Errorf("%w: run candidate identity changed", activity.ErrIdentityMismatch)
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT run_id FROM activity WHERE session_id = ? AND operation_id = ? AND run_id <> ? LIMIT 1`, e.SessionID, e.OperationID, e.RunID).Scan(&owner)
	if err == nil {
		return fmt.Errorf("%w: operation belongs to another run", activity.ErrIdentityMismatch)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, ref := range e.RelatedSeqs {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM activity WHERE session_id = ? AND run_id = ? AND seq = ?`, e.SessionID, e.RunID, ref).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: related seq is not present in this run", activity.ErrInvalidShape)
		}
		if err != nil {
			return err
		}
	}
	rels := e.RelatedSeqs
	if len(rels) == 0 {
		rels = []int64{}
	}
	relsJSON, err := json.Marshal(rels)
	if err != nil {
		return err
	}
	var usageClass any = ""
	var input, output, cost any
	if e.Usage != nil {
		usageClass = string(e.Usage.Class)
		input = activityNullInt(e.Usage.InputTokens)
		output = activityNullInt(e.Usage.OutputTokens)
		cost = activityNullInt(e.Usage.CostMicros)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO activity (`+activityColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.SessionID, e.RunID, e.Seq, e.OperationID, e.Attempt, e.CallID, e.TurnID, e.CandidateID, e.GrantID,
		string(e.SourceKind), e.SourceVersion, string(e.PermissionClass), string(e.Action), string(e.ResultClass),
		e.ArgsDigest, e.ExternalOpID, usageClass, input, output, cost, string(relsJSON), e.StartedAt, e.EndedAt)
	return err
}

func activityNullInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func readActivityEventTx(ctx context.Context, tx *sql.Tx, sessionID, runID string, seq int64) (activity.Event, bool, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+activityColumns+` FROM activity WHERE session_id = ? AND run_id = ? AND seq = ?`, sessionID, runID, seq)
	ev, err := scanActivityEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return activity.Event{}, false, nil
	}
	if err != nil {
		return activity.Event{}, false, err
	}
	return ev, true, nil
}

func scanActivityEvent(row rowScanner) (activity.Event, error) {
	var ev activity.Event
	var sourceKind, permissionClass, action, resultClass, usageClass, relsJSON string
	var input, output, cost sql.NullInt64
	if err := row.Scan(&ev.SessionID, &ev.RunID, &ev.Seq, &ev.OperationID, &ev.Attempt,
		&ev.CallID, &ev.TurnID, &ev.CandidateID, &ev.GrantID, &sourceKind, &ev.SourceVersion,
		&permissionClass, &action, &resultClass, &ev.ArgsDigest, &ev.ExternalOpID, &usageClass,
		&input, &output, &cost, &relsJSON, &ev.StartedAt, &ev.EndedAt); err != nil {
		return activity.Event{}, err
	}
	ev.SourceKind, ev.PermissionClass = activity.SourceKind(sourceKind), activity.PermissionClass(permissionClass)
	ev.Action, ev.ResultClass = activity.Action(action), activity.ResultClass(resultClass)
	if usageClass != "" {
		ev.Usage = &activity.Usage{Class: activity.UsageClass(usageClass), InputTokens: nullToCount(input), OutputTokens: nullToCount(output), CostMicros: nullToCount(cost)}
	}
	if relsJSON != "" && relsJSON != "null" {
		if err := json.Unmarshal([]byte(relsJSON), &ev.RelatedSeqs); err != nil {
			return activity.Event{}, fmt.Errorf("activity: invalid relatedSeqs: %w", err)
		}
	}
	return ev, nil
}

// ListActivity returns one run's activity events in ascending cursor order for
// a single session. Reads are always scoped to the session and run, never
// cross-session, and the page size is clamped to activityListMax.
func (s *Store) ListActivity(ctx context.Context, sessionID, runID string, after int64, limit int) ([]activity.Event, error) {
	sessionID, runID = strings.TrimSpace(sessionID), strings.TrimSpace(runID)
	if sessionID == "" || runID == "" {
		return nil, fmt.Errorf("%w: sessionId and runId are required", activity.ErrInvalidShape)
	}
	if after < 0 {
		return nil, fmt.Errorf("%w: after must not be negative", activity.ErrInvalidShape)
	}
	if limit <= 0 {
		limit = activityListDefault
	} else if limit > activityListMax {
		limit = activityListMax
	}
	if IsEphemeralSession(sessionID) {
		return []activity.Event{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+activityColumns+` FROM activity WHERE session_id = ? AND run_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`, sessionID, runID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]activity.Event, 0)
	for rows.Next() {
		ev, err := scanActivityEvent(rows)
		if err != nil {
			return nil, err
		}
		ev.SessionID = activity.SessionRef(ev.SessionID)
		out = append(out, ev)
	}
	return out, rows.Err()
}
