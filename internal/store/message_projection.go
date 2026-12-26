package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	maxMessageViewRows  = 8192
	maxMessageViewBytes = 4 << 20
)

// MessageView is one independent stored page value addressed only inside the host.
type MessageView struct {
	TurnID   int64           `json:"turnId"`
	Slot     int             `json:"slot"`
	Revision int64           `json:"revision"`
	Value    json.RawMessage `json:"value"`
}

// BoundMessageView binds a trusted host-authorized frame to the non-system tail
// page of one session and returns every independent stored page of that session.
// Legacy snapshots without a runtime state row are never included.
func (s *Store) BoundMessageView(ctx context.Context, sid string, tid int64) (MessagePage, int, []MessageView, error) {
	var zero MessagePage
	if err := ctx.Err(); err != nil {
		return zero, 0, nil, err
	}
	if IsEphemeralSession(sid) {
		return s.boundEphemeralMessageView(sid, tid)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zero, 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	x, err := readMessageTarget(ctx, tx, sid, tid)
	if err != nil {
		return zero, 0, nil, err
	}
	if x.system {
		return zero, 0, nil, ErrMessageDenied
	}
	if !x.tail {
		return zero, 0, nil, ErrMessageFork
	}
	views, err := readBoundStoredViews(ctx, tx, sid)
	if err != nil {
		return zero, 0, nil, err
	}
	page := x.pages[x.state.SwipeIndex]
	spec, err := loadSessionWorldSpecTx(ctx, tx, sid)
	if err != nil {
		return zero, 0, nil, err
	}
	if spec != nil && len(spec.Bindings) > 0 {
		if l, wErr := readWorldLedger(ctx, tx, sid, 0); wErr == nil {
			if wv, vErr := l.view(); vErr == nil {
				page.Value = projectMessageRawValue(spec, wv.Projection, page.Value)
				for i := range views {
					if views[i].TurnID == page.TurnID && views[i].Slot == x.state.SwipeIndex {
						views[i].Value = projectMessageRawValue(spec, wv.Projection, views[i].Value)
					}
				}
			}
		}
	}
	return page, x.state.SwipeIndex, views, nil
}

func readBoundStoredViews(ctx context.Context, tx *sql.Tx, sid string) ([]MessageView, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT s.turn_id, c.slot, s.revision, s.schema_version, s.vars_json
FROM message_state s
JOIN turns t ON t.id = s.turn_id AND t.session_id = s.session_id AND t.role <> 'system'
LEFT JOIN message_candidates c
  ON c.session_id = s.session_id AND c.turn_id = s.turn_id AND c.candidate_id = s.candidate_id
WHERE s.session_id = ?
ORDER BY s.turn_id, c.slot`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	views := []MessageView{}
	total := 0
	for rows.Next() {
		var v MessageView
		var slot sql.NullInt64
		var version int
		var raw string
		if err := rows.Scan(&v.TurnID, &slot, &v.Revision, &version, &raw); err != nil {
			return nil, err
		}
		if !slot.Valid || slot.Int64 < 0 || v.Revision <= 0 || version != 1 {
			return nil, ErrMessageShape
		}
		v.Slot = int(slot.Int64)
		if _, err := validateMessageWriteValue([]byte(raw)); err != nil {
			return nil, ErrMessageShape
		}
		if len(views) >= maxMessageViewRows || total+len(raw) > maxMessageViewBytes {
			return nil, ErrMessageShape
		}
		total += len(raw)
		v.Value = json.RawMessage(raw)
		views = append(views, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return views, nil
}

func (s *Store) boundEphemeralMessageView(sid string, tid int64) (MessagePage, int, []MessageView, error) {
	var zero MessagePage
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	e := s.ephSessions[sid]
	if _, err := e.pageTarget(tid); err != nil {
		return zero, 0, nil, err
	}
	pages, err := e.messages.read(tid)
	if err != nil {
		return zero, 0, nil, err
	}
	slot := -1
	for i, p := range pages {
		if p.Selected {
			slot = i
			break
		}
	}
	if slot < 0 {
		return zero, 0, nil, ErrMessageStale
	}
	views := []MessageView{}
	total := 0
	for _, t := range e.turns {
		if t.Role == "system" {
			continue
		}
		turnPages, ok := e.messages.pages[t.ID]
		if !ok || len(turnPages) == 0 {
			return zero, 0, nil, ErrMessageShape
		}
		for i, p := range turnPages {
			if p.Revision == 0 {
				continue
			}
			if p.Revision < 0 {
				return zero, 0, nil, ErrMessageShape
			}
			if _, err := validateMessageWriteValue(p.Value); err != nil {
				return zero, 0, nil, ErrMessageShape
			}
			if len(views) >= maxMessageViewRows || total+len(p.Value) > maxMessageViewBytes {
				return zero, 0, nil, ErrMessageShape
			}
			total += len(p.Value)
			views = append(views, MessageView{
				TurnID:   t.ID,
				Slot:     i,
				Revision: p.Revision,
				Value:    append(json.RawMessage(nil), p.Value...),
			})
		}
	}
	page := pages[slot]
	if spec := e.worldSpec; spec != nil && len(spec.Bindings) > 0 {
		if l, wErr := e.worldLedger(0, world.ProfileFromSpec(spec)); wErr == nil {
			if wv, vErr := l.view(); vErr == nil {
				page.Value = projectMessageRawValue(spec, wv.Projection, page.Value)
				for i := range views {
					if views[i].TurnID == page.TurnID && views[i].Slot == slot {
						views[i].Value = projectMessageRawValue(spec, wv.Projection, views[i].Value)
					}
				}
			}
		}
	}
	return page, slot, views, nil
}
