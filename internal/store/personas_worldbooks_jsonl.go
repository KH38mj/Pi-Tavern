package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

var storeIDSeq atomic.Uint64

func nextStoreID(prefix string) string {
	return fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano(), storeIDSeq.Add(1))
}

// MediaAttachment represents an inline base64 image attached to a user turn (for Pi RPC & OpenAI/Gemini vision).
type MediaAttachment struct {
	MimeType string `json:"mimeType"` // e.g. "image/png", "image/jpeg", "image/webp"
	Data     string `json:"data"`     // raw base64 payload (without data:...;base64, prefix)
	Name     string `json:"name,omitempty"`
}

// DataURL returns a browser-renderable `data:<mime>;base64,<data>` URI.
func (m MediaAttachment) DataURL() string {
	mime := strings.TrimSpace(m.MimeType)
	if mime == "" {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + strings.TrimSpace(m.Data)
}

// ParseDataURL splits a `data:image/png;base64,iVBOR...` string (or raw base64) into a validated MediaAttachment.
func ParseDataURL(raw string, name string) (MediaAttachment, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return MediaAttachment{}, errors.New("空图片数据")
	}
	mime := "image/png"
	b64 := s
	if strings.HasPrefix(s, "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return MediaAttachment{}, errors.New("无效的 data URL 格式")
		}
		header := s[5:comma]
		b64 = strings.TrimSpace(s[comma+1:])
		if semi := strings.IndexByte(header, ';'); semi >= 0 {
			if m := strings.TrimSpace(header[:semi]); m != "" {
				mime = m
			}
		} else if m := strings.TrimSpace(header); m != "" {
			mime = m
		}
	}
	if !strings.HasPrefix(strings.ToLower(mime), "image/") {
		return MediaAttachment{}, fmt.Errorf("不支持的图片类型: %s", mime)
	}
	// Strip whitespace/newlines and verify valid base64
	b64 = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, b64)
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return MediaAttachment{}, fmt.Errorf("Base64 解码失败: %w", err)
	}
	if len(decoded) == 0 {
		return MediaAttachment{}, errors.New("图片内容为空")
	}
	if len(decoded) > 12*1024*1024 {
		return MediaAttachment{}, errors.New("单张图片大小不能超过 12MB")
	}
	return MediaAttachment{
		MimeType: strings.ToLower(mime),
		Data:     b64,
		Name:     strings.TrimSpace(name),
	}, nil
}

// ExtractTurnImages parses MediaAttachment items stored inside Turn.StateJSON (`TurnState.Images`).
func ExtractTurnImages(stateJSON string) []MediaAttachment {
	if strings.TrimSpace(stateJSON) == "" || !strings.Contains(stateJSON, `"images"`) {
		return nil
	}
	var st TurnState
	if json.Unmarshal([]byte(stateJSON), &st) != nil || len(st.Images) == 0 {
		return nil
	}
	return st.Images
}

// ============================================================================
// 1. User Personas (多主控人设卡库 + 头像 + 默认主控 + 会话级独立绑定)
// ============================================================================

type Persona struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Avatar      string `json:"avatar,omitempty"` // data:image/...;base64,...
	Description string `json:"description"`
	IsDefault   bool   `json:"isDefault"`
	CreatedAt   int64  `json:"createdAt"`
	UpdatedAt   int64  `json:"updatedAt"`
}

