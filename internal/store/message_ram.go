package store

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// ramPages holds ephemeral message page state and operation receipts in memory.
type ramPages struct {
	pages    map[int64][]MessagePage
	receipts map[string]pageOperation
}

func (r *ramPages) receiptKey(sessionID, operationID string) string {
	return sessionID + "\x00" + operationID
}

// write applies one message write using the shared planning rules. Replays of
// the same operation return the original receipt without mutating the page.
func (r *ramPages) write(m MessageWrite, current, presented MessageBinding, tail bool) (MessageReceipt, error) {
	return r.writeWithWorld(m, current, presented, tail, nil)
}

func (r *ramPages) writeWithWorld(m MessageWrite, current, presented MessageBinding, tail bool, spec *world.Spec) (MessageReceipt, error) {
	var zero MessageReceipt
	if _, err := m.Fingerprint(); err != nil {
		return zero, ErrMessageShape
	}
	now := time.Now().UnixMilli()
	if !current.Allows(presented, m.SessionID, now) {
		return zero, ErrMessageDenied
	}
	if r == nil {
		return zero, ErrMessageStale
	}
	pages := r.pages[m.TurnID]
	if len(pages) == 0 {
		return zero, ErrMessageStale
	}
	if pages[0].SessionID != m.SessionID {
		return zero, ErrMessageDenied
	}
	idx := -1
	for i := range pages {
		if pages[i].CandidateID == m.CandidateID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return zero, ErrMessageStale
	}
	key := r.receiptKey(m.SessionID, m.OperationID)
	var prior *pageOperation
	if op, ok := r.receipts[key]; ok {
		prior = &op
	}
	op, err := planPageWriteWithWorld(pages[idx], m, current, presented, now, tail, prior, spec)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		return op.MessageReceipt, nil
	}
	next := pages[idx]
	next.Revision = op.Revision
	next.Origin = op.Origin
	next.Value = append(json.RawMessage(nil), m.Value...)
	pages[idx] = next
	r.pages[m.TurnID] = pages
	if r.receipts == nil {
		r.receipts = make(map[string]pageOperation)
	}
	r.receipts[key] = op
	return op.MessageReceipt, nil
}

func parseRamSlot(raw string, n int) (int, bool) {
	if raw == "" || (len(raw) > 1 && raw[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	slot, err := strconv.Atoi(raw)
	if err != nil || slot < 0 || slot >= n {
		return 0, false
	}
	return slot, true
}

// read returns detached pages in slot order.
func (r *ramPages) read(tid int64) ([]MessagePage, error) {
	if r == nil {
		return nil, sql.ErrNoRows
	}
	pages, ok := r.pages[tid]
	if !ok || len(pages) == 0 {
		return nil, sql.ErrNoRows
	}
	out := make([]MessagePage, len(pages))
	copy(out, pages)
	for i := range out {
		if out[i].Value != nil {
			out[i].Value = append(json.RawMessage(nil), out[i].Value...)
		}
	}
	return out, nil
}

// reorder atomically permutes pages using zero-based slot numbers. The selected
// page keeps its identity at its new slot, and every page's epoch is bumped.
func (r *ramPages) reorder(tid, epoch int64, ids []string) (selected int, oldSlots []int, err error) {
	if r == nil {
		return 0, nil, ErrMessageStale
	}
	pages := r.pages[tid]
	n := len(pages)
	if n == 0 {
		return 0, nil, ErrMessageStale
	}
	if len(ids) != n {
		return 0, nil, ErrMessageShape
	}
	oldSlots = make([]int, n)
	seen := make([]bool, n)
	for i, raw := range ids {
		slot, ok := parseRamSlot(raw, n)
		if !ok || seen[slot] {
			return 0, nil, ErrMessageShape
		}
		seen[slot] = true
		oldSlots[i] = slot
	}
	selectedOld := -1
	for i := range pages {
		if pages[i].Selected {
			selectedOld = i
			break
		}
	}
	if selectedOld < 0 || pages[selectedOld].SelectionEpoch != epoch {
		return 0, nil, ErrMessageStale
	}
	next := make([]MessagePage, n)
	selected = -1
	for newSlot, oldSlot := range oldSlots {
		page := pages[oldSlot]
		page.SelectionEpoch++
		if page.Selected {
			selected = newSlot
		}
		next[newSlot] = page
	}
	r.pages[tid] = next
	return selected, oldSlots, nil
}
