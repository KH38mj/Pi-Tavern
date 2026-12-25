package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadCardWorldSpec(ctx context.Context, q queryRower, cardID string) *world.Spec {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" || cardID == ScratchCardID {
		return nil
	}
	var summaryRaw string
	if err := q.QueryRowContext(ctx, `SELECT summary_json FROM card_index WHERE id = ?`, cardID).Scan(&summaryRaw); err != nil {
		return nil
	}
	var sum card.CardSummary
	if json.Unmarshal([]byte(summaryRaw), &sum) != nil || sum.WorldSpec == nil {
		return nil
	}
	if sum.WorldSpec.Validate() != nil {
		return nil
	}
	return sum.WorldSpec
}

func loadSessionWorldSpecTx(ctx context.Context, tx *sql.Tx, sid string) *world.Spec {
	var cardID string
	if err := tx.QueryRowContext(ctx, `SELECT card_id FROM sessions WHERE id = ?`, sid).Scan(&cardID); err != nil {
		return nil
	}
	return loadCardWorldSpec(ctx, tx, cardID)
}

// SessionWorldSpec returns the validated declarative world.Spec declared by
// the session's character card, or nil for legacy cards without world rules.
func (s *Store) SessionWorldSpec(ctx context.Context, sid string) *world.Spec {
	if IsEphemeralSession(sid) {
		s.ephMu.RLock()
		entry := s.ephSessions[sid]
		var cardID string
		if entry != nil {
			cardID = entry.session.CardID
		}
		s.ephMu.RUnlock()
		return loadCardWorldSpec(ctx, s.db, cardID)
	}
	var cardID string
	if err := s.db.QueryRowContext(ctx, `SELECT card_id FROM sessions WHERE id = ?`, sid).Scan(&cardID); err != nil {
		return nil
	}
	return loadCardWorldSpec(ctx, s.db, cardID)
}

// SessionRuleProfile returns the host-owned RuleProfile bound to the session's
// card declaration, falling back to DefaultRuleProfile for legacy cards.
func (s *Store) SessionRuleProfile(ctx context.Context, sid string) world.RuleProfile {
	return world.ProfileFromSpec(s.SessionWorldSpec(ctx, sid))
}

// ProjectSessionVars overlays the active candidate's deterministic world state
// onto rawVarsJSON at read time without persisting mirrored fields.
func (s *Store) ProjectSessionVars(ctx context.Context, sid, rawVarsJSON string) string {
	spec := s.SessionWorldSpec(ctx, sid)
	if spec == nil || len(spec.Bindings) == 0 {
		if strings.TrimSpace(rawVarsJSON) == "" {
			return "{}"
		}
		return rawVarsJSON
	}
	view, err := s.WorldView(ctx, sid)
	if err != nil {
		if strings.TrimSpace(rawVarsJSON) == "" {
			return "{}"
		}
		return rawVarsJSON
	}
	return world.ProjectStatData(spec, view.Projection, rawVarsJSON)
}

func projectMessageRawValue(spec *world.Spec, proj world.Projection, raw json.RawMessage) json.RawMessage {
	if spec == nil || len(spec.Bindings) == 0 {
		return raw
	}
	projected := world.ProjectStatData(spec, proj, string(raw))
	return json.RawMessage(projected)
}
