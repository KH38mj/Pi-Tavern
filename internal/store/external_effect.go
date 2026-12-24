package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

// externalEffectSchema is installed by the mainline migration. Rows track one
// host-dispatched external side effect keyed by (session_id, run_id, call_id).
// Only a digest of the normalized tool name and arguments is stored, never raw
// arguments, results, paths or secrets. Deleting a session removes its rows.
const externalEffectSchema = `
CREATE TABLE IF NOT EXISTS external_effect (
 session_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 call_id TEXT NOT NULL,
 external_op_id TEXT NOT NULL UNIQUE,
 intent_digest TEXT NOT NULL,
 user_turn_id INTEGER NOT NULL DEFAULT 0 CHECK(user_turn_id >= 0),
 status TEXT NOT NULL CHECK(status IN ('pending','confirmed','unknown')),
 created_at INTEGER NOT NULL CHECK(created_at > 0),
 finished_at INTEGER NOT NULL DEFAULT 0 CHECK(finished_at >= 0),
 PRIMARY KEY (session_id, run_id, call_id)
);
CREATE INDEX IF NOT EXISTS idx_external_effect_intent ON external_effect(session_id, intent_digest, status);
CREATE INDEX IF NOT EXISTS idx_external_effect_run ON external_effect(session_id, run_id, status);
CREATE TRIGGER IF NOT EXISTS external_effect_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM external_effect WHERE session_id = OLD.id;
END;
`

var (
	ErrExternalEffectEphemeral  = errors.New("external effect: ephemeral session is never persisted")
	ErrExternalEffectReplay     = fmt.Errorf("external effect replay: %w", activity.ErrExternalReplay)
	ErrExternalEffectTransition = errors.New("external effect: invalid state transition")
	ErrExternalEffectInvalid    = errors.New("external effect: invalid input")
)

func newExternalOpID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "ext_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("ext_%d", time.Now().UnixNano())
}

// externalEffectIntent digests the trimmed tool name and canonical JSON of the
// arguments so key order and parameter spelling do not bypass replay checks.
func externalEffectIntent(tool string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("%w: arguments are not serializable", ErrExternalEffectInvalid)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		return "", fmt.Errorf("%w: arguments are not serializable", ErrExternalEffectInvalid)
	}
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("%w: arguments are not serializable", ErrExternalEffectInvalid)
	}
	sum := sha256.Sum256(append([]byte(strings.TrimSpace(tool)+"\x00"), canonical...))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// BeginExternalEffect records the dispatch intent before a tool touches an
// external service. It returns an opaque operation ID that receipts and restart
// recovery reference. The same run+call is never dispatched twice, and an
// unresolved or same-user-turn confirmed intent cannot be replayed across runs.
func (s *Store) BeginExternalEffect(ctx context.Context, sid, runID, callID, tool string, args map[string]any) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sid, runID, callID, tool = strings.TrimSpace(sid), strings.TrimSpace(runID), strings.TrimSpace(callID), strings.TrimSpace(tool)
	if sid == "" || runID == "" || callID == "" || tool == "" {
		return "", fmt.Errorf("%w: session, run, call and tool are required", ErrExternalEffectInvalid)
	}
	if IsEphemeralSession(sid) {
		return "", ErrExternalEffectEphemeral
	}
	intent, err := externalEffectIntent(tool, args)
	if err != nil {
		return "", err
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id=?`, sid).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: session not found", ErrExternalEffectInvalid)
	}
	if err != nil {
		return "", err
	}
	var owner, status string
	err = tx.QueryRowContext(ctx, `SELECT session_id, status FROM turn_transactions WHERE run_id=?`, runID).Scan(&owner, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: run not found", ErrExternalEffectInvalid)
	}
	if err != nil {
		return "", err
	}
	if owner != sid || status != "staging" {
		return "", fmt.Errorf("%w: run is not staging for this session", ErrExternalEffectInvalid)
	}
	var lastUser int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM turns WHERE session_id=? AND role='user'`, sid).Scan(&lastUser); err != nil {
		return "", err
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM external_effect WHERE session_id=? AND run_id=? AND call_id=?`, sid, runID, toolActivityCallID(callID)).Scan(&exists)
	if err == nil {
		return "", fmt.Errorf("%w: run and call already dispatched", ErrExternalEffectReplay)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM external_effect WHERE session_id=? AND intent_digest=? AND status IN ('pending','unknown') LIMIT 1`, sid, intent).Scan(&exists)
	if err == nil {
		return "", fmt.Errorf("%w: intent is still pending or unknown", ErrExternalEffectReplay)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM external_effect WHERE session_id=? AND intent_digest=? AND status='confirmed' AND user_turn_id=? LIMIT 1`, sid, intent, lastUser).Scan(&exists)
	if err == nil {
		return "", fmt.Errorf("%w: intent already confirmed in this user turn", ErrExternalEffectReplay)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	opID := newExternalOpID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO external_effect(session_id,run_id,call_id,external_op_id,intent_digest,user_turn_id,status,created_at,finished_at) VALUES(?,?,?,?,?,?,'pending',?,0)`,
		sid, runID, toolActivityCallID(callID), opID, intent, lastUser, time.Now().UnixMilli()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return opID, nil
}