func (s *Store) ListPersonas(ctx context.Context) ([]Persona, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, avatar, description, is_default, created_at, updated_at
		FROM personas
		ORDER BY is_default DESC, updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Persona, 0)
	for rows.Next() {
		var p Persona
		var defInt int
		if err := rows.Scan(&p.ID, &p.Name, &p.Avatar, &p.Description, &defInt, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.IsDefault = defInt != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Lazy-bootstrap default persona from AppSettings if table is empty and user already customized UserName/UserPersona
	if len(out) == 0 {
		cfg, _ := s.GetSettings(ctx, false)
		uName := strings.TrimSpace(cfg.UserName)
		uDesc := strings.TrimSpace(cfg.UserPersona)
		if (uName != "" && uName != "Player") || uDesc != "" {
			if uName == "" {
				uName = "Player"
			}
			seeded, sErr := s.UpsertPersona(ctx, Persona{
				ID:          "p_default",
				Name:        uName,
				Description: uDesc,
				IsDefault:   true,
			})
			if sErr == nil && seeded != nil {
				out = append(out, *seeded)
			}
		}
	}
	return out, nil
}

func (s *Store) GetPersona(ctx context.Context, id string) (*Persona, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	var p Persona
	var defInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, avatar, description, is_default, created_at, updated_at
		FROM personas WHERE id = ?
	`, id).Scan(&p.ID, &p.Name, &p.Avatar, &p.Description, &defInt, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.IsDefault = defInt != 0
	return &p, nil
}

func (s *Store) GetDefaultPersona(ctx context.Context) (*Persona, error) {
	var p Persona
	var defInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, avatar, description, is_default, created_at, updated_at
		FROM personas WHERE is_default = 1 ORDER BY updated_at DESC LIMIT 1
	`).Scan(&p.ID, &p.Name, &p.Avatar, &p.Description, &defInt, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.IsDefault = true
	return &p, nil
}

// ResolveEffectivePersona resolves the active user name, description, avatar and persona object for a session:
// Session.PersonaID -> DefaultPersona -> AppSettings fallback.
func (s *Store) ResolveEffectivePersona(ctx context.Context, sess *Session, cfg AppSettings) (userName string, personaDesc string, avatar string, active *Persona) {
	if sess != nil && strings.TrimSpace(sess.PersonaID) != "" {
		if p, err := s.GetPersona(ctx, sess.PersonaID); err == nil && p != nil {
			uName := strings.TrimSpace(p.Name)
			if uName == "" {
				uName = "Player"
			}
			return uName, strings.TrimSpace(p.Description), p.Avatar, p
		}
	}
	if defP, err := s.GetDefaultPersona(ctx); err == nil && defP != nil {
		uName := strings.TrimSpace(defP.Name)
		if uName == "" {
			uName = "Player"
		}
		return uName, strings.TrimSpace(defP.Description), defP.Avatar, defP
	}
	uName := strings.TrimSpace(cfg.UserName)
	if uName == "" {
		uName = "Player"
	}
	return uName, strings.TrimSpace(cfg.UserPersona), "", nil
}

func (s *Store) UpsertPersona(ctx context.Context, p Persona) (*Persona, error) {
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		p.ID = nextStoreID("p")
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return nil, errors.New("主控名称不能为空")
	}
	p.Description = strings.TrimSpace(p.Description)
	p.Avatar = strings.TrimSpace(p.Avatar)
	if p.Avatar != "" && !strings.HasPrefix(p.Avatar, "data:image/") {
		return nil, errors.New("头像格式必须是 data:image/... URI")
	}
	now := time.Now().UnixMilli()

	// If no personas exist yet, make the first one default automatically
	var count int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personas`).Scan(&count)
	if count == 0 {
		p.IsDefault = true
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if p.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE personas SET is_default = 0 WHERE id != ?`, p.ID); err != nil {
			return nil, err
		}
	}
	defInt := 0
	if p.IsDefault {
		defInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO personas (id, name, avatar, description, is_default, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			avatar=excluded.avatar,
			description=excluded.description,
			is_default=excluded.is_default,
			updated_at=excluded.updated_at
	`, p.ID, p.Name, p.Avatar, p.Description, defInt, now, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Keep legacy AppSettings.UserName / UserPersona synchronized when updating default persona
	// without touching route credentials or legacy APIKey authorization.
	if p.IsDefault {
		_, _ = s.UpdateSettingsPreferences(ctx, func(cfg *AppSettings) {
			cfg.UserName = p.Name
			cfg.UserPersona = p.Description
		})
	}
	return s.GetPersona(ctx, p.ID)
}

func (s *Store) DeletePersona(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET persona_id = '' WHERE persona_id = ?`, id)
	s.ephMu.Lock()
	for _, entry := range s.ephSessions {
		if entry.session.PersonaID == id {
			entry.session.PersonaID = ""
		}
	}
	s.ephMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM personas WHERE id = ?`, id)
	return err
}

func (s *Store) UpdateSessionPersona(ctx context.Context, sessionID, personaID string) (*Session, error) {
	personaID = strings.TrimSpace(personaID)
	if personaID != "" {
		if p, err := s.GetPersona(ctx, personaID); err != nil || p == nil {
			return nil, errors.New("未找到指定的主控人设")
		}
	}
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		entry.session.PersonaID = personaID
		entry.session.UpdatedAt = time.Now().UnixMilli()
		return cloneSession(entry.session), nil
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET persona_id = ?, updated_at = ? WHERE id = ?`, personaID, now, sessionID); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

