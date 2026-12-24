package store

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// Use positions only while correlating two copies of the same frozen turn.
// All persisted event references use the new stable identities instead.
func remapLedger(src, dst *worldLedger, turns map[int64]int64) ([]world.Event, error) {
	if len(dst.events) != 0 || len(src.path) != len(dst.path) {
		return nil, world.ErrInvalidMapping
	}
	old, err := src.view()
	if err != nil {
		return nil, err
	}
	candidates := make(map[string]string)
	for i, a := range src.path {
		b := dst.path[i]
		if turns[a.TurnID] != b.TurnID || len(a.Candidates) != len(b.Candidates) {
			return nil, world.ErrMissingMapping
		}
		for k, c := range a.Candidates {
			next := b.Candidates[k]
			if _, dup := candidates[c]; dup || next == c || (c == a.CandidateID) != (next == b.CandidateID) {
				return nil, world.ErrInvalidMapping
			}
			candidates[c] = next
		}
	}
	events, err := world.Remap(src.sid, dst.sid, src.events, turns, candidates, worldID)
	if err != nil {
		return nil, err
	}
	check := *dst
	check.events = events
	copied, err := check.view()
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(old.Projection, copied.Projection) {
		return nil, world.ErrInvalidMapping
	}
	return events, nil
}

// Must run inside the fork/promotion transaction after the new pages exist.
// The target inherits local evidence, never the source's command receipts.
func copyWorldTx(ctx context.Context, tx *sql.Tx, src *worldLedger, dst string, turns map[int64]int64) error {
	if len(src.events) == 0 {
		return nil
	}
	target, err := readWorldLedger(ctx, tx, dst, 0)
	if err != nil {
		return err
	}
	events, err := remapLedger(src, target, turns)
	if err != nil {
		return err
	}
	for _, e := range events {
		if err = appendWorldEvent(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}
