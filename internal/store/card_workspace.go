package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

// GetCardWorkspaceMode returns the per-card workspace retrieval mode stored in Tavern
// metadata, defaulting to "legacy" when no explicit override exists.
func (s *Store) GetCardWorkspaceMode(ctx context.Context, cardID string) (string, error) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" || cardID == ScratchCardID {
		return card.WorkspaceModeLegacy, nil
	}
	var mode string
	err := s.db.QueryRowContext(ctx, `SELECT mode FROM card_workspace_settings WHERE card_id = ?`, cardID).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return card.WorkspaceModeLegacy, nil
	}
	if err != nil {
		return card.WorkspaceModeLegacy, err
	}
	return card.NormalizeWorkspaceMode(mode), nil
}

// SetCardWorkspaceMode stores an explicit per-card workspace retrieval mode
// ("legacy", "hybrid", or "workspace_first") without mutating any source card file.
func (s *Store) SetCardWorkspaceMode(ctx context.Context, cardID, mode string) error {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" || cardID == ScratchCardID {
		return fmt.Errorf("invalid cardId")
	}
	mode = strings.TrimSpace(mode)
	if !card.ValidWorkspaceMode(mode) {
		return fmt.Errorf("invalid workspace mode %q: must be legacy, hybrid, or workspace_first", mode)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO card_workspace_settings (card_id, mode, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(card_id) DO UPDATE SET
			mode = excluded.mode,
			updated_at = excluded.updated_at
	`, cardID, mode, time.Now().UnixMilli())
	return err
}
