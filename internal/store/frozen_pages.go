package store

import (
	"context"
	"encoding/json"
)

// FreezeSelectedPages detaches the active path in one read snapshot, including
// legacy identities (revision 0). A stored {} never resurrects recovery state.
func (s *Store) FreezeSelectedPages(ctx context.Context, sid string, turns []Turn) ([]MessagePage, error) {
	out := make([]MessagePage, len(turns))
	total := 0
	put := func(i int, p MessagePage) error {
		if p.TurnID != turns[i].ID || p.SessionID != sid || turns[i].SessionID != sid || !validMessageID(p.CandidateID) || p.SelectionEpoch < 1 {
			return ErrTurnConflict
		}
		total += len(p.Value)
		if total > 4<<20 {
			return ErrMessageShape
		}
		out[i] = p
		return nil
	}
	if IsEphemeralSession(sid) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		e := s.ephSessions[sid]
		if e == nil || len(e.turns) < len(turns) {
			return nil, ErrTurnConflict
		}
		for i, t := range turns {
			if e.turns[i] != t {
				return nil, ErrTurnConflict
			}
			for _, p := range e.messages.pages[t.ID] {
				if p.Selected {
					p.Value = append(json.RawMessage(nil), p.Value...)
					if err := put(i, p); err != nil {
						return nil, err
					}
					break
				}
			}
			if !out[i].Selected {
				return nil, ErrTurnConflict
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.content,t.state_json,c.candidate_id,c.selection_epoch,COALESCE(s.revision,0),COALESCE(s.vars_json,''),COALESCE(s.schema_version,1)
 FROM turns t JOIN message_candidates c ON c.session_id=t.session_id AND c.turn_id=t.id AND c.slot=COALESCE(json_extract(NULLIF(t.state_json,''),'$.swipeIndex'),0)
 LEFT JOIN message_state s ON s.session_id=c.session_id AND s.turn_id=c.turn_id AND s.candidate_id=c.candidate_id WHERE t.session_id=? ORDER BY t.id LIMIT ?`, sid, len(turns))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		p := MessagePage{SessionID: sid, Selected: true}
		var text, state, value string
		var version int
		if err := rows.Scan(&p.TurnID, &text, &state, &p.CandidateID, &p.SelectionEpoch, &p.Revision, &value, &version); err != nil {
			return nil, err
		}
		if text != turns[i].Content || state != turns[i].StateJSON || version != 1 {
			return nil, ErrTurnConflict
		}
		var ts TurnState
		if state != "" && json.Unmarshal([]byte(state), &ts) != nil {
			return nil, ErrTurnConflict
		}
		if ts.SwipeIndex < 0 || ts.SwipeIndex >= max(1, len(ts.Swipes)) {
			return nil, ErrTurnConflict
		}
		if err := resolveMessagePage(&p, value, ts, ts.SwipeIndex); err != nil {
			return nil, err
		}
		if err := put(i, p); err != nil {
			return nil, err
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if i != len(out) {
		return nil, ErrTurnConflict
	}
	return out, nil
}