// ============================================================================
// 2. Standalone Worldbooks (外置独立世界书导入 + 全局常驻开关 + 单局勾选挂载)
// ============================================================================

type StandaloneWorldbook struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	EntryCount    int                     `json:"entryCount"`
	GlobalEnabled bool                    `json:"globalEnabled"`
	Entries       []card.LoreEntrySummary `json:"entries,omitempty"`
	CreatedAt     int64                   `json:"createdAt"`
	UpdatedAt     int64                   `json:"updatedAt"`
}

func (s *Store) UpsertWorldbook(ctx context.Context, id, name string, entries []card.LoreEntrySummary, globalEnabled bool) (*StandaloneWorldbook, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("世界书名称不能为空")
	}
	if len(entries) == 0 {
		return nil, errors.New("世界书词条不能为空")
	}
	// If a worldbook with the same name already exists and id is empty, update in place so re-uploading refreshes cleanly!
	if strings.TrimSpace(id) == "" {
		var existingID string
		var existingGlobal int
		if err := s.db.QueryRowContext(ctx, `SELECT id, global_enabled FROM worldbooks WHERE name = ? LIMIT 1`, name).Scan(&existingID, &existingGlobal); err == nil && existingID != "" {
			id = existingID
			if existingGlobal != 0 {
				globalEnabled = true
			}
		} else {
			id = fmt.Sprintf("wb_%d", time.Now().UnixNano())
		}
	}
	for i := range entries {
		entries[i].World = name
	}
	entriesBytes, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	globInt := 0
	if globalEnabled {
		globInt = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO worldbooks (id, name, entries_json, entry_count, global_enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			entries_json=excluded.entries_json,
			entry_count=excluded.entry_count,
			global_enabled=excluded.global_enabled,
			updated_at=excluded.updated_at
	`, id, name, string(entriesBytes), len(entries), globInt, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetWorldbook(ctx, id, false)
}

func (s *Store) ListWorldbooks(ctx context.Context, includeEntries bool) ([]StandaloneWorldbook, error) {
	query := `SELECT id, name, entry_count, global_enabled, created_at, updated_at, '' FROM worldbooks ORDER BY global_enabled DESC, updated_at DESC`
	if includeEntries {
		query = `SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json FROM worldbooks ORDER BY global_enabled DESC, updated_at DESC`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StandaloneWorldbook, 0)
	for rows.Next() {
		var wb StandaloneWorldbook
		var globInt int
		var rawEntries string
		if err := rows.Scan(&wb.ID, &wb.Name, &wb.EntryCount, &globInt, &wb.CreatedAt, &wb.UpdatedAt, &rawEntries); err != nil {
			return nil, err
		}
		wb.GlobalEnabled = globInt != 0
		if includeEntries && rawEntries != "" {
			_ = json.Unmarshal([]byte(rawEntries), &wb.Entries)
		}
		out = append(out, wb)
	}
	return out, rows.Err()
}

func (s *Store) GetWorldbook(ctx context.Context, id string, includeEntries bool) (*StandaloneWorldbook, error) {
	var wb StandaloneWorldbook
	var globInt int
	var rawEntries string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
		FROM worldbooks WHERE id = ?
	`, strings.TrimSpace(id)).Scan(&wb.ID, &wb.Name, &wb.EntryCount, &globInt, &wb.CreatedAt, &wb.UpdatedAt, &rawEntries)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	wb.GlobalEnabled = globInt != 0
	if includeEntries && rawEntries != "" {
		_ = json.Unmarshal([]byte(rawEntries), &wb.Entries)
	}
	return &wb, nil
}

func (s *Store) SetWorldbookGlobal(ctx context.Context, id string, globalEnabled bool) (*StandaloneWorldbook, error) {
	globInt := 0
	if globalEnabled {
		globInt = 1
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE worldbooks SET global_enabled = ?, updated_at = ? WHERE id = ?`, globInt, now, strings.TrimSpace(id)); err != nil {
		return nil, err
	}
	return s.GetWorldbook(ctx, id, false)
}

func (s *Store) DeleteWorldbook(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM worldbooks WHERE id = ?`, strings.TrimSpace(id))
	return err
}

