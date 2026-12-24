package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrCatchupDenied reports a rejected catchup grant or quota reservation. No
// partial charge, usage row, or counter change is left behind on rejection.
var ErrCatchupDenied = errors.New("catchup quota denied")

// catchupQuotaSchema is installed by the mainline migration. It keeps catchup
// grants and per-batch charges inside SQLite so calls and input quota survive
// restarts, pending batches stay occupied as unknown cost, concurrent writers
// share one quota, and quota counters can never be reset or widened.
const catchupQuotaSchema = `
CREATE TABLE IF NOT EXISTS catchup_grants (
 id TEXT PRIMARY KEY CHECK(id<>''),
 session_id TEXT NOT NULL CHECK(session_id<>''),
 scope TEXT NOT NULL CHECK(scope<>''),
 epoch INTEGER NOT NULL CHECK(epoch>=1),
 expires_at INTEGER NOT NULL CHECK(expires_at>0),
 calls INTEGER NOT NULL CHECK(calls>=0),
 total_input INTEGER NOT NULL CHECK(total_input>=0),
 batch_input INTEGER NOT NULL CHECK(batch_input>=0),
 batch_output INTEGER NOT NULL CHECK(batch_output>=0),
 calls_used INTEGER NOT NULL DEFAULT 0 CHECK(calls_used>=0 AND calls_used<=calls),
 input_used INTEGER NOT NULL DEFAULT 0 CHECK(input_used>=0 AND input_used<=total_input),
 revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN (0,1)),
 created_at INTEGER NOT NULL CHECK(created_at>=0)
);
CREATE TRIGGER IF NOT EXISTS catchup_change_config AFTER UPDATE OF value ON app_settings WHEN NEW.key='main' AND OLD.value<>NEW.value BEGIN
 UPDATE catchup_grants SET revoked=1 WHERE revoked=0;
END;
CREATE TABLE IF NOT EXISTS catchup_charges (
 session_id TEXT NOT NULL CHECK(session_id<>''),
 operation_id TEXT NOT NULL CHECK(operation_id<>''),
 batch_no INTEGER NOT NULL CHECK(batch_no>=1),
 grant_id TEXT NOT NULL CHECK(grant_id<>''),
 scope TEXT NOT NULL CHECK(scope<>''),
 epoch INTEGER NOT NULL CHECK(epoch>=1),
 run_id TEXT NOT NULL CHECK(run_id<>'') UNIQUE,
 tier INTEGER NOT NULL CHECK(tier IN (1,2)),
 input_tokens INTEGER NOT NULL CHECK(input_tokens>0),
 output_tokens INTEGER NOT NULL CHECK(output_tokens>=0),
 created_at INTEGER NOT NULL CHECK(created_at>=0),
 PRIMARY KEY (session_id, operation_id, batch_no)
);
CREATE INDEX IF NOT EXISTS idx_catchup_charges_grant ON catchup_charges(grant_id);
CREATE TRIGGER IF NOT EXISTS catchup_grant_immutable BEFORE UPDATE ON catchup_grants
WHEN NEW.id<>OLD.id OR NEW.session_id<>OLD.session_id OR NEW.scope<>OLD.scope
 OR NEW.epoch<>OLD.epoch OR NEW.expires_at<>OLD.expires_at
 OR NEW.calls<>OLD.calls OR NEW.total_input<>OLD.total_input
 OR NEW.batch_input<>OLD.batch_input OR NEW.batch_output<>OLD.batch_output
 OR NEW.created_at<>OLD.created_at
 OR NEW.calls_used<OLD.calls_used OR NEW.input_used<OLD.input_used
 OR (OLD.revoked=1 AND NEW.revoked<>1) BEGIN
 SELECT RAISE(ABORT, 'catchup grant terms and used quota are immutable');
END;
CREATE TRIGGER IF NOT EXISTS catchup_grant_delete_guard BEFORE DELETE ON catchup_grants
WHEN EXISTS (SELECT 1 FROM catchup_charges WHERE grant_id=OLD.id) BEGIN
 SELECT RAISE(ABORT, 'catchup grant still has charges');
END;
CREATE TRIGGER IF NOT EXISTS catchup_charge_immutable BEFORE UPDATE ON catchup_charges BEGIN
 SELECT RAISE(ABORT, 'catchup charge is immutable');
END;
CREATE TRIGGER IF NOT EXISTS catchup_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM usage_attempts WHERE session_id=OLD.id AND run_id IN (SELECT run_id FROM catchup_charges WHERE session_id=OLD.id);
 DELETE FROM catchup_charges WHERE session_id=OLD.id;
 DELETE FROM catchup_grants WHERE session_id=OLD.id;
END;
`

