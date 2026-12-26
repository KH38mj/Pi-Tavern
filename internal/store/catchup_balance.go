package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrCatchupPending blocks new work without losing the ability to revoke.
var ErrCatchupPending = fmt.Errorf("%w: unresolved pending batch", ErrCatchupDenied)

// CatchupBalance is the read-only precheck before planning new catchup work.
// It re-reads the stored grant and only reports the real remaining quota when
// the supplied snapshot exactly matches the stored authorization, that
// authorization is still active, and no batch is left pending. It never
// writes, and ephemeral, cross-session, unknown, revoked, expired, changed, or
// pending grants are denied with ErrCatchupDenied.
func (s *Store) CatchupBalance(ctx context.Context, g CatchupGrant) (remainingCalls, remainingInput int, err error) {
	g, err = normalizeCatchupGrant(g)
	if err != nil {
		return 0, 0, err
	}
	if IsEphemeralSession(g.SessionID) {
		return 0, 0, catchupEphemeralDenied("balance")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	row, found, err := getCatchupGrantRowTx(ctx, tx, g.ID)
	if err != nil {
		return 0, 0, err
	}
	deny := func(reason string) error {
		return fmt.Errorf("%w: %s", ErrCatchupDenied, reason)
	}
	switch {
	case !found:
		return 0, 0, deny("unknown grant")
	case row.SessionID != g.SessionID:
		return 0, 0, deny("grant belongs to another session")
	case row.CatchupGrant != g:
		return 0, 0, deny("grant snapshot changed")
	case row.Revoked != 0:
		return 0, 0, deny("grant revoked")
	case time.Now().UnixMilli() >= row.ExpiresAt:
		return 0, 0, deny("grant expired")
	}
	var pending int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM catchup_charges ch JOIN usage_attempts ua
		ON ua.session_id = ch.session_id AND ua.run_id = ch.run_id AND ua.attempt = 1
		WHERE ch.grant_id = ? AND ua.status = 'pending' LIMIT 1`, g.ID).Scan(&pending)
	if err == nil {
		return 0, 0, ErrCatchupPending
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}
	return row.Calls - row.CallsUsed, row.TotalInput - row.InputUsed, nil
}

// ActiveCatchupGrant returns the latest non-revoked CatchupGrant for sessionID
// matching scope (including grants whose quota is exhausted or expired, so
// callers enforce quota via CatchupBalance and never bypass it). Returns
// (zero, false, nil) when the session is ephemeral or has no non-revoked grant
// for the given scope.
func (s *Store) ActiveCatchupGrant(ctx context.Context, sessionID, scope string) (CatchupGrant, bool, error) {
	if IsEphemeralSession(sessionID) || sessionID == "" || scope == "" {
		return CatchupGrant{}, false, nil
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, session_id, scope, epoch, expires_at, calls, total_input, batch_input, batch_output
		FROM catchup_grants
		WHERE session_id = ? AND scope = ? AND revoked = 0
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	`, sessionID, scope)
	var g CatchupGrant
	err := row.Scan(&g.ID, &g.SessionID, &g.Scope, &g.Epoch, &g.ExpiresAt, &g.Calls, &g.TotalInput, &g.BatchInput, &g.BatchOutput)
	if errors.Is(err, sql.ErrNoRows) {
		return CatchupGrant{}, false, nil
	}
	if err != nil {
		return CatchupGrant{}, false, err
	}
	return g, true, nil
}

// checkCatchupCommitTx is the commit-time recheck for a reserved catchup batch
// inside the caller's transaction. It requires the grant to still be active
// and bound to the charge's session, scope and epoch, the reserved charge row
// to match every identity and quota field exactly, and the charge's rollup
// usage attempt (attempt=1) to be terminal success. Exhausted quota counters
// are not a blocker so the batch that consumes the last call can commit. It
// never writes; failures return ErrCatchupDenied.
func checkCatchupCommitTx(ctx context.Context, tx *sql.Tx, c CatchupCharge) error {
	c, err := normalizeCatchupCharge(c)
	if err != nil {
		return err
	}
	if IsEphemeralSession(c.SessionID) {
		return catchupEphemeralDenied("commit")
	}
	deny := func(reason string) error {
		return fmt.Errorf("%w: %s", ErrCatchupDenied, reason)
	}
	row, found, err := getCatchupGrantRowTx(ctx, tx, c.GrantID)
	if err != nil {
		return err
	}
	switch {
	case !found:
		return deny("unknown grant")
	case row.SessionID != c.SessionID:
		return deny("grant belongs to another session")
	case row.Revoked != 0:
		return deny("grant revoked")
	case time.Now().UnixMilli() >= row.ExpiresAt:
		return deny("grant expired")
	case row.Epoch != c.Epoch:
		return deny("grant epoch changed")
	case row.Scope != c.Scope:
		return deny("scope fingerprint changed")
	}
	var (
		grantID, scope, runID string
		epoch                 int64
		tier, input, output   int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT grant_id, scope, epoch, run_id, tier, input_tokens, output_tokens
		FROM catchup_charges WHERE session_id = ? AND operation_id = ? AND batch_no = ?
	`, c.SessionID, c.OperationID, c.BatchNo).Scan(&grantID, &scope, &epoch, &runID, &tier, &input, &output)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("reserved charge not found")
	}
	if err != nil {
		return err
	}
	if grantID != c.GrantID || scope != c.Scope || epoch != c.Epoch || runID != c.RunID ||
		tier != c.Tier || input != c.Input || output != c.Output {
		return deny("reserved charge mismatch")
	}
	var (
		attempt           int
		purpose, protocol string
		status            string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT attempt, purpose, status, protocol FROM usage_attempts
		WHERE session_id = ? AND run_id = ? AND attempt = 1
	`, c.SessionID, c.RunID).Scan(&attempt, &purpose, &status, &protocol)
	if errors.Is(err, sql.ErrNoRows) {
		return deny("rollup usage attempt not found")
	}
	if err != nil {
		return err
	}
	if protocol != c.Protocol || attempt != 1 || purpose != "rollup" || status != "success" {
		return deny("rollup usage attempt not successful")
	}
	return nil
}

// Keep the single-use receipt even if a later edit invalidates its summary.
const catchupResultSchema = `
CREATE TABLE IF NOT EXISTS catchup_results (
 run_id TEXT PRIMARY KEY REFERENCES catchup_charges(run_id) ON DELETE CASCADE
);
CREATE TRIGGER IF NOT EXISTS catchup_result_cleanup AFTER DELETE ON catchup_charges BEGIN
 DELETE FROM catchup_results WHERE run_id=OLD.run_id;
END;`

// Called with the writer lock held. Source validation and summary persistence
// must share this transaction, so an interrupted commit consumes no receipt.
func consumeCatchupTx(ctx context.Context, tx *sql.Tx, sid string, tier int, c CatchupCharge) error {
	if c.SessionID != sid || c.Tier != tier {
		return ErrCatchupDenied
	}
	if err := checkCatchupPath(ctx, tx, sid); err != nil {
		return err
	}
	if err := checkCatchupCommitTx(ctx, tx, c); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO catchup_results(run_id) VALUES(?) ON CONFLICT(run_id) DO NOTHING`, c.RunID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrCatchupDenied
	}
	return nil
}
