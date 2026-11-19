package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	_ "modernc.org/sqlite"
)

// Store manages Pi-Tavern's physically isolated SQLite (WAL) database:
// card shelf index, isolated chat sessions/turns, session variable trees, and long-term memories.
type Store struct {
	db *sql.DB
}

type Session struct {
	ID        string `json:"id"`
	CardID    string `json:"cardId"`
	CardName  string `json:"cardName"`
	Title     string `json:"title"`
	VarsJSON  string `json:"varsJson"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

type Turn struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	StateJSON string `json:"stateJson,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

// Open initializes (or opens) the isolated SQLite database in WAL mode.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
			return nil, err
		}
	}
	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", filepath.ToSlash(dbPath))
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS card_index (
		id TEXT PRIMARY KEY,
		file_path TEXT NOT NULL UNIQUE,
		file_size INTEGER NOT NULL,
		mtime_ns INTEGER NOT NULL,
		name TEXT NOT NULL,
		spec TEXT NOT NULL,
		summary_json TEXT NOT NULL,
		indexed_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_card_name ON card_index(name);

	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		card_id TEXT NOT NULL,
		title TEXT NOT NULL,
		vars_json TEXT NOT NULL DEFAULT '{}',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS turns (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		state_json TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_turns_session ON turns(session_id, id);

	CREATE TABLE IF NOT EXISTS memories (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		card_id TEXT NOT NULL,
		category TEXT NOT NULL,
		content TEXT NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_memories_card ON memories(card_id);

	CREATE TABLE IF NOT EXISTS watched_dirs (
		dir_path TEXT PRIMARY KEY,
		card_count INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);
	`
	_, err := s.db.Exec(schema)
	return err
}

// UpsertCardSummaries batch-saves scanned card metadata inside a single WAL transaction.
func (s *Store) UpsertCardSummaries(ctx context.Context, cards []card.CardSummary) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO card_index (id, file_path, file_size, mtime_ns, name, spec, summary_json, indexed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			file_path=excluded.file_path,
			file_size=excluded.file_size,
			mtime_ns=excluded.mtime_ns,
			name=excluded.name,
			spec=excluded.spec,
			summary_json=excluded.summary_json,
			indexed_at=excluded.indexed_at
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UnixMilli()
	for _, c := range cards {
		b, err := json.Marshal(c)
		if err != nil {
			continue
		}
		if _, err := stmt.ExecContext(ctx, c.ID, c.FilePath, c.FileSize, c.ModTimeUnixNano, c.Name, c.Spec, string(b), now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListCards returns all indexed cards sorted by name in <5ms from SQLite.
func (s *Store) ListCards(ctx context.Context) ([]card.CardSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT summary_json FROM card_index ORDER BY name COLLATE NOCASE ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []card.CardSummary
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var item card.CardSummary
		if json.Unmarshal([]byte(raw), &item) == nil {
			out = append(out, item)
		}
	}
	return out, rows.Err()
}

// GetCardPath resolves a card ID strictly through the SQLite shelf index (preventing arbitrary file reads).
func (s *Store) GetCardPath(ctx context.Context, id string) (string, error) {
	var p string
	err := s.db.QueryRowContext(ctx, `SELECT file_path FROM card_index WHERE id = ?`, id).Scan(&p)
	return p, err
}

// ListSessions returns all threads ordered by most recently active, joined with card name.
func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.card_id, COALESCE(c.name, ''), s.title, s.vars_json, s.created_at, s.updated_at
		FROM sessions s
		LEFT JOIN card_index c ON c.id = s.card_id
		ORDER BY s.updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Session, 0)
	for rows.Next() {
		var item Session
		if err := rows.Scan(&item.ID, &item.CardID, &item.CardName, &item.Title, &item.VarsJSON, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CreateSession creates an isolated thread under a card and optionally seeds the opening turn.
func (s *Store) CreateSession(ctx context.Context, id, cardID, title, openingText, initialVarsJSON string) (*Session, error) {
	now := time.Now().UnixMilli()
	if initialVarsJSON == "" {
		initialVarsJSON = "{}"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (id, card_id, title, vars_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, id, cardID, title, initialVarsJSON, now, now); err != nil {
		return nil, err
	}
	if openingText != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO turns (session_id, role, content, state_json, created_at)
			VALUES (?, 'assistant', ?, '', ?)
		`, id, openingText, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	var item Session
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.card_id, COALESCE(c.name, ''), s.title, s.vars_json, s.created_at, s.updated_at
		FROM sessions s
		LEFT JOIN card_index c ON c.id = s.card_id
		WHERE s.id = ?
	`, id).Scan(&item.ID, &item.CardID, &item.CardName, &item.Title, &item.VarsJSON, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *Store) ListTurns(ctx context.Context, sessionID string) ([]Turn, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at
		FROM turns WHERE session_id = ? ORDER BY id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Turn, 0)
	for rows.Next() {
		var t Turn
		if err := rows.Scan(&t.ID, &t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) AppendTurn(ctx context.Context, sessionID, role, content, stateJSON string) (*Turn, error) {
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO turns (session_id, role, content, state_json, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, sessionID, role, content, stateJSON, now)
	if err != nil {
		return nil, err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, now, sessionID)
	id, _ := res.LastInsertId()
	return &Turn{
		ID:        id,
		SessionID: sessionID,
		Role:      role,
		Content:   content,
		StateJSON: stateJSON,
		CreatedAt: now,
	}, nil
}

func (s *Store) UpdateSessionVars(ctx context.Context, sessionID, varsJSON string) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ? WHERE id = ?`, varsJSON, now, sessionID)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM turns WHERE session_id = ?`, sessionID)
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID)
	return err
}

type WatchedDir struct {
	DirPath   string `json:"dirPath"`
	CardCount int    `json:"cardCount"`
	UpdatedAt int64  `json:"updatedAt"`
}

func (s *Store) UpsertWatchedDir(ctx context.Context, dirPath string, cardCount int) error {
	clean := filepath.Clean(dirPath)
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO watched_dirs (dir_path, card_count, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(dir_path) DO UPDATE SET card_count=excluded.card_count, updated_at=excluded.updated_at
	`, clean, cardCount, now)
	return err
}

func (s *Store) ListWatchedDirs(ctx context.Context) ([]WatchedDir, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT dir_path, card_count, updated_at FROM watched_dirs ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WatchedDir, 0)
	for rows.Next() {
		var w WatchedDir
		if err := rows.Scan(&w.DirPath, &w.CardCount, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) RemoveWatchedDir(ctx context.Context, dirPath string) error {
	clean := filepath.Clean(dirPath)
	prefix := clean + string(filepath.Separator)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM card_index WHERE file_path = ? OR substr(file_path, 1, ?) = ?`, clean, len(prefix), prefix)
	_, err := s.db.ExecContext(ctx, `DELETE FROM watched_dirs WHERE dir_path = ?`, clean)
	return err
}

