package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

const storyActivitySourceVersion = "v1"

// storyActivityReadyTx reports whether the mainline-installed activity schema
// exists. Until that migration runs, formal turn transactions keep working
// without activity rows; tests install activitySchema explicitly.
func storyActivityReadyTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type='table' AND name='activity'`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func storyOperationID(runID string) string {
	return "story:" + runID
}

func newStoryActivityEvent(sessionID, runID string, action activity.Action, result activity.ResultClass, turnID int64, candidateID string, now int64, ended bool) activity.Event {
	ev := activity.Event{
		SessionID:       sessionID,
		RunID:           runID,
		OperationID:     storyOperationID(runID),
		TurnID:          turnID,
		CandidateID:     candidateID,
		SourceKind:      activity.SourceHost,
		SourceVersion:   storyActivitySourceVersion,
		PermissionClass: activity.PermissionWrite,
		Action:          action,
		ResultClass:     result,
		StartedAt:       now,
	}
	if ended {
		ev.EndedAt = now
	}
	return ev
}

// appendStoryStage records staging inside BeginTurnTransaction's transaction.
// The reply turn and candidate do not exist yet, so the target stays unbound.
func appendStoryStage(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	if IsEphemeralSession(sessionID) {
		return nil
	}
	ready, err := storyActivityReadyTx(ctx, tx)
	if err != nil || !ready {
		return err
	}
	now := time.Now().UnixMilli()
	return appendActivityTx(ctx, tx, newStoryActivityEvent(sessionID, runID, activity.ActionStage, activity.ResultStaging, 0, "", now, false))
}

// appendStoryCommitForTurn binds the run to the newly committed reply turn and
// the candidate selected by its swipe slot, then records story.commit.
func appendStoryCommitForTurn(ctx context.Context, tx *sql.Tx, sessionID, runID string, turnID int64, slot int) error {
	if IsEphemeralSession(sessionID) {
		return nil
	}
	ready, err := storyActivityReadyTx(ctx, tx)
	if err != nil || !ready {
		return err
	}
	var candidateID string
	err = tx.QueryRowContext(ctx, `SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?`, sessionID, turnID, slot).Scan(&candidateID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: selected story candidate is missing", activity.ErrInvalidShape)
	}
	if err != nil {
		return err
	}
	return appendStoryCommit(ctx, tx, sessionID, runID, turnID, candidateID)
}

func appendStoryCommit(ctx context.Context, tx *sql.Tx, sessionID, runID string, turnID int64, candidateID string) error {
	if IsEphemeralSession(sessionID) {
		return nil
	}
	if turnID <= 0 || candidateID == "" {
		return fmt.Errorf("%w: story commit requires a real turnId and candidateId", activity.ErrInvalidShape)
	}
	ready, err := storyActivityReadyTx(ctx, tx)
	if err != nil || !ready {
		return err
	}
	now := time.Now().UnixMilli()
	return appendActivityTx(ctx, tx, newStoryActivityEvent(sessionID, runID, activity.ActionCommit, activity.ResultCommitted, turnID, candidateID, now, true))
}

// appendStoryRevoke appends story.revoke for a staged run and is safe to call
// repeatedly from RevokeTurnTransaction or startup recovery. Legacy runs that
// never recorded story.stage are left untouched for the mainline migration.
func appendStoryRevoke(ctx context.Context, tx *sql.Tx, sid, runID string) error {
	if IsEphemeralSession(sid) {
		return nil
	}
	ready, err := storyActivityReadyTx(ctx, tx)
	if err != nil || !ready {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT action, turn_id, candidate_id FROM activity WHERE session_id=? AND run_id=? AND action IN ('story.stage','story.commit','story.reject','story.revoke') ORDER BY seq ASC`, sid, runID)
	if err != nil {
		return err
	}
	var (
		hasStage, terminal bool
		turnID             int64
		candidateID        string
	)
	for rows.Next() {
		var action, candidate string
		var turn int64
		if err := rows.Scan(&action, &turn, &candidate); err != nil {
			_ = rows.Close()
			return err
		}
		switch activity.Action(action) {
		case activity.ActionStage:
			hasStage = true
			if turn != 0 {
				turnID, candidateID = turn, candidate
			}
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
	now := time.Now().UnixMilli()
	return appendActivityTx(ctx, tx, newStoryActivityEvent(sid, runID, activity.ActionRevoke, activity.ResultRevoked, turnID, candidateID, now, true))
}
