package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/thinking"
	"github.com/pi-tavern/pi-tavern/internal/world"
	_ "modernc.org/sqlite"
)

// Store manages Pi-Tavern's physically isolated SQLite (WAL) database:
// card shelf index, isolated chat sessions/turns, session variable trees, and long-term memories.
type Store struct {
	dataDir       string
	messages      *messageNamespace
	closeOnce     sync.Once
	db            *sql.DB
	ephMu         sync.RWMutex
	ephSessions   map[string]*ephemeralEntry
	ephTurnToSess map[int64]string
	ephNextTurnID int64
}

// DataDir returns the isolated data directory associated with the store, if any.
func (s *Store) DataDir() string {
	if s == nil {
		return ""
	}
	return s.dataDir
}

type Session struct {
	ID                string   `json:"id"`
	CardID            string   `json:"cardId"`
	CardName          string   `json:"cardName"`
	Title             string   `json:"title"`
	VarsJSON          string   `json:"varsJson"`
	ScratchPrompt     string   `json:"scratchPrompt,omitempty"`
	LoreOverridesJSON string   `json:"loreOverridesJson,omitempty"`
	PersonaID         string   `json:"personaId,omitempty"`
	WorldbookIDs      []string `json:"worldbookIds,omitempty"`
	Ephemeral         bool     `json:"ephemeral,omitempty"`
	CreatedAt         int64    `json:"createdAt"`
	UpdatedAt         int64    `json:"updatedAt"`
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
	dsn := "file::memory:?_pragma=foreign_keys(1)"
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)", filepath.ToSlash(dbPath))
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		_ = db.Close()
		return nil, err
	}

	dataDir := ""
	if dbPath != ":memory:" {
		dataDir = filepath.Dir(dbPath)
	}
	s := &Store{db: db, dataDir: dataDir}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.messages, err = acquireMessageNamespace(dbPath)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	err := s.db.Close()
	s.closeOnce.Do(s.messages.release)
	return err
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

	CREATE TABLE IF NOT EXISTS card_workspace_settings (
		card_id TEXT PRIMARY KEY,
		mode TEXT NOT NULL DEFAULT 'legacy',
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		card_id TEXT NOT NULL,
		title TEXT NOT NULL,
		vars_json TEXT NOT NULL DEFAULT '{}',
		state_revision INTEGER NOT NULL DEFAULT 0,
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
		source_session_id TEXT NOT NULL DEFAULT '',
		source_turn_id INTEGER NOT NULL DEFAULT 0,
		importance INTEGER NOT NULL DEFAULT 50,
		confidence REAL NOT NULL DEFAULT 0.8,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_memories_card ON memories(card_id);

	CREATE TABLE IF NOT EXISTS memory_forgets (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		card_id TEXT NOT NULL,
		memory_id INTEGER NOT NULL,
		source_session_id TEXT NOT NULL DEFAULT '',
		source_turn_id INTEGER NOT NULL DEFAULT 0,
		source_swipe_index INTEGER NOT NULL DEFAULT 0,
		active INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_memory_forgets_card ON memory_forgets(card_id, memory_id);
	CREATE INDEX IF NOT EXISTS idx_memory_forgets_turn ON memory_forgets(source_session_id, source_turn_id);

	CREATE TABLE IF NOT EXISTS watched_dirs (
		dir_path TEXT PRIMARY KEY,
		card_count INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS app_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS presets (
		name TEXT PRIMARY KEY,
		style_prompt TEXT NOT NULL,
		temperature REAL NOT NULL DEFAULT 0.85,
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS session_var_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		turn_id INTEGER NOT NULL DEFAULT 0,
		source TEXT NOT NULL DEFAULT '',
		reason TEXT NOT NULL DEFAULT '',
		patch_json TEXT NOT NULL DEFAULT '',
		before_json TEXT NOT NULL DEFAULT '{}',
		after_json TEXT NOT NULL DEFAULT '{}',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_var_events_session ON session_var_events(session_id, id);

	CREATE TABLE IF NOT EXISTS session_chapters (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		chapter_index INTEGER NOT NULL,
		start_turn_id INTEGER NOT NULL DEFAULT 0,
		end_turn_id INTEGER NOT NULL DEFAULT 0,
		start_floor INTEGER NOT NULL,
		end_floor INTEGER NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL,
		state_note TEXT NOT NULL DEFAULT '',
		hooks TEXT NOT NULL DEFAULT '',
		pinned INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_session_chapters ON session_chapters(session_id, chapter_index);

	CREATE TABLE IF NOT EXISTS personas (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		avatar TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		is_default INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS worldbooks (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		entries_json TEXT NOT NULL,
		entry_count INTEGER NOT NULL DEFAULT 0,
		global_enabled INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_worldbooks_global_updated ON worldbooks(global_enabled, updated_at);

	CREATE TABLE IF NOT EXISTS turn_transactions (
		run_id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		status TEXT NOT NULL,
		base_revision INTEGER NOT NULL DEFAULT 0,
		base_vars_json TEXT NOT NULL DEFAULT '{}',
		base_wi_state_json TEXT NOT NULL DEFAULT '{}',
		allowed_tools_json TEXT NOT NULL DEFAULT '[]',
		turn_id INTEGER NOT NULL DEFAULT 0,
		reason TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		revoked_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_turn_tx_session ON turn_transactions(session_id, created_at);

	CREATE TABLE IF NOT EXISTS turn_transaction_ops (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		run_id TEXT NOT NULL,
		call_id TEXT NOT NULL,
		op_type TEXT NOT NULL,
		payload_json TEXT NOT NULL DEFAULT '{}',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_turn_ops_run ON turn_transaction_ops(run_id, id);

	CREATE TABLE IF NOT EXISTS turn_tool_calls (
		run_id TEXT NOT NULL,
		call_id TEXT NOT NULL,
		tool_name TEXT NOT NULL,
		args_hash TEXT NOT NULL,
		args_json TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'running',
		result_json TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY(run_id, call_id)
	);

	CREATE TABLE IF NOT EXISTS turn_audit (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		run_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		call_id TEXT NOT NULL DEFAULT '',
		tool_name TEXT NOT NULL DEFAULT '',
		action TEXT NOT NULL,
		allowed INTEGER NOT NULL DEFAULT 1,
		detail TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_turn_audit_session ON turn_audit(session_id, id);
	`
	_, err := s.db.Exec(schema)
	if err != nil {
		return err
	}
	// Non-destructive migration for persisted worldinfo sticky/cooldown timed state, scratch prompt & lore overrides
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN wi_state_json TEXT NOT NULL DEFAULT '{}'`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN scratch_prompt TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN lore_overrides_json TEXT NOT NULL DEFAULT '{}'`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN persona_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN worldbook_ids_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN world_spec_json TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE sessions ADD COLUMN state_revision INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN entries_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN regex_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN has_script INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN script_hint TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN sampling_json TEXT NOT NULL DEFAULT '{}'`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN compat_json TEXT NOT NULL DEFAULT '{}'`)
	_, _ = s.db.Exec(`ALTER TABLE presets ADD COLUMN scripts_json TEXT NOT NULL DEFAULT '{}'`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN source_session_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN source_turn_id INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN importance INTEGER NOT NULL DEFAULT 50`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN confidence REAL NOT NULL DEFAULT 0.8`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN source_swipe_index INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN active INTEGER NOT NULL DEFAULT 1`)
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_memories_source_turn ON memories(source_session_id, source_turn_id)`); err != nil {
		return err
	}
	_, _ = s.db.Exec(`ALTER TABLE memories ADD COLUMN audience_json TEXT NOT NULL DEFAULT ''`)
	if _, err := s.db.Exec(revisionSchema); err != nil {
		return err
	}
	if _, err := s.db.Exec(usageSchema + catchupQuotaSchema + catchupResultSchema + digestSchema + activitySchema + externalEffectSchema + activityVarsSchema + catchupCursorSchema); err != nil {
		return err
	}
	if err := s.installChapterOrigins(); err != nil {
		return err
	}
	if err := s.installMessagePages(); err != nil {
		return err
	}
	if err := s.installWorld(); err != nil {
		return err
	}
	if err := s.migrateRoutesSchema(); err != nil {
		return err
	}
	if err := s.migrateLegacyRoutes(); err != nil {
		return err
	}
	return s.recoverStagedTurns(context.Background())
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
		SELECT s.id, s.card_id, COALESCE(c.name, ''), s.title, s.vars_json, COALESCE(s.scratch_prompt, ''), COALESCE(s.lore_overrides_json, '{}'), COALESCE(s.persona_id, ''), COALESCE(s.worldbook_ids_json, '[]'), s.created_at, s.updated_at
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
		var wbRaw string
		if err := rows.Scan(&item.ID, &item.CardID, &item.CardName, &item.Title, &item.VarsJSON, &item.ScratchPrompt, &item.LoreOverridesJSON, &item.PersonaID, &wbRaw, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		if item.LoreOverridesJSON == "{}" {
			item.LoreOverridesJSON = ""
		}
		if wbRaw != "" && wbRaw != "[]" {
			_ = json.Unmarshal([]byte(wbRaw), &item.WorldbookIDs)
		}
		if item.CardID == ScratchCardID && item.CardName == "" {
			item.CardName = ScratchCardName
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// buildGreetingTurnState serializes SillyTavern-style greeting swipes for floor 0.
func buildGreetingTurnState(swipes []string, swipeIndex int, now int64) (content, stateJSON string) {
	clean := make([]SwipeCandidate, 0, len(swipes))
	for _, s := range swipes {
		if strings.TrimSpace(s) == "" {
			continue
		}
		clean = append(clean, SwipeCandidate{Content: s, CreatedAt: now})
	}
	if len(clean) == 0 {
		return "", ""
	}
	idx := ((swipeIndex % len(clean)) + len(clean)) % len(clean)
	st := TurnState{Swipes: clean, SwipeIndex: idx}
	b, _ := json.Marshal(st)
	return clean[idx].Content, string(b)
}

// CreateSession creates an isolated thread under a card and optionally seeds the opening turn.
func (s *Store) CreateSession(ctx context.Context, id, cardID, title, openingText, initialVarsJSON string) (*Session, error) {
	var swipes []string
	if openingText != "" {
		swipes = []string{openingText}
	}
	return s.CreateSessionWithSwipes(ctx, id, cardID, title, swipes, 0, initialVarsJSON)
}

// CreateSessionWithSwipes creates a persisted session whose opening turn carries all greetings as swipes.
func (s *Store) CreateSessionWithSwipes(ctx context.Context, id, cardID, title string, swipes []string, swipeIndex int, initialVarsJSON string) (*Session, error) {
	now := time.Now().UnixMilli()
	if initialVarsJSON == "" {
		initialVarsJSON = "{}"
	}
	openingText, stateJSON := buildGreetingTurnState(swipes, swipeIndex, now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	spec, err := s.captureCardWorldSpec(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	specJSON, err := encodeWorldSpecSnapshot(spec)
	if err != nil {
		return nil, err
	}
	initialVarsJSON = stripRestoredOwnedVars(spec, initialVarsJSON)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (id, card_id, title, vars_json, world_spec_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, id, cardID, title, initialVarsJSON, specJSON, now, now); err != nil {
		return nil, err
	}
	if openingText != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO turns (session_id, role, content, state_json, created_at)
			VALUES (?, 'assistant', ?, ?, ?)
		`, id, openingText, stateJSON, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	if IsEphemeralSession(id) {
		return s.getEphemeralSession(id)
	}
	var item Session
	var wbRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.card_id, COALESCE(c.name, ''), s.title, s.vars_json, COALESCE(s.scratch_prompt, ''), COALESCE(s.lore_overrides_json, '{}'), COALESCE(s.persona_id, ''), COALESCE(s.worldbook_ids_json, '[]'), s.created_at, s.updated_at
		FROM sessions s
		LEFT JOIN card_index c ON c.id = s.card_id
		WHERE s.id = ?
	`, id).Scan(&item.ID, &item.CardID, &item.CardName, &item.Title, &item.VarsJSON, &item.ScratchPrompt, &item.LoreOverridesJSON, &item.PersonaID, &wbRaw, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if item.LoreOverridesJSON == "{}" {
		item.LoreOverridesJSON = ""
	}
	if wbRaw != "" && wbRaw != "[]" {
		_ = json.Unmarshal([]byte(wbRaw), &item.WorldbookIDs)
	}
	if item.CardID == ScratchCardID && item.CardName == "" {
		item.CardName = ScratchCardName
	}
	return &item, nil
}

func (s *Store) ListTurns(ctx context.Context, sessionID string) ([]Turn, error) {
	if IsEphemeralSession(sessionID) {
		return s.listEphemeralTurns(sessionID)
	}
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
	stateJSON = publicTurnState(stateJSON)
	if IsEphemeralSession(sessionID) {
		return s.appendEphemeralTurn(sessionID, role, content, stateJSON)
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, sessionID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, sql.ErrNoRows
	}
	res, err = tx.ExecContext(ctx, `INSERT INTO turns (session_id, role, content, state_json, created_at) VALUES (?, ?, ?, ?, ?)`, sessionID, role, content, stateJSON, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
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
	if IsEphemeralSession(sessionID) {
		return s.updateEphemeralVars(sessionID, varsJSON)
	}
	spec, err := s.SessionWorldSpec(ctx, sessionID)
	if err != nil {
		return err
	}
	if spec != nil {
		var curVars string
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(vars_json, '{}') FROM sessions WHERE id = ?`, sessionID).Scan(&curVars); err != nil {
			return err
		}
		if err := world.CheckVarsMutation(spec, curVars, varsJSON); err != nil {
			return err
		}
	}
	now := time.Now().UnixMilli()
	_, err = s.db.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, varsJSON, now, sessionID)
	return err
}

func (s *Store) GetSessionWIState(ctx context.Context, sessionID string) string {
	if IsEphemeralSession(sessionID) {
		return s.getEphemeralWIState(sessionID)
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(wi_state_json, '{}') FROM sessions WHERE id = ?`, sessionID).Scan(&raw)
	if err != nil || strings.TrimSpace(raw) == "" {
		return "{}"
	}
	return raw
}

func (s *Store) UpdateSessionWIState(ctx context.Context, sessionID, wiStateJSON string) error {
	if IsEphemeralSession(sessionID) {
		return s.updateEphemeralWIState(sessionID, wiStateJSON)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET wi_state_json = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, wiStateJSON, sessionID)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	if IsEphemeralSession(sessionID) {
		return s.deleteEphemeralSession(sessionID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_transaction_ops WHERE run_id IN (SELECT run_id FROM turn_transactions WHERE session_id = ?)`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_tool_calls WHERE run_id IN (SELECT run_id FROM turn_transactions WHERE session_id = ?)`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_audit WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_transactions WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_chapters WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turns WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_var_events WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE source_session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_forgets WHERE source_session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID); err != nil {
		return err
	}
	return tx.Commit()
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

// AppSettings holds LLM endpoint, persona, and prompt-cache guard parameters in isolated SQLite.
type AppSettings struct {
	RuntimeMode          string               `json:"runtimeMode"`             // "pi_rpc" | "direct" (empty = auto)
	RuntimeSource        string               `json:"runtimeSource,omitempty"` // "auto" | "bundled" | "external" (empty = legacy)
	RuntimePolicyVersion int                  `json:"runtimePolicyVersion,omitempty"`
	ProviderType         string               `json:"providerType"` // "openai" | "gemini"
	BaseURL              string               `json:"baseUrl"`
	APIKey               string               `json:"apiKey,omitempty"`
	HasAPIKey            bool                 `json:"hasApiKey"`
	DefaultModel         string               `json:"defaultModel"`
	Models               []string             `json:"models"`
	ModelsSource         string               `json:"modelsSource,omitempty"` // "upstream" = live-fetched opaque model IDs
	UserName             string               `json:"userName"`
	UserPersona          string               `json:"userPersona"`
	StylePrompt          string               `json:"stylePrompt"`
	ActivePresetName     string               `json:"activePresetName"`
	ThinkingLevel        string               `json:"thinkingLevel,omitempty"` // See thinking.Valid; empty uses the provider default.
	EnableZhuyinCodec    bool                 `json:"enableZhuyinCodec"`
	CardScriptPolicy     string               `json:"cardScriptPolicy,omitempty"` // "sandboxed" (default) | "trusted"
	Temperature          float64              `json:"temperature"`
	ConstantLoreMaxChars int                  `json:"constantLoreMaxChars"`
	MagicContextEnabled  bool                 `json:"magicContextEnabled"`
	IdleRollupEnabled    bool                 `json:"idleRollupEnabled"` // explicit opt-in for background idle chapter rollup (default false)
	HotWindowTurns       int                  `json:"hotWindowTurns"`
	RollupChunkTurns     int                  `json:"rollupChunkTurns"`
	CacheTTLSeconds      int                  `json:"cacheTtlSeconds"`
	SummaryModel         string               `json:"summaryModel,omitempty"`
	ContextWindow        int                  `json:"contextWindow"` // 0 = unknown; otherwise 1024..10000000
	ContextRetry         bool                 `json:"contextRetry"`  // explicit opt-in for one paid retry on a confirmed overflow
	Sampling             *card.PresetSampling `json:"-"`
}

const (
	minContextWindow = 1024
	maxContextWindow = 10000000
)

func validContextWindow(window int) bool {
	return window == 0 || (window >= minContextWindow && window <= maxContextWindow)
}

// settingsBudgetScope is the generation scope that owns a context budget authorization.
type settingsBudgetScope struct {
	model, endpoint, protocol, runtimeMode, runtimeSource, modelsSource string
}

// SameBudgetScope uses the same canonical provider identity on save and on retry.
func SameBudgetScope(a, b AppSettings) bool { return budgetScopeOf(a) == budgetScopeOf(b) }

func budgetScopeOf(cfg AppSettings) settingsBudgetScope {
	return settingsBudgetScope{
		model:         strings.TrimSpace(cfg.DefaultModel),
		endpoint:      NormalizeCredentialEndpoint(cfg.BaseURL),
		protocol:      NormalizeCredentialProtocol(cfg.ProviderType),
		runtimeMode:   cfg.RuntimeMode,
		runtimeSource: cfg.RuntimeSource,
		modelsSource:  cfg.ModelsSource,
	}
}

func DefaultAppSettings() AppSettings {
	return AppSettings{
		RuntimeSource:        "auto",
		RuntimePolicyVersion: 1,
		ProviderType:         "openai",
		BaseURL:              "http://127.0.0.1:8790/v1",
		DefaultModel:         "gemini-4-carbon",
		Models:               []string{"gemini-4-carbon", "gemini-4-hydrogen", "gpt-6.2-sol", "claude-fable-5.1"},
		UserName:             "Player",
		UserPersona:          "",
		EnableZhuyinCodec:    false,
		CardScriptPolicy:     "sandboxed",
		Temperature:          0.85,
		ConstantLoreMaxChars: 24000,
		MagicContextEnabled:  true,
		IdleRollupEnabled:    false,
		HotWindowTurns:       30,
		RollupChunkTurns:     20,
		CacheTTLSeconds:      3600,
	}
}

func (s *Store) GetSettings(ctx context.Context, includeSecret bool) (AppSettings, error) {
	cfg := DefaultAppSettings()
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = 'main'`).Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return cfg, err
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
		if !strings.Contains(raw, `"magicContextEnabled"`) {
			cfg.MagicContextEnabled = true
		}
		// Pre-B5 rows have no policy marker: preserve the old source resolution
		// (personal/external Pi) instead of silently switching to a packaged runtime.
		if !strings.Contains(raw, `"runtimePolicyVersion"`) {
			cfg.RuntimePolicyVersion = 0
			cfg.RuntimeSource = ""
		}
	}
	if cfg.ConstantLoreMaxChars <= 0 {
		cfg.ConstantLoreMaxChars = 24000
	}
	if cfg.CardScriptPolicy != "trusted" {
		cfg.CardScriptPolicy = "sandboxed"
	}
	if cfg.HotWindowTurns <= 0 {
		cfg.HotWindowTurns = 30
	}
	if cfg.RollupChunkTurns <= 0 {
		cfg.RollupChunkTurns = 20
	}
	if cfg.CacheTTLSeconds <= 0 {
		cfg.CacheTTLSeconds = 3600
	}
	if !validContextWindow(cfg.ContextWindow) {
		cfg.ContextWindow = 0
	}
	if cfg.Temperature <= 0 {
		cfg.Temperature = 0.85
	}
	cfg.HasAPIKey = strings.TrimSpace(cfg.APIKey) != ""
	if !includeSecret {
		cfg.APIKey = ""
	}
	return cfg, nil
}

// NormalizeCredentialEndpoint canonicalizes an endpoint for credential scoping.
func NormalizeCredentialEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return strings.TrimRight(trimmed, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// NormalizeCredentialProtocol folds provider aliases into protocol families.
func NormalizeCredentialProtocol(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "openai", "openai-compatible", "openai-completions":
		return "openai"
	case "gemini", "google", "google-gemini", "google-generative-ai":
		return "gemini"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// CredentialScopeMatches reports whether a stored credential may be reused for
// the target endpoint and protocol. Both dimensions must match exactly.
func CredentialScopeMatches(storedEndpoint, storedProtocol, targetEndpoint, targetProtocol string) bool {
	if NormalizeCredentialEndpoint(storedEndpoint) == "" || NormalizeCredentialEndpoint(targetEndpoint) == "" {
		return false
	}
	return NormalizeCredentialEndpoint(storedEndpoint) == NormalizeCredentialEndpoint(targetEndpoint) &&
		NormalizeCredentialProtocol(storedProtocol) == NormalizeCredentialProtocol(targetProtocol)
}

// UpdateSettingsPreferences updates non-credential preference fields in app_settings['main']
// without ever triggering legacy credential mutations, revocations, or route synchronization.
// Internal callers (presets, default persona, etc.) MUST use this instead of GetSettings(true)+SaveSettings.
func (s *Store) UpdateSettingsPreferences(ctx context.Context, mutate func(cfg *AppSettings)) (AppSettings, error) {
	curr, err := s.GetSettings(ctx, true)
	if err != nil {
		return curr, err
	}
	next := curr
	if mutate != nil {
		mutate(&next)
	}
	// Preserve legacy provider/credential fields verbatim for downgrade compatibility.
	next.ProviderType = curr.ProviderType
	next.BaseURL = curr.BaseURL
	next.APIKey = curr.APIKey
	next.DefaultModel = curr.DefaultModel
	next.Models = curr.Models
	next.ModelsSource = curr.ModelsSource
	next.SummaryModel = curr.SummaryModel
	return s.saveSettingsInternal(ctx, curr, next, false)
}

func (s *Store) SaveSettings(ctx context.Context, next AppSettings) (AppSettings, error) {
	curr, _ := s.GetSettings(ctx, true)
	return s.saveSettingsInternal(ctx, curr, next, true)
}

func (s *Store) saveSettingsInternal(ctx context.Context, curr, next AppSettings, allowCredentialSync bool) (AppSettings, error) {
	explicitClear := allowCredentialSync && next.APIKey == "__CLEAR__"
	rawKeyProvided := !explicitClear && strings.TrimSpace(next.APIKey) != ""
	sameScope := CredentialScopeMatches(curr.BaseURL, curr.ProviderType, next.BaseURL, next.ProviderType)
	// An echoed curr.APIKey from an internal GetSettings(true) read on the same scope
	// does NOT represent explicit user authorization of a new credential.
	explicitNewKey := allowCredentialSync && rawKeyProvided && (next.APIKey != curr.APIKey || !sameScope)
	if explicitClear {
		next.APIKey = ""
	} else if !rawKeyProvided {
		// Never carry an existing credential over to a different endpoint or protocol.
		if sameScope {
			next.APIKey = curr.APIKey
		} else {
			next.APIKey = ""
		}
	}
	if next.RuntimeMode != "" && next.RuntimeMode != "pi_rpc" && next.RuntimeMode != "direct" {
		next.RuntimeMode = ""
	}
	if next.RuntimePolicyVersion == 0 && curr.RuntimePolicyVersion > 0 {
		next.RuntimePolicyVersion = curr.RuntimePolicyVersion
		if next.RuntimeSource == "" {
			next.RuntimeSource = curr.RuntimeSource
		}
	}
	if next.RuntimePolicyVersion > 0 {
		switch next.RuntimeSource {
		case "auto", "bundled", "external":
		case "":
			next.RuntimeSource = "auto"
		default:
			next.RuntimeSource = "auto"
		}
	} else {
		next.RuntimeSource = ""
		next.RuntimePolicyVersion = 0
	}
	next.ThinkingLevel = strings.ToLower(strings.TrimSpace(next.ThinkingLevel))
	if !thinking.Valid(next.ThinkingLevel) {
		next.ThinkingLevel = ""
	}
	if next.ProviderType == "" {
		next.ProviderType = "openai"
	}
	if strings.EqualFold(strings.TrimSpace(next.ModelsSource), "upstream") {
		next.ModelsSource = "upstream"
	} else {
		next.ModelsSource = ""
	}
	if next.CardScriptPolicy != "trusted" {
		next.CardScriptPolicy = "sandboxed"
	}
	if next.ConstantLoreMaxChars <= 0 {
		next.ConstantLoreMaxChars = 24000
	}
	if next.HotWindowTurns <= 0 {
		next.HotWindowTurns = 30
	}
	if next.RollupChunkTurns <= 0 {
		next.RollupChunkTurns = 20
	}
	if next.CacheTTLSeconds <= 0 {
		next.CacheTTLSeconds = 3600
	}
	if !SameBudgetScope(next, curr) {
		// Budget authorization belongs to one model/endpoint/protocol/runtime scope;
		// never carry it across a scope switch, even when sent in the same save.
		next.ContextWindow = 0
		next.ContextRetry = false
	}
	if !validContextWindow(next.ContextWindow) {
		next.ContextWindow = 0
	}
	b, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO app_settings (key, value) VALUES ('main', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, string(b))
	if err != nil {
		return next, err
	}
	if allowCredentialSync {
		_ = s.syncLegacyRouteFromSettings(ctx, curr, next, explicitNewKey, explicitClear)
	}
	return s.GetSettings(ctx, false)
}

type MemoryItem struct {
	SourceChapterID int64           `json:"sourceChapterId,omitempty"`
	NeedsReview     bool            `json:"needsReview,omitempty"`
	ID              int64           `json:"id"`
	CardID          string          `json:"cardId"`
	Category        string          `json:"category"`
	Content         string          `json:"content"`
	SourceSessionID string          `json:"sourceSessionId,omitempty"`
	SourceTurnID    int64           `json:"sourceTurnId,omitempty"`
	SourceSwipeIdx  int             `json:"sourceSwipeIndex,omitempty"`
	Importance      int             `json:"importance,omitempty"`
	Confidence      float64         `json:"confidence,omitempty"`
	MatchReason     string          `json:"matchReason,omitempty"`
	Audience        *world.Audience `json:"audience,omitempty"`
	CreatedAt       int64           `json:"createdAt"`
	UpdatedAt       int64           `json:"updatedAt,omitempty"`
}

// SetMemoryAudience records the trusted visibility audience for an existing memory.
func (s *Store) SetMemoryAudience(ctx context.Context, memoryID int64, aud world.Audience) error {
	if !aud.Valid() {
		return world.ErrInvalidCommand
	}
	raw, err := json.Marshal(aud)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE memories SET audience_json = ? WHERE id = ?`, string(raw), memoryID)
	return err
}

func parseMemoryAudienceJSON(raw string) *world.Audience {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var aud world.Audience
	if json.Unmarshal([]byte(raw), &aud) != nil || !aud.Valid() {
		return nil
	}
	return &aud
}

// AddMemory preserves the original card-scoped API while routing through the
// provenance-aware, de-duplicating memory writer as an explicit shared fact.
func (s *Store) AddMemory(ctx context.Context, cardID, category, content string) (*MemoryItem, error) {
	return s.AddMemoryWithSource(ctx, cardID, category, content, "", 0)
}

// AddMemoryWithSource saves one long-term memory keyed by card, source
// session/floor and active candidate. Replaying the same source and content
// updates its category while preserving metadata; different sources keep
// separate rows instead of taking over each other.
func (s *Store) AddMemoryWithSource(ctx context.Context, cardID, category, content, sourceSessionID string, sourceTurnID int64) (*MemoryItem, error) {
	return s.addMemory(ctx, cardID, category, content, sourceSessionID, sourceTurnID, 50, 0.8, false)
}

// AddMemoryWithMeta saves a memory with explicit importance (1..100) and
// confidence (0..1). Same-source replay updates the metadata too; different
// sources remain separate rows.
func (s *Store) AddMemoryWithMeta(ctx context.Context, cardID, category, content, sourceSessionID string, sourceTurnID int64, importance int, confidence float64) (*MemoryItem, error) {
	if importance <= 0 {
		importance = 50
	}
	if importance > 100 {
		importance = 100
	}
	if confidence < 0 {
		confidence = 0
	}
	if confidence > 1 {
		confidence = 1
	}
	if confidence == 0 {
		confidence = 0.8
	}
	return s.addMemory(ctx, cardID, category, content, sourceSessionID, sourceTurnID, importance, confidence, true)
}

// beginMemoryWrite reserves SQLite's writer before taking a read snapshot.
// A deferred read followed by a write from another handle would otherwise
// fail immediately with SQLITE_BUSY_SNAPSHOT, bypassing the busy timeout.
// No rows change, and unrelated transactions remain deferred.
func (s *Store) beginMemoryWrite(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET id=id WHERE 0`); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// addMemory routes ordinary (non-turn-transaction) writes through addMemoryTx
// in one transaction so deduplication uses the same provenance key as turn
// commit. When the source names a stored floor, its current candidate is
// resolved so replay updates only that candidate and never revives an inactive
// one; unbound test floors and explicit shared writes keep candidate 0.
func (s *Store) addMemory(ctx context.Context, cardID, category, content, sourceSessionID string, sourceTurnID int64, importance int, confidence float64, setMeta bool) (*MemoryItem, error) {
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	swipeIndex := 0
	if sourceSessionID != "" && sourceTurnID > 0 {
		var stateJSON string
		err := tx.QueryRowContext(ctx, `SELECT state_json FROM turns WHERE id = ? AND session_id = ?`, sourceTurnID, sourceSessionID).Scan(&stateJSON)
		switch {
		case err == nil:
			var st TurnState
			if strings.TrimSpace(stateJSON) != "" && json.Unmarshal([]byte(stateJSON), &st) == nil && len(st.Swipes) > 0 && st.SwipeIndex >= 0 && st.SwipeIndex < len(st.Swipes) {
				swipeIndex = st.SwipeIndex
			}
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	item, err := addMemoryTx(ctx, tx, cardID, category, content, sourceSessionID, sourceTurnID, swipeIndex, importance, confidence, setMeta, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return item, nil
}

// Deprecated: unscoped baseline for storage diagnostics only. Session callers must use SearchMemoriesVisible.
func (s *Store) SearchMemories(ctx context.Context, cardID, query string, limit int) ([]MemoryItem, error) {
	return s.searchMemories(ctx, cardID, "", 0, false, query, limit)
}

// SearchMemoriesVisible returns only memories visible in the given session:
// explicit card-level facts plus facts owned by this session, minus forgets
// active for this session. Another session's candidate memories never leak in.
func (s *Store) SearchMemoriesVisible(ctx context.Context, cardID, sessionID, query string, limit int) ([]MemoryItem, error) {
	return s.searchMemories(ctx, cardID, sessionID, 0, true, query, limit)
}

// SearchMemoriesVisibleExcludingTurn also hides memories and forgets produced by
// the turn being regenerated, so the old candidate cannot steer its replacement.
func (s *Store) SearchMemoriesVisibleExcludingTurn(ctx context.Context, cardID, sessionID string, excludeTurnID int64, query string, limit int) ([]MemoryItem, error) {
	return s.searchMemories(ctx, cardID, sessionID, excludeTurnID, true, query, limit)
}

func (s *Store) searchMemories(ctx context.Context, cardID, sessionID string, excludeTurnID int64, scoped bool, query string, limit int) ([]MemoryItem, error) {
	return searchMemoryRows(ctx, s.db, cardID, sessionID, excludeTurnID, scoped, query, limit, false)
}
func searchMemoryRows(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, cardID, sessionID string, excludeTurnID int64, scoped bool, query string, limit int, showHidden bool) ([]MemoryItem, error) {
	if limit <= 0 {
		limit = 10
	}
	query = strings.TrimSpace(query)
	where := `m.card_id = ? AND m.active = 1`
	if !scoped {
		sessionID = ""
	}
	args := []any{sessionID, cardID}
	if !showHidden {
		where += " AND COALESCE(h.hidden,0)=0"
	}
	if scoped {
		// source_turn_id = 0 memories are explicit card-level facts (legacy data
		// included) and stay shared; floor-owned memories are session-scoped.
		where += ` AND (m.source_session_id = '' OR m.source_turn_id = 0 OR m.source_session_id = ?)`
		args = append(args, sessionID)
	}
	forgetWhere := `f.card_id = m.card_id AND f.memory_id = m.id AND f.active = 1`
	forgetArgs := []any{}
	if scoped {
		forgetWhere += ` AND (f.source_session_id = '' OR f.source_session_id = ?)`
		forgetArgs = append(forgetArgs, sessionID)
	}
	if scoped && excludeTurnID > 0 {
		where += ` AND NOT (m.source_session_id = ? AND m.source_turn_id = ?)`
		args = append(args, sessionID, excludeTurnID)
		forgetWhere += ` AND NOT (f.source_session_id = ? AND f.source_turn_id = ?)`
		forgetArgs = append(forgetArgs, sessionID, excludeTurnID)
	}
	// Candidate switches replay historical tombstones. A newer session lock
	// masks them, without changing their original meaning after unlock.
	where += ` AND (COALESCE(h.locked,0)=1 OR NOT EXISTS (SELECT 1 FROM memory_forgets f WHERE ` + forgetWhere + `))`
	args = append(args, forgetArgs...)
	if query == "" {
		rows, err := db.QueryContext(ctx, `
			SELECT m.id, m.card_id, m.category, COALESCE(h.content,m.content), m.source_session_id, m.source_turn_id, COALESCE(m.source_swipe_index,0), m.importance, m.confidence, m.created_at, m.updated_at, COALESCE(o.chapter_id,0), o.memory_id IS NULL AND m.source_turn_id>0, COALESCE(m.audience_json,'')
			FROM memories m LEFT JOIN memory_heads h ON h.session_id=? AND h.memory_id=m.id LEFT JOIN memory_origins o ON o.memory_id=m.id WHERE `+where+` ORDER BY m.id DESC LIMIT ?
		`, append(args, limit)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]MemoryItem, 0, limit)
		for rows.Next() {
			var m MemoryItem
			var audRaw string
			if err := rows.Scan(&m.ID, &m.CardID, &m.Category, &m.Content, &m.SourceSessionID, &m.SourceTurnID, &m.SourceSwipeIdx, &m.Importance, &m.Confidence, &m.CreatedAt, &m.UpdatedAt, &m.SourceChapterID, &m.NeedsReview, &audRaw); err != nil {
				return nil, err
			}
			m.Audience = parseMemoryAudienceJSON(audRaw)
			out = append(out, m)
		}
		return out, rows.Err()
	}
	// Relevance-scored retrieval in Go: exact phrase > term hits > CJK bigram overlap.
	// This keeps Chinese multi-keyword recall working without requiring an FTS tokenizer.
	rows, err := db.QueryContext(ctx, `
		SELECT m.id, m.card_id, m.category, COALESCE(h.content,m.content), m.source_session_id, m.source_turn_id, COALESCE(m.source_swipe_index,0), m.importance, m.confidence, m.created_at, m.updated_at, COALESCE(o.chapter_id,0), o.memory_id IS NULL AND m.source_turn_id>0, COALESCE(m.audience_json,'')
		FROM memories m LEFT JOIN memory_heads h ON h.session_id=? AND h.memory_id=m.id LEFT JOIN memory_origins o ON o.memory_id=m.id WHERE `+where+` ORDER BY m.id DESC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []MemoryItem
	for rows.Next() {
		var m MemoryItem
		var audRaw string
		if err := rows.Scan(&m.ID, &m.CardID, &m.Category, &m.Content, &m.SourceSessionID, &m.SourceTurnID, &m.SourceSwipeIdx, &m.Importance, &m.Confidence, &m.CreatedAt, &m.UpdatedAt, &m.SourceChapterID, &m.NeedsReview, &audRaw); err != nil {
			return nil, err
		}
		m.Audience = parseMemoryAudienceJSON(audRaw)
		all = append(all, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return rankMemoryCandidates(all, query, limit), nil
}

// DeleteMemory removes one memory only when it belongs to the given card, so
// one card's script/tool can never delete another card's long-term memory.
func (s *Store) DeleteMemory(ctx context.Context, cardID string, id int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var protected int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM memory_heads WHERE memory_id=? AND (locked=1 OR previous>=0 OR hidden=1)`, id).Scan(&protected); err != nil || protected > 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_forgets WHERE memory_id = ? AND card_id = ?`, id, cardID); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ? AND card_id = ?`, id, cardID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// MemoryVisibleToSession reports whether a memory belongs to the card and is
// either an explicit shared card fact or owned by the given session.
func (s *Store) MemoryVisibleToSession(ctx context.Context, cardID, sessionID string, id int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM memories
		WHERE id = ? AND card_id = ? AND active = 1 AND NOT EXISTS(SELECT 1 FROM memory_heads WHERE session_id=? AND memory_id=memories.id AND hidden=1)
		  AND (source_session_id = '' OR source_turn_id = 0 OR source_session_id = ?)
	`, id, cardID, sessionID, sessionID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) MemoryLocked(ctx context.Context, sessionID string, id int64) (bool, error) {
	var locked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_heads WHERE session_id=? AND memory_id=? AND locked=1)`, sessionID, id).Scan(&locked)
	return locked, err
}

// DeleteMemoryForSession physically deletes a memory only when it is visible in
// the given session, so another session cannot delete floor-owned memories.
func (s *Store) DeleteMemoryForSession(ctx context.Context, cardID, sessionID string, id int64) (bool, error) {
	visible, err := s.MemoryVisibleToSession(ctx, cardID, sessionID, id)
	if err != nil || !visible {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var protected int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM memory_heads WHERE memory_id=? AND (locked=1 OR previous>=0 OR hidden=1)`, id).Scan(&protected); err != nil || protected > 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_forgets WHERE memory_id = ? AND card_id = ?`, id, cardID); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ? AND card_id = ?`, id, cardID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// LatestAssistantTurnID returns the newest assistant floor id in a formal session.
func (s *Store) LatestAssistantTurnID(ctx context.Context, sessionID string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM turns WHERE session_id = ? AND role = 'assistant' ORDER BY id DESC LIMIT 1`, sessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) DeleteLastAssistantTurn(ctx context.Context, sessionID string) error {
	if IsEphemeralSession(sessionID) {
		return s.deleteLastEphemeralAssistantTurn(sessionID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var turnID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE session_id = ? AND role = 'assistant' ORDER BY id DESC LIMIT 1`, sessionID).Scan(&turnID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if err := guardWorldEventsAtOrAfterTx(ctx, tx, sessionID, turnID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turns WHERE id = ?`, turnID); err != nil {
		return err
	}
	if err := deleteMemoriesForTurnTx(ctx, tx, sessionID, []int64{turnID}); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = s.SyncChaptersWithTurns(ctx, sessionID)
	return nil
}

// SwipeCandidate stores one generated alternative inside Turn.StateJSON.
type SwipeCandidate struct {
	Content         string          `json:"content"`
	Traces          json.RawMessage `json:"traces,omitempty"`
	PreVarsJSON     string          `json:"preVarsJson,omitempty"`
	PreWIStateJSON  string          `json:"preWiStateJson,omitempty"`
	PostVarsJSON    string          `json:"postVarsJson,omitempty"`
	PostWIStateJSON string          `json:"postWiStateJson,omitempty"`
	CreatedAt       int64           `json:"createdAt"`
}

type TurnState struct {
	Images          []MediaAttachment `json:"images,omitempty"`
	Traces          json.RawMessage   `json:"traces,omitempty"`
	Swipes          []SwipeCandidate  `json:"swipes,omitempty"`
	SwipeIndex      int               `json:"swipeIndex"`
	PreVarsJSON      string            `json:"preVarsJson,omitempty"`
	PreWIStateJSON   string            `json:"preWiStateJson,omitempty"`
	PostVarsJSON     string            `json:"postVarsJson,omitempty"`
	PostWIStateJSON  string            `json:"postWiStateJson,omitempty"`
	AppliedHookRules []string          `json:"appliedHookRules,omitempty"`
}

func (s *Store) GetTurn(ctx context.Context, turnID int64) (*Turn, error) {
	if IsEphemeralTurn(turnID) {
		return s.getEphemeralTurn(turnID)
	}
	var t Turn
	err := s.db.QueryRowContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE id = ?
	`, turnID).Scan(&t.ID, &t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) UpdateTurnContent(ctx context.Context, turnID int64, content string) (*Turn, error) {
	if IsEphemeralTurn(turnID) {
		return s.updateEphemeralTurnContent(turnID, content)
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t := &Turn{ID: turnID}
	if err = tx.QueryRowContext(ctx, `SELECT session_id,role,content,state_json,created_at FROM turns WHERE id=?`, turnID).Scan(&t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt); err != nil {
		return nil, err
	}
	if t.Content == content {
		return t, nil
	}
	if err = guardWorldEventsAtOrAfterTx(ctx, tx, t.SessionID, t.ID); err != nil {
		return nil, err
	}
	var st TurnState
	if t.StateJSON != "" {
		_ = json.Unmarshal([]byte(t.StateJSON), &st)
	}
	if len(st.Swipes) > 0 && st.SwipeIndex >= 0 && st.SwipeIndex < len(st.Swipes) {
		st.Swipes[st.SwipeIndex].Content = content
		if b, err := json.Marshal(st); err == nil {
			t.StateJSON = projectStoredTurnState(t.StateJSON, string(b))
		}
	} else {
		t.StateJSON = publicTurnState(t.StateJSON)
	}
	now := time.Now().UnixMilli()
	if err = changePages(ctx, tx, t.SessionID, t.ID, "edit", st.SwipeIndex, max(1, len(st.Swipes))); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE turns SET content = ?, state_json = ? WHERE id = ?`, content, t.StateJSON, turnID)
	if err == nil {
		// Editing content is an explicit state mutation: serialize it with any
		// in-flight turn transaction so stale snapshots cannot commit over it.
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, t.SessionID)
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	t.Content = content
	return t, nil
}

func (s *Store) DeleteTurn(ctx context.Context, turnID int64, truncateAfter bool) error {
	if IsEphemeralTurn(turnID) {
		return s.deleteEphemeralTurn(turnID, truncateAfter)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var t Turn
	if err := tx.QueryRowContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE id = ?
	`, turnID).Scan(&t.ID, &t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt); err != nil {
		return err
	}
	if err := guardWorldEventsAtOrAfterTx(ctx, tx, t.SessionID, turnID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE session_id = ? ORDER BY id ASC
	`, t.SessionID)
	if err != nil {
		return err
	}
	var turns []Turn
	for rows.Next() {
		var item Turn
		if err := rows.Scan(&item.ID, &item.SessionID, &item.Role, &item.Content, &item.StateJSON, &item.CreatedAt); err != nil {
			_ = rows.Close()
			return err
		}
		turns = append(turns, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var remaining, removed []Turn
	for _, turn := range turns {
		isRemoved := turn.ID == turnID || (truncateAfter && turn.ID >= turnID)
		if isRemoved {
			removed = append(removed, turn)
		} else {
			remaining = append(remaining, turn)
		}
	}
	if len(removed) == 0 {
		return sql.ErrNoRows
	}
	var currentVars, currentWI string
	var currentRevision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(vars_json, '{}'), COALESCE(wi_state_json, '{}'), COALESCE(state_revision,0) FROM sessions WHERE id = ?`, t.SessionID).Scan(&currentVars, &currentWI, &currentRevision); err != nil {
		return err
	}
	spec, err := loadSessionWorldSpecTx(ctx, tx, t.SessionID)
	if err != nil {
		return err
	}
	nextVars, nextWI, varsSet, wiSet := rollbackSnapshotTarget(remaining, removed, currentVars, currentWI)
	if varsSet && strings.TrimSpace(nextVars) == "" {
		nextVars = "{}"
	}
	if wiSet && strings.TrimSpace(nextWI) == "" {
		nextWI = "{}"
	}
	nextVars = stripRestoredOwnedVars(spec, nextVars)

	var delRes sql.Result
	if truncateAfter {
		delRes, err = tx.ExecContext(ctx, `DELETE FROM turns WHERE session_id = ? AND id >= ?`, t.SessionID, turnID)
	} else {
		delRes, err = tx.ExecContext(ctx, `DELETE FROM turns WHERE id = ?`, turnID)
	}
	if err != nil {
		return err
	}
	if n, err := delRes.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	if err := deleteMemoriesForTurnTx(ctx, tx, t.SessionID, turnIDsOf(removed)); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	var updRes sql.Result
	if varsSet || wiSet {
		updRes, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, wi_state_json = ?, updated_at = ?, state_revision = ? WHERE id = ? AND COALESCE(state_revision,0) = ?`, nextVars, nextWI, now, currentRevision+1, t.SessionID, currentRevision)
	} else {
		// Deleting a floor is an explicit state mutation even when no snapshot
		// exists: always advance the revision so in-flight transactions fail.
		updRes, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = ? WHERE id = ? AND COALESCE(state_revision,0) = ?`, now, currentRevision+1, t.SessionID, currentRevision)
	}
	if err != nil {
		return err
	}
	if n, err := updRes.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrTurnConflict
	}
	if varsSet && nextVars != currentVars {
		if err := insertVariableEventTx(ctx, tx, t.SessionID, 0, "turn_delete", deleteReason(turnID), currentVars, nextVars, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.SyncChaptersWithTurns(ctx, t.SessionID)
}

// CommitAssistantTurnState atomically appends an assistant turn and persists session vars + WI timed state in one transaction.
func (s *Store) CommitAssistantTurnState(ctx context.Context, sessionID, content, stateJSON, varsJSON, wiStateJSON string) (*Turn, error) {
	stateJSON = publicTurnState(stateJSON)
	if IsEphemeralSession(sessionID) {
		return s.commitEphemeralAssistantTurn(sessionID, content, stateJSON, varsJSON, wiStateJSON)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UnixMilli()
	spec, err := loadSessionWorldSpecTx(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	varsJSON = stripRestoredOwnedVars(spec, varsJSON)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO turns (session_id, role, content, state_json, created_at) VALUES (?, 'assistant', ?, ?, ?)
	`, sessionID, content, stateJSON, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()

	if varsJSON != "" && wiStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, varsJSON, wiStateJSON, now, sessionID)
	} else if varsJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, varsJSON, now, sessionID)
	} else if wiStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, wiStateJSON, now, sessionID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, sessionID)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Turn{
		ID:        id,
		SessionID: sessionID,
		Role:      "assistant",
		Content:   content,
		StateJSON: stateJSON,
		CreatedAt: now,
	}, nil
}

// AppendTurnSwipe preserves previous assistant candidate(s) and appends a newly regenerated candidate.
func (s *Store) AppendTurnSwipe(ctx context.Context, sessionID, content string, tracesRaw json.RawMessage) (*Turn, error) {
	return s.AppendTurnSwipeWithState(ctx, sessionID, content, tracesRaw, "", "", "", "")
}

// AppendTurnSwipeWithState atomically appends a swipe candidate with pre/post snapshots and updates session state.
func (s *Store) AppendTurnSwipeWithState(ctx context.Context, sessionID, content string, tracesRaw json.RawMessage, preVars, preWI, postVars, postWI string) (*Turn, error) {
	if IsEphemeralSession(sessionID) {
		return s.appendEphemeralTurnSwipe(sessionID, content, tracesRaw, preVars, preWI, postVars, postWI)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	spec, err := loadSessionWorldSpecTx(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	preVars = stripRestoredOwnedVars(spec, preVars)
	postVars = stripRestoredOwnedVars(spec, postVars)

	var last Turn
	err = tx.QueryRowContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at
		FROM turns WHERE session_id = ? ORDER BY id DESC LIMIT 1
	`, sessionID).Scan(&last.ID, &last.SessionID, &last.Role, &last.Content, &last.StateJSON, &last.CreatedAt)
	if err != nil || last.Role != "assistant" {
		_ = tx.Rollback()
		stBytes, _ := json.Marshal(TurnState{
			Traces:          tracesRaw,
			PreVarsJSON:     preVars,
			PreWIStateJSON:  preWI,
			PostVarsJSON:    postVars,
			PostWIStateJSON: postWI,
		})
		return s.CommitAssistantTurnState(ctx, sessionID, content, string(stBytes), postVars, postWI)
	}

	var st TurnState
	if last.StateJSON != "" {
		_ = json.Unmarshal([]byte(last.StateJSON), &st)
	}
	if len(st.Swipes) == 0 {
		origPostVars := stripRestoredOwnedVars(spec, st.PostVarsJSON)
		origPostWI := st.PostWIStateJSON
		origPreVars := st.PreVarsJSON
		if origPreVars == "" {
			origPreVars = preVars
		}
		origPreWI := st.PreWIStateJSON
		if origPreWI == "" {
			origPreWI = preWI
		}
		st.Swipes = append(st.Swipes, SwipeCandidate{
			Content:         last.Content,
			Traces:          st.Traces,
			PreVarsJSON:     origPreVars,
			PreWIStateJSON:  origPreWI,
			PostVarsJSON:    origPostVars,
			PostWIStateJSON: origPostWI,
			CreatedAt:       last.CreatedAt,
		})
	}
	now := time.Now().UnixMilli()
	st.Swipes = append(st.Swipes, SwipeCandidate{
		Content:         content,
		Traces:          tracesRaw,
		PreVarsJSON:     preVars,
		PreWIStateJSON:  preWI,
		PostVarsJSON:    postVars,
		PostWIStateJSON: postWI,
		CreatedAt:       now,
	})
	st.SwipeIndex = len(st.Swipes) - 1
	st.Traces = tracesRaw
	st.PreVarsJSON = preVars
	st.PreWIStateJSON = preWI
	st.PostVarsJSON = postVars
	st.PostWIStateJSON = postWI
	prior := last.StateJSON
	stateBytes, _ := json.Marshal(st)
	stateJSON := projectStoredTurnState(prior, string(stateBytes))

	if err = changePages(ctx, tx, sessionID, last.ID, "append", st.SwipeIndex, len(st.Swipes)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET content = ?, state_json = ? WHERE id = ?`, content, stateJSON, last.ID); err != nil {
		return nil, err
	}
	if postVars != "" && postWI != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, postVars, postWI, now, sessionID)
	} else if postVars != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, postVars, now, sessionID)
	} else if postWI != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, postWI, now, sessionID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, sessionID)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	last.Content = content
	last.StateJSON = stateJSON
	return &last, nil
}