// CatchupGrant is one host-validated catchup authorization: a shared quota for
// one session until expiry. Scope is an opaque host fingerprint covering the
// full request scope; the store only compares it for equality. Epoch rejects
// stale reservations and ExpiresAt is Unix milliseconds.
type CatchupGrant struct {
	ID, SessionID, Scope    string
	Epoch, ExpiresAt        int64
	Calls, TotalInput       int
	BatchInput, BatchOutput int
}

// CatchupCharge is one batch dispatch attempt: tier 1 or 2, unique
// (SessionID, OperationID, BatchNo), with its own RunID recorded as the
// rollup pending usage attempt (attempt=1). Input is the per-call input budget
// charged atomically; Output is checked against the grant's BatchOutput cap.
type CatchupCharge struct {
	GrantID, SessionID, Scope, OperationID, RunID, Protocol string
	Epoch                                                   int64
	BatchNo, Tier, Input, Output                            int
}

func normalizeCatchupGrant(g CatchupGrant) (CatchupGrant, error) {
	g.ID = strings.TrimSpace(g.ID)
	g.SessionID = strings.TrimSpace(g.SessionID)
	if g.ID == "" || g.SessionID == "" {
		return CatchupGrant{}, errors.New("catchup: grant id and session id are required")
	}
	if strings.TrimSpace(g.Scope) == "" {
		return CatchupGrant{}, errors.New("catchup: scope fingerprint is required")
	}
	if g.Epoch < 1 {
		return CatchupGrant{}, fmt.Errorf("catchup: epoch must be >= 1, got %d", g.Epoch)
	}
	if g.ExpiresAt <= 0 {
		return CatchupGrant{}, fmt.Errorf("catchup: expiresAt must be positive, got %d", g.ExpiresAt)
	}
	if g.Calls < 0 || g.TotalInput < 0 || g.BatchInput < 0 || g.BatchOutput < 0 {
		return CatchupGrant{}, fmt.Errorf("catchup: quotas must not be negative, got calls=%d totalInput=%d batchInput=%d batchOutput=%d",
			g.Calls, g.TotalInput, g.BatchInput, g.BatchOutput)
	}
	return g, nil
}

func normalizeCatchupCharge(c CatchupCharge) (CatchupCharge, error) {
	c.GrantID = strings.TrimSpace(c.GrantID)
	c.SessionID = strings.TrimSpace(c.SessionID)
	c.OperationID = strings.TrimSpace(c.OperationID)
	c.RunID = strings.TrimSpace(c.RunID)
	c.Protocol = strings.TrimSpace(c.Protocol)
	if c.GrantID == "" || c.SessionID == "" || c.OperationID == "" || c.RunID == "" {
		return CatchupCharge{}, errors.New("catchup: grant, session, operation and run ids are required")
	}
	if strings.TrimSpace(c.Scope) == "" {
		return CatchupCharge{}, errors.New("catchup: scope fingerprint is required")
	}
	if !slices.Contains(usageProtocols, c.Protocol) {
		return CatchupCharge{}, fmt.Errorf("catchup: unexpected protocol %q", c.Protocol)
	}
	if c.Epoch < 1 {
		return CatchupCharge{}, fmt.Errorf("catchup: epoch must be >= 1, got %d", c.Epoch)
	}
	if c.BatchNo < 1 {
		return CatchupCharge{}, fmt.Errorf("catchup: batch number must be >= 1, got %d", c.BatchNo)
	}
	if c.Tier != 1 && c.Tier != 2 {
		return CatchupCharge{}, fmt.Errorf("catchup: tier must be 1 or 2, got %d", c.Tier)
	}
	if c.Input <= 0 {
		return CatchupCharge{}, fmt.Errorf("catchup: input budget must be positive, got %d", c.Input)
	}
	if c.Output < 0 {
		return CatchupCharge{}, fmt.Errorf("catchup: output cap must not be negative, got %d", c.Output)
	}
	return c, nil
}

type catchupGrantRow struct {
	CatchupGrant
	CallsUsed, InputUsed int
	Revoked              int
	CreatedAt            int64
}