// FinishExternalEffect settles a pending dispatch exactly once. Confirmed means
// the external service reported success; unknown covers lost or unverifiable
// receipts and is also used for leftover pending rows after a restart.
func (s *Store) FinishExternalEffect(ctx context.Context, sid, runID, callID string, confirmed bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sid, runID, callID = strings.TrimSpace(sid), strings.TrimSpace(runID), strings.TrimSpace(callID)
	if sid == "" || runID == "" || callID == "" {
		return fmt.Errorf("%w: session, run and call are required", ErrExternalEffectInvalid)
	}
	if IsEphemeralSession(sid) {
		return ErrExternalEffectEphemeral
	}
	target := "unknown"
	if confirmed {
		target = "confirmed"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE external_effect SET status=?, finished_at=? WHERE session_id=? AND run_id=? AND call_id=? AND status='pending'`,
		target, time.Now().UnixMilli(), sid, runID, toolActivityCallID(callID))
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var status string
		err = tx.QueryRowContext(ctx, `SELECT status FROM external_effect WHERE session_id=? AND run_id=? AND call_id=?`, sid, runID, toolActivityCallID(callID)).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no pending dispatch for run and call", ErrExternalEffectInvalid)
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: external op is already %s", ErrExternalEffectTransition, status)
	}
	return tx.Commit()
}

// recoverExternalEffects runs inside the mainline restart transaction. Any
// dispatch that was still pending when the process stopped has an unknowable
// external outcome, so it becomes unknown and is never replayed automatically.
func interruptExternalEffects(ctx context.Context, tx *sql.Tx, sid, runID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE external_effect SET status='unknown',finished_at=? WHERE session_id=? AND run_id=? AND status='pending'`, time.Now().UnixMilli(), sid, runID)
	return err
}

func recoverExternalEffects(ctx context.Context, tx *sql.Tx) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return fmt.Errorf("%w: restart transaction is required", ErrExternalEffectInvalid)
	}
	_, err := tx.ExecContext(ctx, `UPDATE external_effect SET status='unknown', finished_at=? WHERE status='pending'`, time.Now().UnixMilli())
	return err
}

// ExternalEffectCounts reports the per-run receipt states. Ephemeral sessions
// are never persisted and therefore always report zero counts.
func (s *Store) ExternalEffectCounts(ctx context.Context, sid, runID string) (pending, confirmed, unknown int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sid, runID = strings.TrimSpace(sid), strings.TrimSpace(runID)
	if sid == "" || IsEphemeralSession(sid) {
		return 0, 0, 0, nil
	}
	var p, c, u int64
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(status='pending'),0), COALESCE(SUM(status='confirmed'),0), COALESCE(SUM(status='unknown'),0) FROM external_effect WHERE session_id=? AND run_id=?`, sid, runID).Scan(&p, &c, &u)
	if err != nil {
		return 0, 0, 0, err
	}
	return int(p), int(c), int(u), nil
}
