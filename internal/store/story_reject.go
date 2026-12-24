package store

import (
	"context"
	"database/sql"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

const storyRejectConflictDetail = "version conflict"

// rejectStoryCommitTx atomically records a version-conflict rejection and
// closes the staged turn transaction as revoked. It must only be called while
// the transaction contains no business writes, so committing the rejection
// rows cannot leak a partial reply.
func rejectStoryCommitTx(ctx context.Context, tx *sql.Tx, turn *TurnTransaction, now int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE turn_transactions SET status='revoked',reason=?,revoked_at=?,updated_at=? WHERE run_id=? AND session_id=? AND status='staging'`,
		storyRejectConflictDetail, now, now, turn.RunID, turn.SessionID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrTurnRevoked
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		turn.RunID, turn.SessionID, "", "", "commit_rejected", 0, storyRejectConflictDetail, now); err != nil {
		return err
	}
	if err := interruptExternalEffects(ctx, tx, turn.SessionID, turn.RunID); err != nil {
		return err
	}
	if err := interruptLocalToolsTx(ctx, tx, turn.SessionID, turn.RunID, activity.ResultRevoked, now); err != nil {
		return err
	}
	if err := appendStoryReject(ctx, tx, turn.SessionID, turn.RunID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	turn.Status = "revoked"
	turn.Reason = storyRejectConflictDetail
	turn.RevokedAt = now
	turn.UpdatedAt = now
	return nil
}

// appendStoryReject appends at most one revision-conflict rejection for a
// staged run. Legacy runs without stage and already-terminal runs are skipped
// so later Revoke calls or startup recovery cannot duplicate the outcome.
func appendStoryReject(ctx context.Context, tx *sql.Tx, sessionID, runID string, now int64) error {
	if IsEphemeralSession(sessionID) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT action FROM activity WHERE session_id=? AND run_id=? AND action IN ('story.stage','story.commit','story.reject','story.revoke') ORDER BY seq ASC`, sessionID, runID)
	if err != nil {
		return err
	}
	var hasStage, terminal bool
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			_ = rows.Close()
			return err
		}
		switch activity.Action(action) {
		case activity.ActionStage:
			hasStage = true
		case activity.ActionCommit, activity.ActionReject, activity.ActionRevoke:
			terminal = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if !hasStage || terminal {
		return nil
	}
	return appendActivityTx(ctx, tx, newStoryActivityEvent(sessionID, runID, activity.ActionReject, activity.ResultRevisionConflict, 0, "", now, true))
}
