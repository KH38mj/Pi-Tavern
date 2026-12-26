package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type messageTarget struct {
	rawState string
	pages    []MessagePage
	state    TurnState
	tail     bool
	system   bool
}

// resolveMessagePage is the shared explicit-read rule for independent pages. A
// revision-0 legacy page reads the selected snapshot copy (or an empty missing
// object) without persisting; a stored page, including stored {}, never falls
// back. Callers enforce slot bounds and schema version.
func resolveMessagePage(p *MessagePage, raw string, state TurnState, slot int) error {
	if p.Revision == 0 {
		raw = state.PostVarsJSON
		if len(state.Swipes) > 0 {
			raw = state.Swipes[slot].PostVarsJSON
		}
		p.Origin = "snapshot"
		if raw == "" {
			raw = "{}"
			p.Origin = "missing"
		}
	} else {
		p.Origin = "stored"
	}
	if _, err := validateMessageWriteValue([]byte(raw)); err != nil {
		return ErrMessageShape
	}
	p.Value = json.RawMessage(raw)
	return nil
}

func readMessageTarget(ctx context.Context, tx *sql.Tx, sid string, tid int64) (messageTarget, error) {
	var x messageTarget
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT state_json,role='system', NOT EXISTS(SELECT 1 FROM turns WHERE session_id=? AND id>? AND role<>'system') FROM turns WHERE session_id=? AND id=?`, sid, tid, sid, tid).Scan(&raw, &x.system, &x.tail)
	if errors.Is(err, sql.ErrNoRows) {
		return x, ErrMessageDenied
	}
	if err != nil {
		return x, err
	}
	x.rawState = raw
	if raw != "" && json.Unmarshal([]byte(raw), &x.state) != nil {
		return x, ErrMessageStale
	}
	n := max(1, len(x.state.Swipes))
	if x.state.SwipeIndex < 0 || x.state.SwipeIndex >= n {
		return x, ErrMessageStale
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.slot,c.candidate_id,c.selection_epoch,coalesce(s.revision,0),coalesce(s.vars_json,''),coalesce(s.schema_version,1) FROM message_candidates c LEFT JOIN message_state s USING(session_id,turn_id,candidate_id) WHERE c.session_id=? AND c.turn_id=? ORDER BY c.slot`, sid, tid)
	if err != nil {
		return x, err
	}
	defer rows.Close()
	for rows.Next() {
		var slot, version int
		var value string
		p := MessagePage{SessionID: sid, TurnID: tid}
		if err = rows.Scan(&slot, &p.CandidateID, &p.SelectionEpoch, &p.Revision, &value, &version); err != nil {
			return x, err
		}
		if slot != len(x.pages) || slot >= n || version != 1 || !validMessageID(p.CandidateID) || (slot > 0 && p.SelectionEpoch != x.pages[0].SelectionEpoch) {
			return x, ErrMessageStale
		}
		p.Selected = slot == x.state.SwipeIndex
		if err = resolveMessagePage(&p, value, x.state, slot); err != nil {
			return x, err
		}
		x.pages = append(x.pages, p)
	}
	if err = rows.Err(); err != nil {
		return x, err
	}
	if len(x.pages) != n {
		return x, ErrMessageStale
	}
	return x, nil
}

