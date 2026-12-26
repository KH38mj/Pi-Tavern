package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// The original row remains the replay key. A session sees only the head of
// its own revision chain, after the usual swipe, provenance and forget gates.
const revisionSchema = `
CREATE TABLE IF NOT EXISTS memory_changes(
 session_id TEXT NOT NULL, memory_id INTEGER NOT NULL, revision INTEGER NOT NULL,
 action TEXT NOT NULL, content TEXT NOT NULL, reason TEXT NOT NULL,
 anchor INTEGER NOT NULL, previous INTEGER NOT NULL, since_turn INTEGER NOT NULL,
 locked INTEGER NOT NULL, hidden INTEGER NOT NULL, created_at INTEGER NOT NULL,
 PRIMARY KEY(session_id,memory_id,revision)
);
CREATE INDEX IF NOT EXISTS idx_changes_source ON memory_changes(memory_id);
CREATE VIEW IF NOT EXISTS memory_heads AS SELECT * FROM memory_changes c WHERE
 revision=(SELECT MAX(revision) FROM memory_changes WHERE session_id=c.session_id AND memory_id=c.memory_id);
CREATE TRIGGER IF NOT EXISTS changes_end_session AFTER DELETE ON sessions BEGIN
 DELETE FROM memory_changes WHERE session_id=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS changes_end_source AFTER DELETE ON memories BEGIN
 DELETE FROM memory_changes WHERE memory_id=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS changes_move_source AFTER UPDATE OF source_session_id,source_turn_id,source_swipe_index ON memories
 WHEN (NEW.source_session_id<>OLD.source_session_id OR NEW.source_turn_id<>OLD.source_turn_id OR NEW.source_swipe_index<>OLD.source_swipe_index)
 AND NOT EXISTS(SELECT 1 FROM message_reordering WHERE session_id=OLD.source_session_id AND turn_id=OLD.source_turn_id) BEGIN
 DELETE FROM memory_changes WHERE memory_id=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS changes_guard_forget BEFORE INSERT ON memory_forgets WHEN EXISTS(
 SELECT 1 FROM memory_heads WHERE memory_id=NEW.memory_id AND (session_id=NEW.source_session_id OR NEW.source_session_id='') AND locked=1)
 BEGIN SELECT RAISE(ABORT,'memory locked'); END;
`

type MemoryChange struct {
	SessionID string `json:"sessionId"`
	ID        int64  `json:"id"`
	Revision  int    `json:"revision"`
	Action    string `json:"action"`
	Content   string `json:"content"`
	Reason    string `json:"reason"`
}

type MemoryVersion struct {
	Revision   int    `json:"revision"`
	Content    string `json:"content"`
	Reason     string `json:"reason"`
	FromTurnID int64  `json:"fromTurnId"`
	ToTurnID   int64  `json:"toTurnId"`
	CreatedAt  int64  `json:"createdAt"`
}

type ManagedMemory struct {
	MemoryItem
	Revision int             `json:"revision"`
	Locked   bool            `json:"locked"`
	Hidden   bool            `json:"hidden"`
	CanUndo  bool            `json:"canUndo"`
	History  []MemoryVersion `json:"history"`
}

const managedMemoryRevisionBatchSize = 500

// Version history is deliberately absent from MemoryItem (tool payloads).
func (s *Store) ManagedMemories(ctx context.Context, card, sid, q string, limit int, includeHidden bool) ([]ManagedMemory, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	items, err := searchMemoryRows(ctx, tx, card, sid, 0, true, q, limit, includeHidden || strings.TrimSpace(q) == "")
	if err != nil {
		return nil, err
	}
	out := make([]ManagedMemory, len(items))
	if len(items) == 0 {
		return out, nil
	}
	indexByID := make(map[int64]int, len(items))
	for i, item := range items {
		out[i].MemoryItem = item
		indexByID[item.ID] = i
	}

	finalize := func(memID int64, base string) {
		v := &out[indexByID[memID]]
		if len(v.History) == 0 {
			return
		}
		v.History[0].Content = base
		start := v.SourceTurnID
		for k := range v.History {
			v.History[k].FromTurnID = start
			start = v.History[k].ToTurnID
		}
	}

	for start := 0; start < len(items); start += managedMemoryRevisionBatchSize {
		end := start + managedMemoryRevisionBatchSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 1+len(chunk))
		args = append(args, sid)
		for i, item := range chunk {
			placeholders[i] = "?"
			args = append(args, item.ID)
		}
		query := `SELECT c.memory_id,m.content,c.revision,c.action,c.content,c.reason,c.anchor,c.previous,c.since_turn,c.locked,c.hidden,c.created_at FROM memory_changes c JOIN memories m ON m.id=c.memory_id WHERE c.session_id=? AND c.memory_id IN (` + strings.Join(placeholders, ",") + `) ORDER BY c.memory_id,c.revision`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		var (
			hasCur bool
			curID  int64
			last   string
			base   string
		)
		for rows.Next() {
			var (
				memID, anchor, since, now int64
				baseContent, op, next     string
				reason                    string
				rev, prev                 int
				locked, hidden            bool
			)
			if err = rows.Scan(&memID, &baseContent, &rev, &op, &next, &reason, &anchor, &prev, &since, &locked, &hidden, &now); err != nil {
				rows.Close()
				return nil, err
			}
			if !hasCur || memID != curID {
				if hasCur {
					finalize(curID, base)
				}
				hasCur = true
				curID = memID
				last = ""
				base = baseContent
			}
			v := &out[indexByID[memID]]
			v.Revision = rev
			v.Locked = locked
			v.Hidden = hidden
			if op == "replace" || op == "undo" && reason != "" {
				v.History = append(v.History, MemoryVersion{Revision: rev, Content: last, Reason: reason, ToTurnID: anchor, CreatedAt: now})
			}
			last = next
			v.CanUndo = v.Hidden || prev >= 0
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if hasCur {
			finalize(curID, base)
		}
	}
	return out, nil
}