func (s *Store) SwitchTurnSwipe(ctx context.Context, turnID int64, targetIdx int) (*Turn, error) {
	t, _, err := s.SwitchTurnSwipeWithSession(ctx, turnID, targetIdx)
	return t, err
}

func syncMemoriesActiveForTurnTx(ctx context.Context, tx *sql.Tx, sessionID string, turnID int64, swipeIndex int) error {
	if sessionID == "" || turnID <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE memories SET active = CASE WHEN COALESCE(source_swipe_index,0) = ? THEN 1 ELSE 0 END WHERE source_session_id = ? AND source_turn_id = ?`, swipeIndex, sessionID, turnID)
	return err
}

func syncMemoryForgetsActiveForTurnTx(ctx context.Context, tx *sql.Tx, sessionID string, turnID int64, swipeIndex int) error {
	if sessionID == "" || turnID <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE memory_forgets SET active = CASE WHEN COALESCE(source_swipe_index,0) = ? THEN 1 ELSE 0 END WHERE source_session_id = ? AND source_turn_id = ?`, swipeIndex, sessionID, turnID)
	return err
}

func swipeCandidatesHaveState(st *TurnState, cands []SwipeCandidate) bool {
	if st != nil && (strings.TrimSpace(st.PostVarsJSON) != "" || strings.TrimSpace(st.PostWIStateJSON) != "") {
		return true
	}
	for _, c := range cands {
		if strings.TrimSpace(c.PostVarsJSON) != "" || strings.TrimSpace(c.PostWIStateJSON) != "" {
			return true
		}
	}
	return false
}