// MessagePages is an internal host read, never an authorization to write.
func (s *Store) MessagePages(ctx context.Context, sid string, tid int64) ([]MessagePage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if IsEphemeralSession(sid) {
		return s.ephemeralMessagePages(sid, tid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	x, err := readMessageTarget(ctx, tx, sid, tid)
	if err != nil {
		return nil, err
	}
	return x.pages, nil
}

// WriteMessage requires host-owned bindings. The host must serialize revocation
// with this call; neither binding may be populated from untrusted request JSON.
func (s *Store) WriteMessage(ctx context.Context, m MessageWrite, current, presented MessageBinding) (MessageReceipt, error) {
	var zero MessageReceipt
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	m.Value = append(json.RawMessage(nil), m.Value...)
	if err := validateMessageWrite(m); err != nil {
		return zero, ErrMessageShape
	}
	if !current.Allows(presented, m.SessionID, time.Now().UnixMilli()) {
		return zero, ErrMessageDenied
	}
	// Lock order: namespace, then SQLite OR ephMu. Never wait for a database
	// connection while holding the ephemeral lock here.
	ns := s.messages
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	key := operationKey(m)
	ram := IsEphemeralSession(m.SessionID)
	if candidate, found := ns.ram[key]; found && (!ram || m.CandidateID != candidate) {
		return zero, ErrMessageOperation
	}
	if ram {
		var used bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM message_receipts WHERE operation_id=?)`, m.OperationID).Scan(&used); err != nil {
			return zero, err
		}
		if used {
			return zero, ErrMessageOperation
		}
		receipt, err := s.writeEphemeralMessage(m, current, presented)
		if err == nil {
			ns.ram[key] = m.CandidateID
		}
		return receipt, err
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	x, err := readMessageTarget(ctx, tx, m.SessionID, m.TurnID)
	if err != nil {
		return zero, err
	}
	if x.system {
		return zero, ErrMessageDenied
	}
	p := x.pages[x.state.SwipeIndex]
	var prior *pageOperation
	var sid string
	receipt := pageOperation{MessageReceipt: MessageReceipt{OperationID: m.OperationID, Origin: "stored"}}
	err = tx.QueryRowContext(ctx, `SELECT session_id,actor,digest,revision FROM message_receipts WHERE operation_id=?`, m.OperationID).Scan(&sid, &receipt.Actor, &receipt.Digest, &receipt.Revision)
	if err == nil {
		if sid != m.SessionID {
			return zero, ErrMessageOperation
		}
		prior = &receipt
	} else if !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	spec, err := loadSessionWorldSpecTx(ctx, tx, m.SessionID)
	if err != nil {
		return zero, err
	}
	op, err := planPageWriteWithWorld(p, m, current, presented, time.Now().UnixMilli(), x.tail, prior, spec)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		return op.MessageReceipt, nil
	}
	if p.Revision == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from) VALUES(?,?,?,1,?,'explicit')`, m.SessionID, m.TurnID, m.CandidateID, string(m.Value))
	} else {
		var res sql.Result
		res, err = tx.ExecContext(ctx, `UPDATE message_state SET revision=revision+1,vars_json=? WHERE session_id=? AND turn_id=? AND candidate_id=? AND revision=?`, string(m.Value), m.SessionID, m.TurnID, m.CandidateID, p.Revision)
		if err == nil {
			if n, e := res.RowsAffected(); e != nil || n != 1 {
				return zero, ErrMessageConflict
			}
		}
	}
	if err != nil {
		return zero, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO message_receipts(session_id,operation_id,actor,digest,revision) VALUES(?,?,?,?,?)`, m.SessionID, m.OperationID, op.Actor, op.Digest, op.Revision); err != nil {
		return zero, err
	}
	if !current.Allows(presented, m.SessionID, time.Now().UnixMilli()) {
		return zero, ErrMessageDenied
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	return op.MessageReceipt, nil
}

// A page's identity is permanent across selection and ordering only. Content
// edits retire the selected identity. Bulk replacement is not a permutation.
func changePages(ctx context.Context, tx *sql.Tx, sid string, tid int64, kind string, slot, count int) error {
	var epoch int64
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(selection_epoch),0), count(*) FROM message_candidates WHERE session_id=? AND turn_id=?`, sid, tid).Scan(&epoch, &n); err != nil {
		return err
	}
	if n == 0 || epoch < 1 || slot < 0 || slot >= count {
		return ErrMessageStale
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message_candidates SET selection_epoch=? WHERE session_id=? AND turn_id=?`, epoch+1, sid, tid); err != nil {
		return err
	}
	lo, hi := slot, slot+1
	switch kind {
	case "switch":
		if n != count {
			return ErrMessageStale
		}
		return nil
	case "append":
		if n != slot || n+1 != count {
			return ErrMessageStale
		}
	case "edit":
		if n != count {
			return ErrMessageStale
		}
	case "replace":
		lo, hi = 0, max(n, count)
	default:
		return ErrMessageShape
	}
	if kind != "append" {
		for _, q := range []string{`DELETE FROM message_state WHERE candidate_id IN (SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot>=? AND slot<?)`, `DELETE FROM message_candidates WHERE session_id=? AND turn_id=? AND slot>=? AND slot<?`} {
			if _, err := tx.ExecContext(ctx, q, sid, tid, lo, hi); err != nil {
				return err
			}
		}
	}
	for pos := lo; pos < min(hi, count); pos++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_candidates(session_id,turn_id,slot,selection_epoch) VALUES(?,?,?,?)`, sid, tid, pos, epoch+1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from) SELECT session_id,turn_id,candidate_id,1,'{}',? FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?`, kind, sid, tid, pos); err != nil {
			return err
		}
	}
	return nil
}

// SelectedMessageTail binds a host frame to one committed page, never a
// historical or system row. WriteMessage rechecks it inside the write lock.
func (s *Store) SelectedMessageTail(ctx context.Context, sid string, tid int64) (MessagePage, int, error) {
	var zero MessagePage
	if err := ctx.Err(); err != nil {
		return zero, 0, err
	}
	if IsEphemeralSession(sid) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		e := s.ephSessions[sid]
		if _, err := e.pageTarget(tid); err != nil {
			return zero, 0, err
		}
		pages, err := e.messages.read(tid)
		if err != nil {
			return zero, 0, err
		}
		for i, p := range pages {
			if p.Selected {
				return p, i, nil
			}
		}
		return zero, 0, ErrMessageStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, 0, err
	}
	defer tx.Rollback()
	x, err := readMessageTarget(ctx, tx, sid, tid)
	if err != nil {
		return zero, 0, err
	}
	if x.system {
		return zero, 0, ErrMessageDenied
	}
	if !x.tail {
		return zero, 0, ErrMessageFork
	}
	return x.pages[x.state.SwipeIndex], x.state.SwipeIndex, nil
}