func (s *Store) ReviseMemory(ctx context.Context, c MemoryChange) error {
	if c.SessionID == "" || IsEphemeralSession(c.SessionID) || c.ID <= 0 || c.Revision < 0 {
		return ErrTurnConflict
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var rev, prev int
	var locked, hidden bool
	var body string
	var since, anchor int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(h.revision,0),COALESCE(h.content,m.content),COALESCE(h.locked,0),COALESCE(h.hidden,0),COALESCE(h.previous,-1),COALESCE(h.since_turn,m.source_turn_id),COALESCE((SELECT MAX(id) FROM turns WHERE session_id=s.id),0)
 FROM sessions s JOIN memories m ON m.card_id=s.card_id LEFT JOIN memory_heads h ON h.memory_id=m.id AND h.session_id=s.id
 WHERE s.id=? AND s.card_id<>? AND m.id=? AND m.active=1 AND (m.source_session_id='' OR m.source_turn_id=0 OR m.source_session_id=s.id)
 AND (h.locked=1 OR NOT EXISTS(SELECT 1 FROM memory_forgets f WHERE f.memory_id=m.id AND f.active=1 AND f.source_session_id IN ('',s.id)))`, c.SessionID, ScratchCardID, c.ID).Scan(&rev, &body, &locked, &hidden, &prev, &since, &anchor)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTurnConflict
	}
	if err != nil {
		return err
	}
	if c.Revision != rev || locked != (c.Action == "unlock") || hidden && c.Action != "undo" {
		return ErrTurnConflict
	}
	reason := ""
	switch c.Action {
	case "lock":
		locked = true
	case "unlock":
		locked = false
	case "hide":
		hidden = true
	case "replace":
		next := strings.TrimSpace(c.Content)
		reason = strings.TrimSpace(c.Reason)
		if next == "" || next == body || reason == "" || utf8.RuneCountInString(next) > 4096 || utf8.RuneCountInString(reason) > 500 {
			return ErrTurnConflict
		}
		prev = rev
		body = next
		since = anchor
	case "undo":
		if hidden {
			hidden = false
			break
		}
		if prev < 0 {
			return ErrTurnConflict
		}
		reason = "撤销更正"
		if prev == 0 {
			err = tx.QueryRowContext(ctx, `SELECT content FROM memories WHERE id=?`, c.ID).Scan(&body)
			prev = -1
		} else {
			err = tx.QueryRowContext(ctx, `SELECT content,previous FROM memory_changes WHERE session_id=? AND memory_id=? AND revision=?`, c.SessionID, c.ID, prev).Scan(&body, &prev)
		}
		if err != nil {
			return err
		}
		since = anchor
	default:
		return ErrTurnConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO memory_changes VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, c.SessionID, c.ID, rev+1, c.Action, body, reason, anchor, prev, since, locked, hidden, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sessions SET state_revision=state_revision+1 WHERE id=?`, c.SessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// Preserve only corrections already made at the selected fork point.
func forkMemoryChanges(ctx context.Context, tx *sql.Tx, src, dst string, ids, turns map[int64]int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT c.memory_id,c.revision,c.action,c.content,c.reason,c.anchor,c.previous,c.since_turn,c.locked,c.hidden,c.created_at,(m.source_session_id='' OR m.source_turn_id=0) FROM memory_changes c JOIN memories m ON m.id=c.memory_id WHERE c.session_id=? ORDER BY c.memory_id,c.revision`, src)
	if err != nil {
		return err
	}
	defer rows.Close()
	var args [][]any
	var skip int64
	for rows.Next() {
		var id, rev, anchor, prev, since, now int64
		var op, body, reason string
		var lock, hidden, shared bool
		if err = rows.Scan(&id, &rev, &op, &body, &reason, &anchor, &prev, &since, &lock, &hidden, &now, &shared); err != nil {
			return err
		}
		if skip == id || anchor > 0 && turns[anchor] == 0 {
			skip = id
			continue
		}
		if !shared {
			id = ids[id]
			if id == 0 {
				continue
			}
		}
		args = append(args, []any{dst, id, rev, op, body, reason, turns[anchor], prev, turns[since], lock, hidden, now})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, arg := range args {
		if _, err = tx.ExecContext(ctx, `INSERT INTO memory_changes VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, arg...); err != nil {
			return err
		}
	}
	return nil
}
