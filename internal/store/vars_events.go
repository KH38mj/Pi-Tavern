package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

// VariableEvent is one immutable entry in a session's world-state ledger.
// It records before/after snapshots plus the source that drove the change so
// Agent tools, legacy MVU/regex paths and manual edits stay auditable.
type VariableEvent struct {
	ID         int64  `json:"id"`
	SessionID  string `json:"sessionId"`
	TurnID     int64  `json:"turnId,omitempty"`
	Source     string `json:"source"`
	Reason     string `json:"reason,omitempty"`
	PatchJSON  string `json:"patchJson,omitempty"`
	BeforeJSON string `json:"beforeJson"`
	AfterJSON  string `json:"afterJson"`
	CreatedAt  int64  `json:"createdAt"`
}

// BuildVariablePatch returns a compact top-level before/after patch, with nil
// marking deleted keys. Nested changed values are represented by their new value.
func BuildVariablePatch(beforeJSON, afterJSON string) string {
	var before, after map[string]any
	if json.Unmarshal([]byte(beforeJSON), &before) != nil {
		before = map[string]any{}
	}
	if json.Unmarshal([]byte(afterJSON), &after) != nil {
		return ""
	}
	if before == nil {
		before = map[string]any{}
	}
	if after == nil {
		after = map[string]any{}
	}
	patch := make(map[string]any)
	for k, v := range after {
		if old, ok := before[k]; !ok || !reflect.DeepEqual(old, v) {
			patch[k] = v
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			patch[k] = nil
		}
	}
	if len(patch) == 0 {
		return ""
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return ""
	}
	return string(raw)
}

// RecordVariableEvent appends one state change. No-op when before/after are equal.
func (s *Store) RecordVariableEvent(ctx context.Context, ev VariableEvent) (*VariableEvent, error) {
	ev.SessionID = strings.TrimSpace(ev.SessionID)
	if ev.SessionID == "" {
		return nil, sql.ErrNoRows
	}
	if ev.Source == "" {
		ev.Source = "runtime"
	}
	if ev.BeforeJSON == "" {
		ev.BeforeJSON = "{}"
	}
	if ev.AfterJSON == "" {
		ev.AfterJSON = "{}"
	}
	if ev.BeforeJSON == ev.AfterJSON {
		return nil, nil
	}
	if ev.PatchJSON == "" {
		ev.PatchJSON = BuildVariablePatch(ev.BeforeJSON, ev.AfterJSON)
	}
	ev.CreatedAt = time.Now().UnixMilli()

	if IsEphemeralSession(ev.SessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[ev.SessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		ev.ID = int64(len(entry.varEvents) + 1)
		entry.varEvents = append(entry.varEvents, ev)
		cp := ev
		return &cp, nil
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO session_var_events (session_id, turn_id, source, reason, patch_json, before_json, after_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, ev.SessionID, ev.TurnID, ev.Source, ev.Reason, ev.PatchJSON, ev.BeforeJSON, ev.AfterJSON, ev.CreatedAt)
	if err != nil {
		return nil, err
	}
	ev.ID, _ = res.LastInsertId()
	cp := ev
	return &cp, nil
}

func appendEphemeralVariableEventLocked(entry *ephemeralEntry, sessionID string, turnID int64, source, reason, beforeJSON, afterJSON string) {
	if beforeJSON == "" {
		beforeJSON = "{}"
	}
	if afterJSON == "" {
		afterJSON = "{}"
	}
	if beforeJSON == afterJSON {
		return
	}
	ev := VariableEvent{
		ID:         int64(len(entry.varEvents) + 1),
		SessionID:  sessionID,
		TurnID:     turnID,
		Source:     source,
		Reason:     reason,
		PatchJSON:  BuildVariablePatch(beforeJSON, afterJSON),
		BeforeJSON: beforeJSON,
		AfterJSON:  afterJSON,
		CreatedAt:  time.Now().UnixMilli(),
	}
	entry.varEvents = append(entry.varEvents, ev)
}

// ListVariableEvents returns the newest events first.
func (s *Store) ListVariableEvents(ctx context.Context, sessionID string, limit int) ([]VariableEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	if IsEphemeralSession(sessionID) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return []VariableEvent{}, nil
		}
		out := make([]VariableEvent, 0, len(entry.varEvents))
		for i := len(entry.varEvents) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, entry.varEvents[i])
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, turn_id, source, reason, patch_json, before_json, after_json, created_at
		FROM session_var_events WHERE session_id = ? ORDER BY id DESC LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]VariableEvent, 0)
	for rows.Next() {
		var ev VariableEvent
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.TurnID, &ev.Source, &ev.Reason, &ev.PatchJSON, &ev.BeforeJSON, &ev.AfterJSON, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
