package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
)

// Activity only exposes a reference. Resolve it on demand through the player's
// variable ledger, never through trace/diagnostic export paths.
type VariableChanges struct {
	ID      int64            `json:"id"`
	TurnID  int64            `json:"turnId"`
	Changes []VariableChange `json:"changes"`
}
type VariableChange struct {
	Path   string `json:"path"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

func (s *Store) CommittedVariableChanges(ctx context.Context, sid, run string) ([]VariableChanges, error) {
	empty := []VariableChanges{}
	if run == "" || IsEphemeralSession(sid) {
		return empty, nil
	}
	var before, after string
	event := VariableChanges{Changes: []VariableChange{}}
	err := s.db.QueryRowContext(ctx, `SELECT e.id,e.turn_id,e.before_json,e.after_json FROM activity_vars v
 JOIN turns t ON t.session_id=v.session_id AND t.id=v.turn_id
 JOIN sessions s ON s.id=v.session_id AND s.card_id<>?
 JOIN turn_transactions x ON x.session_id=v.session_id AND x.run_id=v.run_id AND x.turn_id=v.turn_id AND x.status='committed'
 JOIN session_var_events e ON e.session_id=v.session_id AND e.turn_id=v.turn_id AND e.id=v.var_event_id
 WHERE v.session_id=? AND v.run_id=?`, ScratchCardID, sid, run).Scan(&event.ID, &event.TurnID, &before, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return nil, err
	}
	var roots [2]any
	for i, text := range []string{before, after} {
		if !json.Valid([]byte(text)) {
			return nil, errors.New("invalid variable snapshot")
		}
		d := json.NewDecoder(strings.NewReader(text))
		d.UseNumber()
		if err := d.Decode(&roots[i]); err != nil {
			return nil, err
		}
	}
	a, aOK := roots[0].(map[string]any)
	b, bOK := roots[1].(map[string]any)
	if aOK && bOK {
		appendVariableChanges(&event.Changes, "", a, b, 0)
	} else if !reflect.DeepEqual(roots[0], roots[1]) {
		// The empty JSON Pointer denotes the root; never invent keys for a scalar/array.
		event.Changes = append(event.Changes, VariableChange{Path: "", Before: before, After: after})
	}
	return []VariableChanges{event}, nil
}

// JSON Pointer keys avoid ambiguous dots. Arrays are replaced as a unit.
func appendVariableChanges(out *[]VariableChange, path string, before, after map[string]any, depth int) {
	keys := make([]string, 0, len(before)+len(after))
	for k := range before {
		keys = append(keys, k)
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		a, hasA := before[k]
		b, hasB := after[k]
		key := path + "/" + strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
		am, ao := a.(map[string]any)
		bm, bo := b.(map[string]any)
		if ao && bo && depth < 32 {
			appendVariableChanges(out, key, am, bm, depth+1)
			continue
		}
		if hasA == hasB && reflect.DeepEqual(a, b) {
			continue
		}
		c := VariableChange{Path: key}
		if hasA {
			raw, _ := json.Marshal(a)
			c.Before = string(raw)
		}
		if hasB {
			raw, _ := json.Marshal(b)
			c.After = string(raw)
		}
		*out = append(*out, c)
	}
}