func turnSwipeSideStateTx(ctx context.Context, tx *sql.Tx, sessionID string, turnID int64, st *TurnState, cands []SwipeCandidate) (bool, error) {
	if swipeCandidatesHaveState(st, cands) {
		return true, nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM message_state WHERE session_id=? AND turn_id=? AND (revision>1 OR vars_json<>'{}' OR init_from='explicit'))`, sessionID, turnID).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM memories WHERE source_session_id = ? AND source_turn_id = ?`, sessionID, turnID).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM memory_forgets WHERE source_session_id = ? AND source_turn_id = ?`, sessionID, turnID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func guardHistoricalSwipeTx(ctx context.Context, tx *sql.Tx, turnID int64, sessionID string, st *TurnState, cands []SwipeCandidate) error {
	var later int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM turns WHERE session_id = ? AND id > ? AND role<>'system'`, sessionID, turnID).Scan(&later); err != nil {
		return err
	}
	if later == 0 {
		return nil
	}
	if err := guardWorldEventsAtOrAfterTx(ctx, tx, sessionID, turnID); err != nil {
		return err
	}
	side, err := turnSwipeSideStateTx(ctx, tx, sessionID, turnID, st, cands)
	if err != nil {
		return err
	}
	if side {
		return ErrHistoricalSwipeNeedsFork
	}
	return nil
}