func getCatchupGrantRowTx(ctx context.Context, tx *sql.Tx, id string) (catchupGrantRow, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, session_id, scope, epoch, expires_at, calls, total_input, batch_input, batch_output,
		       calls_used, input_used, revoked, created_at
		FROM catchup_grants WHERE id = ?
	`, id)
	var r catchupGrantRow
	err := row.Scan(&r.ID, &r.SessionID, &r.Scope, &r.Epoch, &r.ExpiresAt, &r.Calls, &r.TotalInput,
		&r.BatchInput, &r.BatchOutput, &r.CallsUsed, &r.InputUsed, &r.Revoked, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return catchupGrantRow{}, false, nil
	}
	if err != nil {
		return catchupGrantRow{}, false, err
	}
	return r, true, nil
}

func catchupEphemeralDenied(action string) error {
	return fmt.Errorf("%w: %s refuses ephemeral sessions", ErrCatchupDenied, action)
}

// PutCatchupGrant stores a new grant for a persisted, non-ephemeral session.
// Repeating an identical unused grant is idempotent; an existing grant is
// never overwritten once used, revoked, or issued with different terms.
func (s *Store) PutCatchupGrant(ctx context.Context, g CatchupGrant) error {
	g, err := normalizeCatchupGrant(g)
	if err != nil {
		return err
	}
	if IsEphemeralSession(g.SessionID) {
		return catchupEphemeralDenied("put grant")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, g.SessionID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: unknown session", ErrCatchupDenied)
		}
		return err
	}
	existing, ok, err := getCatchupGrantRowTx(ctx, tx, g.ID)
	if err != nil {
		return err
	}
	if ok {
		if existing.CatchupGrant != g {
			return fmt.Errorf("%w: grant %q already exists with different terms", ErrCatchupDenied, g.ID)
		}
		if existing.Revoked != 0 || existing.CallsUsed > 0 || existing.InputUsed > 0 {
			return fmt.Errorf("%w: grant %q is already used or revoked", ErrCatchupDenied, g.ID)
		}
		var charges int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id = ?`, g.ID).Scan(&charges); err != nil {
			return err
		}
		if charges > 0 {
			return fmt.Errorf("%w: grant %q is already charged", ErrCatchupDenied, g.ID)
		}
		return tx.Commit()
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO catchup_grants (id, session_id, scope, epoch, expires_at, calls, total_input, batch_input, batch_output, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, g.ID, g.SessionID, g.Scope, g.Epoch, g.ExpiresAt, g.Calls, g.TotalInput, g.BatchInput, g.BatchOutput, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeCatchupGrant permanently revokes a grant for its own session. Revoking
// an already revoked grant is a no-op; a missing or cross-session grant is
// denied.
func (s *Store) RevokeCatchupGrant(ctx context.Context, sid, id string) error {
	sid = strings.TrimSpace(sid)
	id = strings.TrimSpace(id)
	if sid == "" || id == "" {
		return errors.New("catchup: session id and grant id are required")
	}
	if IsEphemeralSession(sid) {
		return catchupEphemeralDenied("revoke grant")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	row, found, err := getCatchupGrantRowTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if !found || row.SessionID != sid {
		return fmt.Errorf("%w: grant %q not found for session", ErrCatchupDenied, id)
	}
	if row.Revoked == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE catchup_grants SET revoked = 1 WHERE id = ? AND session_id = ?`, id, sid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const reserveCatchupSQL = `
UPDATE catchup_grants SET calls_used = calls_used + 1, input_used = input_used + ?
WHERE id = ? AND session_id = ? AND scope = ? AND epoch = ? AND revoked = 0
 AND expires_at > ?
 AND calls_used + 1 <= calls
 AND input_used + ? <= total_input
 AND ? <= batch_input AND ? <= batch_output
 AND NOT EXISTS (SELECT 1 FROM catchup_charges WHERE session_id = ? AND operation_id = ? AND batch_no = ?)
 AND NOT EXISTS (SELECT 1 FROM catchup_charges WHERE run_id = ?)
 AND NOT EXISTS (SELECT 1 FROM usage_attempts WHERE run_id = ?)
 AND NOT EXISTS (SELECT 1 FROM catchup_charges ch JOIN usage_attempts ua
  ON ua.session_id = ch.session_id AND ua.run_id = ch.run_id AND ua.attempt = 1
  WHERE ch.grant_id = ? AND ua.status = 'pending')`

// ReserveCatchup atomically consumes one call and Input tokens from the grant
// and records the batch as a rollup pending usage attempt (attempt=1) in the
// same transaction. Any rejection or write failure leaves no partial change.
// Identical or differing replay of an operation batch is always denied so a
// batch can never be dispatched a second time.
func (s *Store) ReserveCatchup(ctx context.Context, c CatchupCharge) error {
	c, err := normalizeCatchupCharge(c)
	if err != nil {
		return err
	}
	if IsEphemeralSession(c.SessionID) {
		return catchupEphemeralDenied("reserve")
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, reserveCatchupSQL,
		c.Input, c.GrantID, c.SessionID, c.Scope, c.Epoch, now,
		c.Input, c.Input, c.Output,
		c.SessionID, c.OperationID, c.BatchNo, c.RunID, c.RunID, c.GrantID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if err := checkCatchupPath(ctx, tx, c.SessionID); err != nil {
		return err
	}
	if affected != 1 {
		return classifyCatchupReserveTx(ctx, tx, c, now)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO catchup_charges (session_id, operation_id, batch_no, grant_id, scope, epoch, run_id, tier, input_tokens, output_tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, c.SessionID, c.OperationID, c.BatchNo, c.GrantID, c.Scope, c.Epoch, c.RunID, c.Tier, c.Input, c.Output, now); err != nil {
		return err
	}
	attempt, err := normalizeUsageAttempt(c.SessionID, UsageAttempt{
		RunID: c.RunID, Attempt: 1, Purpose: "rollup", Protocol: c.Protocol, Status: "pending",
		Estimate: c.Input, CreatedAt: now,
	})
	if err != nil {
		return err
	}
	if err := insertUsageAttemptTx(ctx, tx, c.SessionID, attempt); err != nil {
		return err
	}
	return tx.Commit()
}

// classifyCatchupReserveTx reports why the atomic reservation update matched no
// row, without changing any counter or writing any usage row.
func classifyCatchupReserveTx(ctx context.Context, tx *sql.Tx, c CatchupCharge, now int64) error {
	row, found, err := getCatchupGrantRowTx(ctx, tx, c.GrantID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: unknown grant %q", ErrCatchupDenied, c.GrantID)
	}
	deny := func(reason string) error {
		return fmt.Errorf("%w: %s", ErrCatchupDenied, reason)
	}
	switch {
	case row.SessionID != c.SessionID:
		return deny("grant belongs to another session")
	case row.Revoked != 0:
		return deny("grant revoked")
	case now >= row.ExpiresAt:
		return deny("grant expired")
	case row.Epoch != c.Epoch:
		return deny("grant epoch changed")
	case row.Scope != c.Scope:
		return deny("scope fingerprint changed")
	case c.Input > row.BatchInput:
		return deny("batch input exceeds grant limit")
	case c.Output > row.BatchOutput:
		return deny("batch output exceeds grant limit")
	case row.CallsUsed+1 > row.Calls:
		return deny("call quota exhausted")
	case row.InputUsed+c.Input > row.TotalInput:
		return deny("input quota exhausted")
	}
	checks := []struct {
		reason string
		query  string
		args   []any
	}{
		{"operation batch already charged", `SELECT 1 FROM catchup_charges WHERE session_id = ? AND operation_id = ? AND batch_no = ? LIMIT 1`,
			[]any{c.SessionID, c.OperationID, c.BatchNo}},
		{"run already charged", `SELECT 1 FROM catchup_charges WHERE run_id = ? LIMIT 1`, []any{c.RunID}},
		{"run already used", `SELECT 1 FROM usage_attempts WHERE run_id = ? LIMIT 1`, []any{c.RunID}},
		{"unresolved pending batch", `SELECT 1 FROM catchup_charges ch JOIN usage_attempts ua
 ON ua.session_id = ch.session_id AND ua.run_id = ch.run_id AND ua.attempt = 1
 WHERE ch.grant_id = ? AND ua.status = 'pending' LIMIT 1`, []any{c.GrantID}},
	}
	for _, check := range checks {
		var one int
		err := tx.QueryRowContext(ctx, check.query, check.args...).Scan(&one)
		if err == nil {
			return deny(check.reason)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return deny("reservation conditions not met")
}
