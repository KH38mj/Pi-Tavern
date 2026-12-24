package store

import (
	"context"
	"database/sql"
)

// guardWorldEventsAtOrAfterTx rejects archive rewrites that would invalidate
// already recorded world events on the target floor or any later floor.
func guardWorldEventsAtOrAfterTx(ctx context.Context, tx *sql.Tx, sessionID string, turnID int64) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM world_event WHERE session_id=? AND turn_id>=?)`, sessionID, turnID).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return ErrHistoricalSwipeNeedsFork
	}
	return nil
}

// copyWorldPrefixTx copies the source session's world journal up to the fork
// cutoff with fresh turn/candidate identities. Sessions without events in the
// prefix keep their prior fork behavior unchanged.
func copyWorldPrefixTx(ctx context.Context, tx *sql.Tx, srcSessionID, dst string, through int64, turns map[int64]int64) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM world_event WHERE session_id=? AND (?=0 OR turn_id<=?))`, srcSessionID, through, through).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	src, err := readWorldLedger(ctx, tx, srcSessionID, through)
	if err != nil {
		return err
	}
	return copyWorldTx(ctx, tx, src, dst, turns)
}