func insertVariableEventTx(ctx context.Context, tx *sql.Tx, sessionID string, turnID int64, source, reason, beforeJSON, afterJSON string, now int64) error {
	if strings.TrimSpace(beforeJSON) == "" {
		beforeJSON = "{}"
	}
	if strings.TrimSpace(afterJSON) == "" {
		afterJSON = "{}"
	}
	if beforeJSON == afterJSON {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO session_var_events (session_id, turn_id, source, reason, patch_json, before_json, after_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, sessionID, turnID, source, reason, BuildVariablePatch(beforeJSON, afterJSON), beforeJSON, afterJSON, now)
	return err
}

// SwitchTurnSwipeWithSession switches active swipe candidate and restores its post-turn vars/WI state in one transaction.
func (s *Store) SwitchTurnSwipeWithSession(ctx context.Context, turnID int64, targetIdx int) (*Turn, *Session, error) {
	if IsEphemeralTurn(turnID) {
		return s.switchEphemeralTurnSwipe(turnID, targetIdx)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var t Turn
	err = tx.QueryRowContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE id = ?
	`, turnID).Scan(&t.ID, &t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt)
	if err != nil {
		return nil, nil, err
	}
	var st TurnState
	if t.StateJSON != "" {
		_ = json.Unmarshal([]byte(t.StateJSON), &st)
	}
	if len(st.Swipes) == 0 {
		_ = tx.Rollback()
		sess, gErr := s.GetSession(ctx, t.SessionID)
		return &t, sess, gErr
	}
	spec, err := loadSessionWorldSpecTx(ctx, tx, t.SessionID)
	if err != nil {
		return nil, nil, err
	}
	for i := range st.Swipes {
		st.Swipes[i].PreVarsJSON = stripRestoredOwnedVars(spec, st.Swipes[i].PreVarsJSON)
		st.Swipes[i].PostVarsJSON = stripRestoredOwnedVars(spec, st.Swipes[i].PostVarsJSON)
	}
	st.PreVarsJSON = stripRestoredOwnedVars(spec, st.PreVarsJSON)
	st.PostVarsJSON = stripRestoredOwnedVars(spec, st.PostVarsJSON)
	n := len(st.Swipes)
	idx := ((targetIdx % n) + n) % n
	// Re-selecting the already-active candidate is a pure no-op, including on
	// historical floors: no content/snapshot mutation, revision bump or ledger event.
	if st.SwipeIndex >= 0 && st.SwipeIndex < n && st.SwipeIndex == idx {
		_ = tx.Rollback()
		sess, gErr := s.GetSession(ctx, t.SessionID)
		return &t, sess, gErr
	}
	if err := guardHistoricalSwipeTx(ctx, tx, t.ID, t.SessionID, &st, st.Swipes); err != nil {
		return nil, nil, err
	}
	st.SwipeIndex = idx
	cand := st.Swipes[idx]
	st.Traces = cand.Traces
	st.PreVarsJSON = cand.PreVarsJSON
	st.PreWIStateJSON = cand.PreWIStateJSON
	st.PostVarsJSON = cand.PostVarsJSON
	st.PostWIStateJSON = cand.PostWIStateJSON
	stateBytes, _ := json.Marshal(st)
	stateJSON := projectStoredTurnState(t.StateJSON, string(stateBytes))
	if err = changePages(ctx, tx, t.SessionID, t.ID, "switch", idx, n); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET content = ?, state_json = ? WHERE id = ?`, cand.Content, stateJSON, turnID); err != nil {
		return nil, nil, err
	}
	beforeVars := "{}"
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(vars_json, '{}') FROM sessions WHERE id = ?`, t.SessionID).Scan(&beforeVars); err != nil {
		return nil, nil, err
	}
	now := time.Now().UnixMilli()
	if cand.PostVarsJSON != "" && cand.PostWIStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostVarsJSON, cand.PostWIStateJSON, now, t.SessionID)
	} else if cand.PostVarsJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostVarsJSON, now, t.SessionID)
	} else if cand.PostWIStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostWIStateJSON, now, t.SessionID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, t.SessionID)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := syncMemoriesActiveForTurnTx(ctx, tx, t.SessionID, t.ID, idx); err != nil {
		return nil, nil, err
	}
	if err := syncMemoryForgetsActiveForTurnTx(ctx, tx, t.SessionID, t.ID, idx); err != nil {
		return nil, nil, err
	}
	afterVars := beforeVars
	if cand.PostVarsJSON != "" {
		afterVars = cand.PostVarsJSON
	}
	if err := insertVariableEventTx(ctx, tx, t.SessionID, t.ID, "swipe_switch", fmt.Sprintf("swipe %d", idx), beforeVars, afterVars, now); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	t.Content = cand.Content
	t.StateJSON = stateJSON
	sess, err := s.GetSession(ctx, t.SessionID)
	if err != nil {
		return nil, nil, err
	}
	return &t, sess, nil
}

// ReplaceTurnSwipes replaces a turn's swipe candidates and selects swipeIndex, syncing content and post-turn snapshots.
func (s *Store) ReplaceTurnSwipes(ctx context.Context, turnID int64, swipes []string, swipeIndex int) (*Turn, *Session, error) {
	if IsEphemeralTurn(turnID) {
		return s.replaceEphemeralTurnSwipes(turnID, swipes, swipeIndex)
	}
	if len(swipes) == 0 {
		return nil, nil, fmt.Errorf("swipes cannot be empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var t Turn
	err = tx.QueryRowContext(ctx, `
		SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE id = ?
	`, turnID).Scan(&t.ID, &t.SessionID, &t.Role, &t.Content, &t.StateJSON, &t.CreatedAt)
	if err != nil {
		return nil, nil, err
	}
	var st TurnState
	if t.StateJSON != "" {
		_ = json.Unmarshal([]byte(t.StateJSON), &st)
	}
	if err := guardWorldEventsAtOrAfterTx(ctx, tx, t.SessionID, t.ID); err != nil {
		return nil, nil, err
	}
	spec, err := loadSessionWorldSpecTx(ctx, tx, t.SessionID)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UnixMilli()
	n := len(swipes)
	idx := ((swipeIndex % n) + n) % n
	cands := make([]SwipeCandidate, n)
	for i, content := range swipes {
		if i < len(st.Swipes) {
			cands[i] = st.Swipes[i]
		} else {
			cands[i] = SwipeCandidate{CreatedAt: now}
		}
		cands[i].Content = content
		cands[i].PreVarsJSON = stripRestoredOwnedVars(spec, cands[i].PreVarsJSON)
		cands[i].PostVarsJSON = stripRestoredOwnedVars(spec, cands[i].PostVarsJSON)
	}
	if err := guardHistoricalSwipeTx(ctx, tx, t.ID, t.SessionID, &st, cands); err != nil {
		return nil, nil, err
	}
	st.Swipes = cands
	st.SwipeIndex = idx
	cand := cands[idx]
	st.Traces = cand.Traces
	st.PreVarsJSON = cand.PreVarsJSON
	st.PreWIStateJSON = cand.PreWIStateJSON
	st.PostVarsJSON = cand.PostVarsJSON
	st.PostWIStateJSON = cand.PostWIStateJSON
	stateBytes, _ := json.Marshal(st)
	stateJSON := projectStoredTurnState(t.StateJSON, string(stateBytes))
	if err = changePages(ctx, tx, t.SessionID, t.ID, "replace", idx, n); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET content = ?, state_json = ? WHERE id = ?`, cand.Content, stateJSON, turnID); err != nil {
		return nil, nil, err
	}
	beforeVars := "{}"
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(vars_json, '{}') FROM sessions WHERE id = ?`, t.SessionID).Scan(&beforeVars); err != nil {
		return nil, nil, err
	}
	if cand.PostVarsJSON != "" && cand.PostWIStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostVarsJSON, cand.PostWIStateJSON, now, t.SessionID)
	} else if cand.PostVarsJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET vars_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostVarsJSON, now, t.SessionID)
	} else if cand.PostWIStateJSON != "" {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET wi_state_json = ?, updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, cand.PostWIStateJSON, now, t.SessionID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ?, state_revision = COALESCE(state_revision,0)+1 WHERE id = ?`, now, t.SessionID)
	}
	if err != nil {
		return nil, nil, err
	}
	// Removing/truncating candidates must also drop their memories/forgets so a
	// later candidate added at the same index cannot resurrect stale facts.
	if _, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE source_session_id = ? AND source_turn_id = ? AND COALESCE(source_swipe_index,0) >= ?`, t.SessionID, t.ID, n); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_forgets WHERE source_session_id = ? AND source_turn_id = ? AND COALESCE(source_swipe_index,0) >= ?`, t.SessionID, t.ID, n); err != nil {
		return nil, nil, err
	}
	if err := syncMemoriesActiveForTurnTx(ctx, tx, t.SessionID, t.ID, idx); err != nil {
		return nil, nil, err
	}
	if err := syncMemoryForgetsActiveForTurnTx(ctx, tx, t.SessionID, t.ID, idx); err != nil {
		return nil, nil, err
	}
	afterVars := beforeVars
	if cand.PostVarsJSON != "" {
		afterVars = cand.PostVarsJSON
	}
	if err := insertVariableEventTx(ctx, tx, t.SessionID, t.ID, "swipe_replace", fmt.Sprintf("swipe %d", idx), beforeVars, afterVars, now); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	t.Content = cand.Content
	t.StateJSON = stateJSON
	sess, err := s.GetSession(ctx, t.SessionID)
	if err != nil {
		return nil, nil, err
	}
	return &t, sess, nil
}

