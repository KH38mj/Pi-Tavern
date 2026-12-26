package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func validWorldOperation(sid, op string) bool {
	return validMessageID(op) && strings.HasPrefix(op, worldDigest(sid)+":w_")
}

// Only the host may stage rule commands. Bind their evidence after constructing
// the assistant candidate, never to the candidate being regenerated. The ledger
// here is transaction-local; validation cannot publish a half-applied batch.
func (l *worldLedger) stageTurn(ctx context.Context, run string, turnID int64, commands []world.Command) ([]worldReceiptRecord, error) {
	a, err := l.anchor()
	if err != nil {
		return nil, err
	}
	if a.TurnID != turnID || len(commands) > world.MaxSettlements {
		return nil, world.ErrInvalidCommand
	}
	receipts := make([]worldReceiptRecord, 0, len(commands))
	for _, c := range commands {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.TurnID != 0 || c.CandidateID != "" || !validWorldOperation(l.sid, c.OperationID) {
			return nil, world.ErrInvalidCommand
		}
		c.TurnID, c.CandidateID = turnID, a.CandidateID
		event, rec, err := l.prepare(WorldWrite{Base: a, Actor: "turn:" + run, Command: c}, worldReceiptRecord{})
		if err != nil {
			return nil, err
		}
		l.events = append(l.events, event)
		receipts = append(receipts, rec)
		a.Head, a.Version = event.ID, rec.Version
	}
	return receipts, ctx.Err()
}

func recordWorldReceipt(ctx context.Context, tx *sql.Tx, sid, op string, rec worldReceiptRecord) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO world_receipt(session_id,operation_id,event_id,version,digest) VALUES(?,?,?,?,?)`, sid, op, rec.EventID, rec.Version, rec.digest)
	return err
}

func commitWorldTx(ctx context.Context, tx *sql.Tx, run string, saved *Turn, commands []world.Command) error {
	l, err := readWorldLedger(ctx, tx, saved.SessionID, 0)
	if err != nil {
		return err
	}
	start := len(l.events)
	receipts, err := l.stageTurn(ctx, run, saved.ID, commands)
	if err != nil {
		return err
	}
	for i, rec := range receipts {
		ev := l.events[start+i]
		if err = appendWorldEvent(ctx, tx, ev); err != nil {
			return err
		}
		if err = recordWorldReceipt(ctx, tx, l.sid, ev.Command.OperationID, rec); err != nil {
			return err
		}
	}
	return nil
}

func (e *ephemeralEntry) commitWorldRAM(ctx context.Context, run string, turnID int64, commands []world.Command, profile ...world.RuleProfile) error {
	l, err := e.worldLedger(0, profile...)
	if err != nil {
		return err
	}
	receipts, err := l.stageTurn(ctx, run, turnID, commands)
	if err != nil {
		return err
	}
	if e.world.receipts == nil {
		e.world.receipts = make(map[string]worldReceiptRecord)
	}
	for i, rec := range receipts {
		e.world.receipts[commands[i].OperationID] = rec
	}
	e.world.events = l.events
	return nil
}
