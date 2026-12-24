package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
)

// Caller holds ephMu. Derive only shape and selection from TurnState, never
// the mutable value: a snapshot is not a template for new message variables.
func (e *ephemeralEntry) syncPages(t Turn, kind string, initial json.RawMessage) {
	var st TurnState
	if t.StateJSON != "" {
		_ = json.Unmarshal([]byte(t.StateJSON), &st)
	}
	if e.messages.pages == nil {
		e.messages.pages = make(map[int64][]MessagePage)
	}
	prev := e.messages.pages[t.ID]
	epoch := int64(1)
	if len(prev) > 0 {
		epoch = prev[0].SelectionEpoch + 1
	}
	next := make([]MessagePage, max(1, len(st.Swipes)))
	for i := range next {
		selected := i == st.SwipeIndex
		if i < len(prev) && kind != "replace" && !(kind == "edit" && selected) {
			next[i] = prev[i]
		} else {
			next[i] = MessagePage{SessionID: t.SessionID, TurnID: t.ID, CandidateID: newTurnRunID(), Revision: 1, Origin: "stored", Value: json.RawMessage(`{}`)}
			if selected && initial != nil {
				next[i].Value = append(json.RawMessage(nil), initial...)
			}
		}
		next[i].SelectionEpoch = epoch
		next[i].Selected = selected
	}
	e.messages.pages[t.ID] = next
}
func (e *ephemeralEntry) pageEdited(tid int64) bool {
	for _, p := range e.messages.pages[tid] {
		if p.Revision > 1 || string(p.Value) != "{}" {
			return true
		}
	}
	return false
}
func (s *Store) ephemeralMessagePages(sid string, tid int64) ([]MessagePage, error) {
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	e := s.ephSessions[sid]
	if e == nil || len(e.messages.pages[tid]) == 0 {
		return nil, ErrMessageDenied
	}
	return e.messages.read(tid)
}
func (e *ephemeralEntry) pageTarget(tid int64) (*Turn, error) {
	if e == nil || len(e.messages.pages[tid]) == 0 {
		return nil, ErrMessageDenied
	}
	tail := true
	for i := len(e.turns) - 1; i >= 0; i-- {
		t := &e.turns[i]
		if t.Role == "system" {
			continue
		}
		if t.ID == tid {
			if !tail {
				return nil, ErrMessageFork
			}
			return t, nil
		}
		tail = false
	}
	return nil, ErrMessageDenied
}
func (s *Store) writeEphemeralMessage(m MessageWrite, current, presented MessageBinding) (MessageReceipt, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	e := s.ephSessions[m.SessionID]
	if _, err := e.pageTarget(m.TurnID); err != nil {
		return MessageReceipt{}, err
	}
	for sid, other := range s.ephSessions {
		if sid != m.SessionID {
			if _, found := other.messages.receipts[other.messages.receiptKey(sid, m.OperationID)]; found {
				return MessageReceipt{}, ErrMessageOperation
			}
		}
	}
	return e.messages.write(m, current, presented, true)
}

func promotePages(ctx context.Context, tx *sql.Tx, sid string, tid int64, pages []MessagePage) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM message_candidates WHERE session_id=? AND turn_id=?`, sid, tid).Scan(&n); err != nil {
		return err
	}
	if n == 0 || len(pages) != n {
		return ErrMessageStale
	}
	for i, p := range pages {
		res, err := tx.ExecContext(ctx, `UPDATE message_state SET vars_json=?,revision=?,init_from='promotion' WHERE session_id=? AND turn_id=? AND candidate_id=(SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?)`, string(p.Value), p.Revision, sid, tid, sid, tid, i)
		if err != nil {
			return err
		}
		if rows, err := res.RowsAffected(); err != nil || rows != 1 {
			return ErrMessageStale
		}
	}
	return nil
}

// Resolve the supplied stable IDs against one pinned epoch. A reorder is never
// inferred from equal text, and never goes through ReplaceTurnSwipes.
func permutePages(st TurnState, pages []MessagePage, epoch int64, ids []string) (string, []MessagePage, []int, error) {
	if len(pages) < 2 || len(st.Swipes) != len(pages) {
		return "", nil, nil, ErrMessageShape
	}
	byID := make(map[string]string, len(pages))
	for i, p := range pages {
		byID[p.CandidateID] = strconv.Itoa(i)
	}
	slots := make([]string, len(ids))
	for i, id := range ids {
		slots[i] = byID[id]
	}
	r := ramPages{pages: map[int64][]MessagePage{0: pages}}
	selected, order, err := r.reorder(0, epoch, slots)
	if err != nil {
		return "", nil, nil, err
	}
	prev := st.Swipes
	st.Swipes = make([]SwipeCandidate, len(prev))
	for i, j := range order {
		st.Swipes[i] = prev[j]
	}
	st.SwipeIndex = selected
	raw, err := json.Marshal(st)
	return string(raw), r.pages[0], order, err
}
func (s *Store) ReorderMessagePages(ctx context.Context, sid string, tid, epoch int64, ids []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if IsEphemeralSession(sid) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		e := s.ephSessions[sid]
		t, err := e.pageTarget(tid)
		if err != nil {
			return err
		}
		var st TurnState
		if json.Unmarshal([]byte(t.StateJSON), &st) != nil {
			return ErrMessageShape
		}
		raw, pages, _, err := permutePages(st, e.messages.pages[tid], epoch, ids)
		if err != nil {
			return err
		}
		t.StateJSON = raw
		e.messages.pages[tid] = pages
		e.revision++
		return nil
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	x, err := readMessageTarget(ctx, tx, sid, tid)
	if err != nil {
		return err
	}
	if x.system {
		return ErrMessageDenied
	}
	if !x.tail {
		return ErrMessageFork
	}
	raw, _, order, err := permutePages(x.state, x.pages, epoch, ids)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO message_reordering VALUES(?,?)`, sid, tid); err != nil {
		return err
	}
	// Move sources through a disjoint range so swaps cannot alias one another.
	for _, table := range []string{"memories", "memory_forgets"} {
		where := ` WHERE source_session_id=? AND source_turn_id=?`
		var missing bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+where+` AND (source_swipe_index<0 OR source_swipe_index>=?))`, sid, tid, len(order)).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return ErrMessageStale
		}
		if _, err = tx.ExecContext(ctx, `UPDATE `+table+` SET source_swipe_index=-1-source_swipe_index`+where, sid, tid); err != nil {
			return err
		}
		for i, j := range order {
			if _, err = tx.ExecContext(ctx, `UPDATE `+table+` SET source_swipe_index=?`+where+` AND source_swipe_index=?`, i, sid, tid, -1-j); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE message_candidates SET slot=-1-slot,selection_epoch=selection_epoch+1 WHERE session_id=? AND turn_id=?`, sid, tid); err != nil {
		return err
	}
	for i, j := range order {
		if _, err = tx.ExecContext(ctx, `UPDATE message_candidates SET slot=? WHERE session_id=? AND turn_id=? AND slot=?`, i, sid, tid, -1-j); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE turns SET state_json=? WHERE session_id=? AND id=?`, raw, sid, tid); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sessions SET state_revision=state_revision+1 WHERE id=?`, sid); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM message_reordering WHERE session_id=? AND turn_id=?`, sid, tid); err != nil {
		return err
	}
	return tx.Commit()
}