func (s *Store) ForkSession(ctx context.Context, newID, srcSessionID string, upToTurnID int64) (*Session, error) {
	if IsEphemeralSession(srcSessionID) {
		return s.forkEphemeralSession(newID, srcSessionID, upToTurnID)
	}
	src, err := s.GetSession(ctx, srcSessionID)
	if err != nil {
		return nil, err
	}
	turns, err := s.ListTurns(ctx, srcSessionID)
	if err != nil {
		return nil, err
	}
	srcChapters, err := s.ListSessionChapters(ctx, srcSessionID)
	if err != nil {
		return nil, err
	}
	// A fork inherits the facts visible at the branch point, not the current
	// (possibly future) state of the source session. When the branch point is a
	// user floor with no snapshot, read the pre snapshot of the first pruned floor.
	forkVars := src.VarsJSON
	forkWI := "{}"
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(wi_state_json,'{}') FROM sessions WHERE id=?`, srcSessionID).Scan(&forkWI)
	if strings.TrimSpace(forkWI) == "" {
		forkWI = "{}"
	}
	var forkRemaining, forkRemoved []Turn
	for _, turn := range turns {
		if upToTurnID > 0 && turn.ID > upToTurnID {
			forkRemoved = append(forkRemoved, turn)
		} else {
			forkRemaining = append(forkRemaining, turn)
		}
	}
	var forkVarsSet bool
	forkVars, forkWI, forkVarsSet, _ = rollbackSnapshotTarget(forkRemaining, forkRemoved, forkVars, forkWI)
	if !forkVarsSet {
		var afterVars string
		q := `SELECT after_json FROM session_var_events WHERE session_id = ?`
		args := []any{srcSessionID}
		if upToTurnID > 0 {
			q += ` AND turn_id <= ?`
			args = append(args, upToTurnID)
		}
		q += ` ORDER BY id DESC LIMIT 1`
		if err := s.db.QueryRowContext(ctx, q, args...).Scan(&afterVars); err == nil && strings.TrimSpace(afterVars) != "" {
			forkVars = afterVars
		}
	}
	now := time.Now().UnixMilli()
	title := src.Title + " · 分支"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify the precomputed fork snapshots before remapping any IDs.
	actual, err := listTurnsTx(ctx, tx, srcSessionID)
	if err != nil {
		return nil, err
	}
	current, err := listChaptersTx(ctx, tx, srcSessionID)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(actual, turns) || !slices.Equal(current, srcChapters) {
		return nil, ErrTurnConflict
	}
	loreOverrides := src.LoreOverridesJSON
	if strings.TrimSpace(loreOverrides) == "" {
		loreOverrides = "{}"
	}
	wbBytes, _ := json.Marshal(src.WorldbookIDs)
	wbJSON := string(wbBytes)
	if len(src.WorldbookIDs) == 0 {
		wbJSON = "[]"
	}
	srcSpec, err := loadSessionWorldSpecTx(ctx, tx, srcSessionID)
	if err != nil {
		return nil, err
	}
	forkVars = stripRestoredOwnedVars(srcSpec, forkVars)
	srcSpecJSON, err := encodeWorldSpecSnapshot(srcSpec)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (id, card_id, title, vars_json, wi_state_json, scratch_prompt, lore_overrides_json, persona_id, worldbook_ids_json, world_spec_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, newID, src.CardID, title, forkVars, forkWI, src.ScratchPrompt, loreOverrides, src.PersonaID, wbJSON, srcSpecJSON, now, now)
	if err != nil {
		return nil, err
	}
	turnIDMap := make(map[int64]int64, len(turns))
	keptCount := 0
	for _, t := range turns {
		if upToTurnID > 0 && t.ID > upToTurnID {
			break
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO turns (session_id, role, content, state_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, newID, t.Role, t.Content, publicTurnState(t.StateJSON), t.CreatedAt)
		if err != nil {
			return nil, err
		}
		newTID, _ := res.LastInsertId()
		if err = forkPages(ctx, tx, srcSessionID, newID, t.ID, newTID); err != nil {
			return nil, err
		}
		turnIDMap[t.ID] = newTID
		keptCount++
	}
	worldThrough := int64(0)
	if upToTurnID > 0 {
		worldThrough = upToTurnID
	}
	if err = copyWorldPrefixTx(ctx, tx, srcSessionID, newID, worldThrough, turnIDMap); err != nil {
		return nil, err
	}
	chapterMap := make(map[int64]int64)
	for _, ch := range srcChapters {
		if ch.EndFloor > keptCount {
			continue
		}
		pinnedInt := 0
		if ch.Pinned {
			pinnedInt = 1
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO session_chapters (
				session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
				title, summary, state_note, hooks, pinned, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, newID, ch.ChapterIndex, turnIDMap[ch.StartTurnID], turnIDMap[ch.EndTurnID],
			ch.StartFloor, ch.EndFloor, ch.Title, ch.Summary, ch.StateNote, ch.Hooks, pinnedInt, ch.CreatedAt, now)
		if err != nil {
			return nil, err
		}
		chapterMap[ch.ID], err = res.LastInsertId()
		if err != nil {
			return nil, err
		}
	}
	// Copy session-owned memories up to the fork point and remap their provenance
	// to the new session/turns. Explicit card-level facts (source_session_id = '')
	// stay shared and are not duplicated.
	memRows, err := tx.QueryContext(ctx, `SELECT id, category, content, source_turn_id, importance, confidence, COALESCE(source_swipe_index,0), active, created_at, updated_at, (SELECT chapter_id FROM memory_origins WHERE memory_id=memories.id) FROM memories WHERE card_id = ? AND source_session_id = ? ORDER BY id ASC`, src.CardID, srcSessionID)
	if err != nil {
		return nil, err
	}
	type rawMemory struct {
		chapter                       sql.NullInt64
		id, sourceTurnID              int64
		category, content             string
		importance, confidence        float64
		swipeIndex, active, createdAt int64
		updatedAt                     int64
	}
	var memories []rawMemory
	for memRows.Next() {
		var m rawMemory
		if err := memRows.Scan(&m.id, &m.category, &m.content, &m.sourceTurnID, &m.importance, &m.confidence, &m.swipeIndex, &m.active, &m.createdAt, &m.updatedAt, &m.chapter); err != nil {
			_ = memRows.Close()
			return nil, err
		}
		memories = append(memories, m)
	}
	if err := memRows.Err(); err != nil {
		_ = memRows.Close()
		return nil, err
	}
	_ = memRows.Close()
	memoryIDMap := make(map[int64]int64, len(memories))
	for _, m := range memories {
		if m.sourceTurnID <= 0 {
			continue // card-level legacy fact, shared across branches
		}
		mappedTID, keep := turnIDMap[m.sourceTurnID]
		if !keep {
			continue // memory produced after the branch point
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO memories (card_id, category, content, source_session_id, source_turn_id, source_swipe_index, importance, confidence, active, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, src.CardID, m.category, m.content, newID, mappedTID, m.swipeIndex, m.importance, m.confidence, m.active, m.createdAt, m.updatedAt)
		if err != nil {
			return nil, err
		}
		newMemoryID, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		if m.chapter.Valid {
			target := int64(0)
			if m.chapter.Int64 > 0 {
				var ok bool
				target, ok = chapterMap[m.chapter.Int64]
				if !ok {
					return nil, ErrTurnConflict
				}
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO memory_origins(memory_id,chapter_id) VALUES(?,?)`, newMemoryID, target); err != nil {
				return nil, err
			}
		}
		memoryIDMap[m.id] = newMemoryID
	}
	// Copy forget tombstones for both remapped floor memories and shared
	// card-level memories targeted by this session; out-of-scope targets are
	// ignored so a legacy cross-session tombstone never becomes deletable here.
	fRows, err := tx.QueryContext(ctx, `SELECT memory_id, source_turn_id, COALESCE(source_swipe_index,0), active, created_at FROM memory_forgets WHERE card_id = ? AND source_session_id = ? ORDER BY id ASC`, src.CardID, srcSessionID)
	if err != nil {
		return nil, err
	}
	type rawForget struct {
		memoryID                    int64
		sourceTurnID                int64
		swipeIndex, active, created int64
	}
	var forgets []rawForget
	for fRows.Next() {
		var f rawForget
		if err := fRows.Scan(&f.memoryID, &f.sourceTurnID, &f.swipeIndex, &f.active, &f.created); err != nil {
			_ = fRows.Close()
			return nil, err
		}
		forgets = append(forgets, f)
	}
	if err := fRows.Err(); err != nil {
		_ = fRows.Close()
		return nil, err
	}
	_ = fRows.Close()
	for _, f := range forgets {
		targetMemoryID, copied := memoryIDMap[f.memoryID]
		if !copied {
			var memSession string
			var memTurn int64
			err := tx.QueryRowContext(ctx, `SELECT source_session_id, source_turn_id FROM memories WHERE id = ? AND card_id = ?`, f.memoryID, src.CardID).Scan(&memSession, &memTurn)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !(strings.TrimSpace(memSession) == "" || memTurn == 0) {
				continue
			}
			targetMemoryID = f.memoryID
		}
		forgetTurnID := int64(0)
		if f.sourceTurnID > 0 {
			var keep bool
			forgetTurnID, keep = turnIDMap[f.sourceTurnID]
			if !keep {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_forgets (card_id, memory_id, source_session_id, source_turn_id, source_swipe_index, active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, src.CardID, targetMemoryID, newID, forgetTurnID, f.swipeIndex, f.active, f.created); err != nil {
			return nil, err
		}
	}
	if err = forkMemoryChanges(ctx, tx, srcSessionID, newID, memoryIDMap, turnIDMap); err != nil {
		return nil, err
	}
	// Copy the source session's variable ledger so the fork remains auditable.
	evRows, err := tx.QueryContext(ctx, `SELECT session_id, turn_id, source, reason, patch_json, before_json, after_json, created_at FROM session_var_events WHERE session_id = ? ORDER BY id ASC`, srcSessionID)
	if err != nil {
		return nil, err
	}
	type rawVarEvent struct {
		turnID                                       int64
		source, reason, patch, beforeJSON, afterJSON string
		createdAt                                    int64
	}
	var events []rawVarEvent
	for evRows.Next() {
		var re rawVarEvent
		var ignoredSession string
		if err := evRows.Scan(&ignoredSession, &re.turnID, &re.source, &re.reason, &re.patch, &re.beforeJSON, &re.afterJSON, &re.createdAt); err != nil {
			_ = evRows.Close()
			return nil, err
		}
		events = append(events, re)
	}
	if err := evRows.Err(); err != nil {
		_ = evRows.Close()
		return nil, err
	}
	_ = evRows.Close()
	for _, re := range events {
		mappedTID, keep := turnIDMap[re.turnID]
		if re.turnID > 0 && !keep {
			continue // event after the fork point (or from removed turns)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_var_events (session_id, turn_id, source, reason, patch_json, before_json, after_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, newID, mappedTID, re.source, re.reason, re.patch, re.beforeJSON, re.afterJSON, re.createdAt); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, newID)
}

type SavedPreset struct {
	Name             string                   `json:"name"`
	Builtin          bool                     `json:"builtin,omitempty"`
	Description      string                   `json:"description,omitempty"`
	StylePrompt      string                   `json:"stylePrompt"`
	Temperature      float64                  `json:"temperature"`
	Entries          []card.PresetEntry       `json:"entries,omitempty"`
	RegexScripts     []card.RegexRule         `json:"regexScripts,omitempty"`
	HasRequestScript bool                     `json:"hasRequestScript,omitempty"`
	ScriptHint       string                   `json:"scriptHint,omitempty"`
	Sampling         card.PresetSampling      `json:"sampling,omitempty"`
	Compatibility    card.PresetCompatibility `json:"compatibility,omitempty"`
	Scripts          card.PresetScripts       `json:"scripts,omitempty"`
	UpdatedAt        int64                    `json:"updatedAt"`
}

func (s *Store) UpsertPreset(ctx context.Context, name, stylePrompt string, temp float64) (*SavedPreset, error) {
	return s.UpsertParsedPreset(ctx, &card.ParsedPreset{
		Name:        name,
		StylePrompt: stylePrompt,
		Temperature: temp,
	})
}

func (s *Store) UpsertParsedPreset(ctx context.Context, parsed *card.ParsedPreset) (*SavedPreset, error) {
	if parsed == nil || strings.TrimSpace(parsed.Name) == "" {
		return nil, fmt.Errorf("preset name required")
	}
	now := time.Now().UnixMilli()
	temp := parsed.Temperature
	if temp <= 0 {
		temp = 0.85
	}
	style := parsed.StylePrompt
	if len(parsed.Entries) > 0 {
		style = card.RenderPreHistoryPrompt(parsed.Entries)
	}
	entriesBytes, _ := json.Marshal(parsed.Entries)
	if len(entriesBytes) == 0 || string(entriesBytes) == "null" {
		entriesBytes = []byte("[]")
	}
	regexBytes, _ := json.Marshal(parsed.RegexScripts)
	if len(regexBytes) == 0 || string(regexBytes) == "null" {
		regexBytes = []byte("[]")
	}
	hasScriptInt := 0
	if parsed.HasRequestScript {
		hasScriptInt = 1
	}
	samplingBytes, _ := json.Marshal(parsed.Sampling)
	if len(samplingBytes) == 0 || string(samplingBytes) == "null" {
		samplingBytes = []byte("{}")
	}
	compatBytes, _ := json.Marshal(parsed.Compatibility)
	if len(compatBytes) == 0 || string(compatBytes) == "null" {
		compatBytes = []byte("{}")
	}
	scriptsBytes, _ := json.Marshal(parsed.Scripts)
	if len(scriptsBytes) == 0 || string(scriptsBytes) == "null" {
		scriptsBytes = []byte("{}")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO presets (name, style_prompt, temperature, entries_json, regex_json, has_script, script_hint, sampling_json, compat_json, scripts_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			style_prompt=excluded.style_prompt,
			temperature=excluded.temperature,
			entries_json=excluded.entries_json,
			regex_json=excluded.regex_json,
			has_script=excluded.has_script,
			script_hint=excluded.script_hint,
			sampling_json=excluded.sampling_json,
			compat_json=excluded.compat_json,
			scripts_json=excluded.scripts_json,
			updated_at=excluded.updated_at
	`, parsed.Name, style, temp, string(entriesBytes), string(regexBytes), hasScriptInt, parsed.ScriptHint, string(samplingBytes), string(compatBytes), string(scriptsBytes), now)
	if err != nil {
		return nil, err
	}
	return &SavedPreset{
		Name:             parsed.Name,
		Builtin:          parsed.Builtin,
		Description:      parsed.Description,
		StylePrompt:      style,
		Temperature:      temp,
		Entries:          parsed.Entries,
		RegexScripts:     parsed.RegexScripts,
		HasRequestScript: parsed.HasRequestScript,
		ScriptHint:       parsed.ScriptHint,
		Sampling:         parsed.Sampling,
		Compatibility:    parsed.Compatibility,
		Scripts:          parsed.Scripts,
		UpdatedAt:        now,
	}, nil
}

func (s *Store) UpdatePresetEntries(ctx context.Context, name string, entries []card.PresetEntry) (*SavedPreset, error) {
	existing, err := s.GetPreset(ctx, name)
	if err != nil || existing == nil {
		return nil, fmt.Errorf("未找到预设: %s", name)
	}
	return s.UpsertParsedPreset(ctx, &card.ParsedPreset{
		Name:             existing.Name,
		Builtin:          existing.Builtin,
		Description:      existing.Description,
		Temperature:      existing.Temperature,
		Entries:          entries,
		RegexScripts:     existing.RegexScripts,
		HasRequestScript: existing.HasRequestScript,
		ScriptHint:       existing.ScriptHint,
		Sampling:         existing.Sampling,
		Compatibility:    existing.Compatibility,
		Scripts:          existing.Scripts,
	})
}

func (s *Store) GetPreset(ctx context.Context, name string) (*SavedPreset, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	list, err := s.ListPresets(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Name == name {
			return &list[i], nil
		}
	}
	return nil, nil
}

func (s *Store) ListPresets(ctx context.Context) ([]SavedPreset, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, style_prompt, temperature, entries_json, regex_json, has_script, script_hint, sampling_json, compat_json, scripts_json, updated_at
		FROM presets ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	dbByName := make(map[string]SavedPreset)
	dbList := make([]SavedPreset, 0)
	for rows.Next() {
		var (
			p            SavedPreset
			entriesJSON  string
			regexJSON    string
			samplingJSON string
			compatJSON   string
			scriptsJSON  string
			hasScript    int
		)
		if err := rows.Scan(&p.Name, &p.StylePrompt, &p.Temperature, &entriesJSON, &regexJSON, &hasScript, &p.ScriptHint, &samplingJSON, &compatJSON, &scriptsJSON, &p.UpdatedAt); err != nil {
			return nil, err
		}
		if samplingJSON != "" && samplingJSON != "{}" {
			_ = json.Unmarshal([]byte(samplingJSON), &p.Sampling)
		}
		if compatJSON != "" && compatJSON != "{}" {
			_ = json.Unmarshal([]byte(compatJSON), &p.Compatibility)
		}
		if scriptsJSON != "" && scriptsJSON != "{}" {
			_ = json.Unmarshal([]byte(scriptsJSON), &p.Scripts)
		}
		if entriesJSON != "" && entriesJSON != "[]" {
			_ = json.Unmarshal([]byte(entriesJSON), &p.Entries)
		}
		if regexJSON != "" && regexJSON != "[]" {
			_ = json.Unmarshal([]byte(regexJSON), &p.RegexScripts)
		}
		p.HasRequestScript = hasScript != 0
		dbByName[p.Name] = p
		dbList = append(dbList, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	builtins := card.BuiltinAgentPresets()
	builtinNames := make(map[string]bool, len(builtins))
	out := make([]SavedPreset, 0, len(builtins)+len(dbList))
	for _, bp := range builtins {
		builtinNames[bp.Name] = true
		if custom, ok := dbByName[bp.Name]; ok {
			custom.Builtin = true
			custom.Description = bp.Description
			out = append(out, custom)
		} else {
			out = append(out, SavedPreset{
				Name:          bp.Name,
				Builtin:       true,
				Description:   bp.Description,
				StylePrompt:   bp.StylePrompt,
				Temperature:   bp.Temperature,
				Entries:       bp.Entries,
				Sampling:      bp.Sampling,
				Compatibility: bp.Compatibility,
				Scripts:       bp.Scripts,
			})
		}
	}
	for _, dp := range dbList {
		if builtinNames[dp.Name] {
			continue
		}
		out = append(out, dp)
	}
	return out, nil
}

func (s *Store) DeletePreset(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM presets WHERE name = ?`, name)
	return err
}
