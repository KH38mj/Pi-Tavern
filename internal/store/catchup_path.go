package store

import (
	"context"
	"database/sql"
	"slices"
)

type catchupPathKey struct{}
type catchupPath struct {
	turns    []Turn
	revision int64
	reads    MessageCommit
}

func WithCatchupPath(ctx context.Context, turns []Turn, revision int64, reads MessageCommit) context.Context {
	return context.WithValue(ctx, catchupPathKey{}, catchupPath{turns, revision, reads})
}
func checkCatchupPath(ctx context.Context, tx *sql.Tx, sid string) error {
	p, ok := ctx.Value(catchupPathKey{}).(catchupPath)
	if !ok {
		return nil
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, "SELECT state_revision FROM sessions WHERE id=?", sid).Scan(&rev); err != nil || p.revision != rev {
		return ErrTurnConflict
	}
	now, err := listTurnsTx(ctx, tx, sid)
	if err != nil || !slices.Equal(p.turns, now) {
		return ErrTurnConflict
	}
	return p.reads.validateTx(ctx, tx, sid)
}
