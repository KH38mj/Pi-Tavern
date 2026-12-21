package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ReadingSettings are shared across cards, never part of a chat or provider profile.
// Widths are percentages of the chat viewport; zero selects automatic text width.
type ReadingSettings struct {
	Width        int     `json:"width"`
	FontSize     int     `json:"fontSize"`
	LineHeight   float64 `json:"lineHeight"`
	ParagraphGap int     `json:"paragraphGap"`
	PanelWidth   int     `json:"panelWidth"`
}

func (p ReadingSettings) Valid() bool {
	return (p.Width == 0 || p.Width >= 40 && p.Width <= 100) &&
		p.FontSize >= 12 && p.FontSize <= 28 && p.LineHeight >= 1.2 && p.LineHeight <= 2.4 &&
		p.ParagraphGap >= 0 && p.ParagraphGap <= 40 && p.PanelWidth >= 40 && p.PanelWidth <= 100
}

func (s *Store) ReadingSettings(ctx context.Context) (ReadingSettings, error) {
	var raw string
	var p ReadingSettings
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='reading'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (json.Unmarshal([]byte(raw), &p) != nil || !p.Valid()) {
		return ReadingSettings{FontSize: 16, LineHeight: 1.78, ParagraphGap: 16, PanelWidth: 100}, nil
	}
	return p, err
}

func (s *Store) SaveReadingSettings(ctx context.Context, p ReadingSettings) error {
	if !p.Valid() {
		return errors.New("invalid reading settings")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES('reading',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw))
	return err
}
