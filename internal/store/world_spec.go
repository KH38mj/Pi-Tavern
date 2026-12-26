package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

var ErrWorldSpecCorrupt = errors.New("store: session world spec snapshot corrupt")

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// captureCardWorldSpec reads the card's current declaration (embedded WorldSpec
// plus optional managed sidecar world_rules.json) once at session creation time.
// Existing sessions never consult card_index or sidecar files again.
func (s *Store) captureCardWorldSpec(ctx context.Context, q queryRower, cardID string) (*world.Spec, error) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" || cardID == ScratchCardID {
		return nil, nil
	}
	var cardSpec *world.Spec
	var summaryRaw string
	err := q.QueryRowContext(ctx, `SELECT summary_json FROM card_index WHERE id = ?`, cardID).Scan(&summaryRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		var sum card.CardSummary
		if err := json.Unmarshal([]byte(summaryRaw), &sum); err != nil {
			return nil, fmt.Errorf("%w: card summary: %v", ErrWorldSpecCorrupt, err)
		}
		if sum.WorldSpec != nil {
			if err := sum.WorldSpec.Validate(); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrWorldSpecCorrupt, err)
			}
			cardSpec = sum.WorldSpec
		}
	}
	sidecar, err := world.LoadSidecarManifest(s.dataDir, cardID)
	if err != nil {
		return nil, fmt.Errorf("%w: sidecar manifest: %v", ErrWorldSpecCorrupt, err)
	}
	if sidecar == nil {
		return cardSpec, nil
	}
	merged, err := world.MergeDeclarativeManifest(cardSpec, sidecar)
	if err != nil {
		return nil, fmt.Errorf("%w: sidecar merge: %v", ErrWorldSpecCorrupt, err)
	}
	return merged, nil
}

func encodeWorldSpecSnapshot(spec *world.Spec) (string, error) {
	if spec == nil {
		return "", nil
	}
	if err := spec.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrWorldSpecCorrupt, err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func parseWorldSpecSnapshot(raw string) (*world.Spec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		// Legacy archives and cards without a declaration keep baseline rules.
		return nil, nil
	}
	spec, err := world.ParseSpecJSON([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWorldSpecCorrupt, err)
	}
	if spec == nil {
		return nil, fmt.Errorf("%w: empty snapshot", ErrWorldSpecCorrupt)
	}
	return spec, nil
}

func loadSessionWorldSpecTx(ctx context.Context, q queryRower, sid string) (*world.Spec, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(world_spec_json, '') FROM sessions WHERE id = ?`, sid).Scan(&raw); err != nil {
		return nil, err
	}
	return parseWorldSpecSnapshot(raw)
}

// SessionWorldSpec returns the validated declarative world.Spec snapshot fixed
// when the session was created. Missing snapshots for legacy archives return
// nil with no error; corrupt or unreadable snapshots return an error so write
// guards fail closed instead of bypassing ownership protection.
func (s *Store) SessionWorldSpec(ctx context.Context, sid string) (*world.Spec, error) {
	if IsEphemeralSession(sid) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		entry := s.ephSessions[sid]
		if entry == nil {
			return nil, sql.ErrNoRows
		}
		return entry.worldSpec, nil
	}
	return loadSessionWorldSpecTx(ctx, s.db, sid)
}

// SessionRuleProfile returns the host-owned RuleProfile bound to the session's
// fixed declaration snapshot, falling back to DefaultRuleProfile for legacy cards.
func (s *Store) SessionRuleProfile(ctx context.Context, sid string) (world.RuleProfile, error) {
	spec, err := s.SessionWorldSpec(ctx, sid)
	if err != nil {
		return world.RuleProfile{}, err
	}
	return world.ProfileFromSpec(spec), nil
}

// ProjectSessionVars overlays the active candidate's deterministic world state
// onto rawVarsJSON at read time without persisting mirrored fields.
func (s *Store) ProjectSessionVars(ctx context.Context, sid, rawVarsJSON string) string {
	spec, err := s.SessionWorldSpec(ctx, sid)
	if err != nil || spec == nil || len(spec.Bindings) == 0 {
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