func (s *Store) UpdateSessionWorldbooks(ctx context.Context, sessionID string, wbIDs []string) (*Session, error) {
	seen := make(map[string]bool, len(wbIDs))
	cleaned := make([]string, 0, len(wbIDs))
	for _, raw := range wbIDs {
		id := strings.TrimSpace(raw)
		if id != "" && !seen[id] {
			seen[id] = true
			cleaned = append(cleaned, id)
		}
	}
	b, _ := json.Marshal(cleaned)
	encoded := string(b)
	if len(cleaned) == 0 {
		encoded = "[]"
	}
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		entry.session.WorldbookIDs = cleaned
		entry.session.UpdatedAt = time.Now().UnixMilli()
		return cloneSession(entry.session), nil
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET worldbook_ids_json = ?, updated_at = ? WHERE id = ?`, encoded, now, sessionID); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

const activeWorldbookIDBatchSize = 500

func scanWorldbookRows(rows *sql.Rows, includeEntries bool) ([]StandaloneWorldbook, error) {
	out := make([]StandaloneWorldbook, 0)
	for rows.Next() {
		var wb StandaloneWorldbook
		var globInt int
		var rawEntries string
		if err := rows.Scan(&wb.ID, &wb.Name, &wb.EntryCount, &globInt, &wb.CreatedAt, &wb.UpdatedAt, &rawEntries); err != nil {
			return nil, err
		}
		wb.GlobalEnabled = globInt != 0
		if includeEntries && rawEntries != "" {
			_ = json.Unmarshal([]byte(rawEntries), &wb.Entries)
		}
		out = append(out, wb)
	}
	return out, rows.Err()
}

func (s *Store) listActiveWorldbooks(ctx context.Context, boundIDs []string) ([]StandaloneWorldbook, error) {
	if len(boundIDs) == 0 {
		rows, err := s.db.QueryContext(ctx, `
			SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
			FROM worldbooks
			WHERE global_enabled < 0 OR global_enabled > 0
			ORDER BY global_enabled DESC, updated_at DESC
		`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanWorldbookRows(rows, true)
	}
	if len(boundIDs) <= activeWorldbookIDBatchSize {
		placeholders := make([]string, len(boundIDs))
		args := make([]any, len(boundIDs))
		for i, id := range boundIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		query := `
			SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
			FROM worldbooks
			WHERE global_enabled < 0 OR global_enabled > 0 OR id IN (` + strings.Join(placeholders, ",") + `)
			ORDER BY global_enabled DESC, updated_at DESC
		`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanWorldbookRows(rows, true)
	}

	// Large bound ID lists: fetch globally enabled rows first, then non-global bound rows in batches.
	out, err := s.listActiveWorldbooks(ctx, nil)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(boundIDs); start += activeWorldbookIDBatchSize {
		end := start + activeWorldbookIDBatchSize
		if end > len(boundIDs) {
			end = len(boundIDs)
		}
		chunk := boundIDs[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		query := `
			SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
			FROM worldbooks
			WHERE global_enabled = 0 AND id IN (` + strings.Join(placeholders, ",") + `)
		`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		batch, scanErr := scanWorldbookRows(rows, true)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, batch...)
	}
	slices.SortStableFunc(out, func(a, b StandaloneWorldbook) int {
		if a.GlobalEnabled != b.GlobalEnabled {
			if a.GlobalEnabled {
				return -1
			}
			return 1
		}
		if a.UpdatedAt > b.UpdatedAt {
			return -1
		}
		if a.UpdatedAt < b.UpdatedAt {
			return 1
		}
		return 0
	})
	return out, nil
}

// ResolveActiveWorldbookEntries returns all LoreEntrySummary items from (GlobalEnabled worldbooks ∪ Session.WorldbookIDs),
// stamping deterministic prefixed UIDs (`ext:<wbID>:<uid>`) so they never collide with card-embedded UIDs in timed sticky/override maps.
func (s *Store) ResolveActiveWorldbookEntries(ctx context.Context, sess *Session) ([]card.LoreEntrySummary, []StandaloneWorldbook) {
	var boundIDs []string
	if sess != nil && len(sess.WorldbookIDs) > 0 {
		seen := make(map[string]struct{}, len(sess.WorldbookIDs))
		boundIDs = make([]string, 0, len(sess.WorldbookIDs))
		for _, raw := range sess.WorldbookIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			boundIDs = append(boundIDs, id)
		}
	}
	active, err := s.listActiveWorldbooks(ctx, boundIDs)
	if err != nil || len(active) == 0 {
		return nil, nil
	}
	var merged []card.LoreEntrySummary
	activeBooks := make([]StandaloneWorldbook, 0, len(active))
	for _, wb := range active {
		meta := wb
		meta.Entries = nil
		activeBooks = append(activeBooks, meta)
		for i, e := range wb.Entries {
			cp := e
			cp.World = wb.Name
			cp.UID = fmt.Sprintf("ext:%s:%d:%v", wb.ID, i, e.UID)
			merged = append(merged, cp)
		}
	}
	return merged, activeBooks
}

// ============================================================================
// 4. SillyTavern `.jsonl` Chat Import & Export (100% 双向无损搬家，含 Swipes & MVU 变量)
// ============================================================================

// ExportSillyTavernJSONL serializes a session (and all turns, swipes, images, and MVU variables) into standard SillyTavern `.jsonl` format.
func (s *Store) ExportSillyTavernJSONL(ctx context.Context, sessionID string) ([]byte, string, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	turns, err := s.ListTurns(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	cfg, _ := s.GetSettings(ctx, false)
	userName, _, _, _ := s.ResolveEffectivePersona(ctx, sess, cfg)
	charName := strings.TrimSpace(sess.CardName)
	if charName == "" || sess.CardID == ScratchCardID {
		charName = "Assistant"
	}

	var varsObj map[string]any
	if strings.TrimSpace(sess.VarsJSON) != "" && sess.VarsJSON != "{}" {
		_ = json.Unmarshal([]byte(sess.VarsJSON), &varsObj)
	}

	var buf bytes.Buffer
	encLine := func(v any) error {
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		buf.Write(b)
		buf.WriteByte('\n')
		return nil
	}

	// Line 0: SillyTavern chat header metadata
	chatMeta := map[string]any{
		"pi_tavern_session_id": sess.ID,
		"pi_tavern_title":      sess.Title,
	}
	if len(varsObj) > 0 {
		chatMeta["variables"] = varsObj
	}
	header := map[string]any{
		"user_name":      userName,
		"character_name": charName,
		"create_date":    time.UnixMilli(sess.CreatedAt).Format("2006-01-02@15h04m05s"),
		"chat_metadata":  chatMeta,
	}
	if err := encLine(header); err != nil {
		return nil, "", err
	}

	for idx, t := range turns {
		isUser := t.Role == "user"
		isSystem := t.Role == "system"
		speaker := charName
		if isUser {
			speaker = userName
		} else if isSystem {
			speaker = "System"
		}
		var st TurnState
		if t.StateJSON != "" {
			_ = json.Unmarshal([]byte(t.StateJSON), &st)
		}
		swipes := make([]string, 0, max(1, len(st.Swipes)))
		swipeIdx := 0
		if len(st.Swipes) > 0 {
			for _, sc := range st.Swipes {
				swipes = append(swipes, sc.Content)
			}
			if st.SwipeIndex >= 0 && st.SwipeIndex < len(swipes) {
				swipeIdx = st.SwipeIndex
			}
		} else {
			swipes = append(swipes, t.Content)
		}

		extra := map[string]any{}
		if len(st.Images) > 0 {
			if len(st.Images) == 1 {
				extra["image"] = st.Images[0].DataURL()
			} else {
				urls := make([]string, 0, len(st.Images))
				for _, im := range st.Images {
					urls = append(urls, im.DataURL())
				}
				extra["images"] = urls
				extra["image"] = urls[0]
			}
		}

		row := map[string]any{
			"name":      speaker,
			"is_user":   isUser,
			"is_system": isSystem,
			"send_date": time.UnixMilli(t.CreatedAt).Format(time.RFC3339),
			"mes":       t.Content,
			"swipe_id":  swipeIdx,
			"swipes":    swipes,
		}
		if len(extra) > 0 {
			row["extra"] = extra
		}
		// Attach latest session variables on the final turn (matches MVU / ST convention)
		if idx == len(turns)-1 && len(varsObj) > 0 {
			row["variables"] = []map[string]any{varsObj}
		} else if st.PostVarsJSON != "" && st.PostVarsJSON != "{}" {
			var pv map[string]any
			if json.Unmarshal([]byte(st.PostVarsJSON), &pv) == nil && len(pv) > 0 {
				row["variables"] = []map[string]any{pv}
			}
		}
		if err := encLine(row); err != nil {
			return nil, "", err
		}
	}

	safeName := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_").Replace(charName + " - " + sess.Title)
	fileName := fmt.Sprintf("%s_%s.jsonl", safeName, time.Now().Format("20060102_150405"))
	return buf.Bytes(), fileName, nil
}

// ImportSillyTavernJSONL imports a SillyTavern `.jsonl` chat transcript into a new persisted Session,
// preserving all messages, multi-candidate swipes, inline images, and MVU `variables`/`chat_metadata.variables`.
// If targetCardID is empty, it auto-matches `character_name` against indexed cards or falls back to ScratchCardID.
func (s *Store) ImportSillyTavernJSONL(ctx context.Context, newSessionID string, rawJSONL []byte, targetCardID string, fallbackTitle string) (*Session, []Turn, error) {
	scanner := bufio.NewScanner(bytes.NewReader(rawJSONL))
	// Real ST chats with TavernDB / MVU / inline images can have 8MB+ single lines!
	scanner.Buffer(make([]byte, 128*1024), 32*1024*1024)

	type parsedLine struct {
		role      string
		content   string
		stateJSON string
		createdAt int64
	}
	var (
		charNameFromHeader string
		titleFromHeader    string
		latestVarsMap      map[string]any
		lines              []parsedLine
		lineNum            int
		baseTime           = time.Now().UnixMilli()
	)

	extractVarsCandidate := func(raw json.RawMessage) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) < 2 {
			return
		}
		if trimmed[0] == '{' {
			var m map[string]any
			if json.Unmarshal(trimmed, &m) == nil && len(m) > 0 {
				latestVarsMap = m
			}
		} else if trimmed[0] == '[' {
			// SillyTavern per-swipe `variables: [ { ... }, { ... } ]`
			var arr []map[string]any
			if json.Unmarshal(trimmed, &arr) == nil {
				for i := len(arr) - 1; i >= 0; i-- {
					if len(arr[i]) > 0 {
						latestVarsMap = arr[i]
						break
					}
				}
			}
		}
	}

	for scanner.Scan() {
		rawLine := bytes.TrimSpace(scanner.Bytes())
		// Strip UTF-8 BOM on line 0 if present
		if lineNum == 0 {
			rawLine = bytes.TrimPrefix(rawLine, []byte{0xEF, 0xBB, 0xBF})
		}
		if len(rawLine) == 0 {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(rawLine, &obj); err != nil {
			return nil, nil, fmt.Errorf(".jsonl 第 %d 行解析失败: %w", lineNum+1, err)
		}

		_, hasMes := obj["mes"]
		if !hasMes && lineNum == 0 {
			// Header line!
			var hdr struct {
				UserName      string `json:"user_name"`
				CharacterName string `json:"character_name"`
				ChatMetadata  struct {
					Title     string          `json:"pi_tavern_title"`
					Variables json.RawMessage `json:"variables"`
				} `json:"chat_metadata"`
			}
			if json.Unmarshal(rawLine, &hdr) == nil {
				charNameFromHeader = strings.TrimSpace(hdr.CharacterName)
				titleFromHeader = strings.TrimSpace(hdr.ChatMetadata.Title)
				if len(hdr.ChatMetadata.Variables) > 0 {
					extractVarsCandidate(hdr.ChatMetadata.Variables)
				}
			}
			lineNum++
			continue
		}
		lineNum++
		if !hasMes {
			continue
		}

		var msg struct {
			Name     string          `json:"name"`
			IsUser   bool            `json:"is_user"`
			IsSystem bool            `json:"is_system"`
			Mes      string          `json:"mes"`
			SwipeID  int             `json:"swipe_id"`
			Swipes   []string        `json:"swipes"`
			SendDate any             `json:"send_date"`
			Extra    map[string]any  `json:"extra"`
			Vars     json.RawMessage `json:"variables"`
		}
		if err := json.Unmarshal(rawLine, &msg); err != nil {
			continue
		}
		// Skip pure hidden system markers if content is empty
		if msg.IsSystem && strings.TrimSpace(msg.Mes) == "" {
			continue
		}
		if len(msg.Vars) > 0 {
			// If swipe_id indexes into `variables` array, prefer that exact swipe's snapshot
			var swipeArr []map[string]any
			if json.Unmarshal(msg.Vars, &swipeArr) == nil && len(swipeArr) > 0 {
				if msg.SwipeID >= 0 && msg.SwipeID < len(swipeArr) && len(swipeArr[msg.SwipeID]) > 0 {
					latestVarsMap = swipeArr[msg.SwipeID]
				} else {
					extractVarsCandidate(msg.Vars)
				}
			} else {
				extractVarsCandidate(msg.Vars)
			}
		}

		role := "assistant"
		if msg.IsUser {
			role = "user"
		} else if !msg.IsSystem && charNameFromHeader == "" && strings.TrimSpace(msg.Name) != "" {
			charNameFromHeader = strings.TrimSpace(msg.Name)
		}

		content := msg.Mes
		var st TurnState
		hasState := false
		if len(msg.Swipes) > 1 {
			idx := msg.SwipeID
			if idx < 0 || idx >= len(msg.Swipes) {
				idx = 0
			}
			if strings.TrimSpace(content) == "" && strings.TrimSpace(msg.Swipes[idx]) != "" {
				content = msg.Swipes[idx]
			}
			for _, sc := range msg.Swipes {
				st.Swipes = append(st.Swipes, SwipeCandidate{
					Content:   sc,
					CreatedAt: baseTime + int64(len(lines)),
				})
			}
			st.SwipeIndex = idx
			hasState = true
		}

		// Recover inline data-URL images from SillyTavern `extra.image` / `extra.images`
		if len(msg.Extra) > 0 {
			if rawImgs, ok := msg.Extra["images"].([]any); ok {
				for _, it := range rawImgs {
					if s, ok2 := it.(string); ok2 && strings.HasPrefix(s, "data:image/") {
						if att, aErr := ParseDataURL(s, ""); aErr == nil {
							st.Images = append(st.Images, att)
							hasState = true
						}
					}
				}
			} else if singleImg, ok := msg.Extra["image"].(string); ok && strings.HasPrefix(singleImg, "data:image/") {
				if att, aErr := ParseDataURL(singleImg, ""); aErr == nil {
					st.Images = append(st.Images, att)
					hasState = true
				}
			}
		}

		if strings.TrimSpace(content) == "" && len(st.Images) == 0 {
			continue
		}
		stateStr := ""
		if hasState {
			if sb, sErr := json.Marshal(st); sErr == nil {
				stateStr = string(sb)
			}
		}
		ts := baseTime + int64(len(lines)*10)
		lines = append(lines, parsedLine{
			role:      role,
			content:   content,
			stateJSON: stateStr,
			createdAt: ts,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("读取 .jsonl 失败: %w", err)
	}
	if len(lines) == 0 {
		return nil, nil, errors.New("未在 .jsonl 文件中找到任何有效对话楼层 (缺少 mes 字段)")
	}

	resolvedCardID := strings.TrimSpace(targetCardID)
	if resolvedCardID == "" && charNameFromHeader != "" {
		var matchedID string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM card_index WHERE lower(name) = lower(?) LIMIT 1`, charNameFromHeader).Scan(&matchedID)
		if err == nil && matchedID != "" {
			resolvedCardID = matchedID
		}
	}
	if resolvedCardID == "" {
		resolvedCardID = ScratchCardID
	}

	title := strings.TrimSpace(titleFromHeader)
	if title == "" {
		title = strings.TrimSpace(fallbackTitle)
	}
	if title == "" {
		if charNameFromHeader != "" {
			title = charNameFromHeader + " · 导入存档"
		} else {
			title = "导入酒馆存档"
		}
	}

	varsJSON := "{}"
	if len(latestVarsMap) > 0 {
		if vb, vErr := json.Marshal(latestVarsMap); vErr == nil {
			varsJSON = string(vb)
		}
	}
	if strings.TrimSpace(newSessionID) == "" {
		newSessionID = nextStoreID("imp")
	}
	now := time.Now().UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (id, card_id, title, vars_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, newSessionID, resolvedCardID, title, varsJSON, now, now); err != nil {
		return nil, nil, err
	}
	for _, pl := range lines {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO turns (session_id, role, content, state_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, newSessionID, pl.role, pl.content, pl.stateJSON, pl.createdAt); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}

	sess, err := s.GetSession(ctx, newSessionID)
	if err != nil {
		return nil, nil, err
	}
	turns, err := s.ListTurns(ctx, newSessionID)
	return sess, turns, err
}
