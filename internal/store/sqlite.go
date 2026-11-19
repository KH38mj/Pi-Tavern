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
	Title     string `json:"title"`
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

