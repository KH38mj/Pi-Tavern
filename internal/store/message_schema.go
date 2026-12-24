package store

import (
	"context"
	"database/sql"
	"errors"
)

// Keep identities outside the serialized TurnState: older builds and importers
// round-trip that document without knowing about the new metadata. A slot is
// only a position, never an external address or a foreign key to message_state.
const messageSchema = `
CREATE TABLE message_candidates(
 session_id TEXT NOT NULL, turn_id INTEGER NOT NULL, slot INTEGER NOT NULL,
 candidate_id TEXT NOT NULL DEFAULT ('c_'||lower(hex(randomblob(16)))),
 selection_epoch INTEGER NOT NULL DEFAULT 1 CHECK(selection_epoch>0),
 PRIMARY KEY(session_id,turn_id,slot), UNIQUE(candidate_id)
);
CREATE TABLE message_state(
 session_id TEXT NOT NULL,turn_id INTEGER NOT NULL,candidate_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>0), vars_json TEXT NOT NULL,
 schema_version INTEGER NOT NULL DEFAULT 1 CHECK(schema_version=1),init_from TEXT NOT NULL,
 PRIMARY KEY(session_id,turn_id,candidate_id)
);
CREATE TABLE message_receipts(
 session_id TEXT NOT NULL,operation_id TEXT NOT NULL UNIQUE,actor TEXT NOT NULL,
 digest TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(session_id,operation_id)
);
-- Absence of a message_state row distinguishes an old page from stored {}.
INSERT INTO message_candidates(session_id,turn_id,slot)
 SELECT t.session_id,t.id,coalesce(j.key,0) FROM turns t LEFT JOIN json_each(
 CASE WHEN json_valid(t.state_json) THEN json_extract(t.state_json,'$.swipes') END) j;
CREATE TRIGGER message_birth AFTER INSERT ON turns BEGIN
 INSERT INTO message_candidates(session_id,turn_id,slot)
 SELECT NEW.session_id,NEW.id,coalesce(j.key,0) FROM (SELECT 1) LEFT JOIN json_each(
 CASE WHEN json_valid(NEW.state_json) THEN json_extract(NEW.state_json,'$.swipes') END) j;
 INSERT INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from)
 SELECT session_id,turn_id,candidate_id,1,'{}','new' FROM message_candidates WHERE session_id=NEW.session_id AND turn_id=NEW.id;
END;
CREATE TRIGGER message_remove AFTER DELETE ON turns BEGIN
 DELETE FROM message_state WHERE session_id=OLD.session_id AND turn_id=OLD.id;
 DELETE FROM message_candidates WHERE session_id=OLD.session_id AND turn_id=OLD.id;
END;
CREATE TRIGGER message_forget AFTER DELETE ON sessions BEGIN
 DELETE FROM message_candidates WHERE session_id=OLD.id;
 DELETE FROM message_state WHERE session_id=OLD.id;
 DELETE FROM message_receipts WHERE session_id=OLD.id;
END;
-- Only a validated host permutation can move a source without invalidation.
CREATE TABLE message_reordering(session_id TEXT,turn_id INTEGER,PRIMARY KEY(session_id,turn_id));
INSERT INTO message_format VALUES(1);
`

func (s *Store) installMessagePages() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS message_format(version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var version int
	err = tx.QueryRow(`SELECT max(version) FROM message_format HAVING count(*)>0`).Scan(&version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err = tx.Exec(messageSchema); err != nil {
			return err
		}
		// Recreate the three existing invalidators inside this same migration.
		if _, err = tx.Exec(`DROP TRIGGER origin_edit; DROP TRIGGER changes_move_source; DROP TRIGGER origin_reassigned;` + chapterOriginSchema + revisionSchema); err != nil {
			return err
		}
	case err != nil:
		return err
	case version != 1:
		return errors.New("unsupported message schema")
	}
	// Never regenerate missing IDs on reopen; stale writes must not be retargeted.
	var broken bool
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM message_format)<>1
  OR (SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name IN ('message_birth','message_remove','message_forget'))<>3
  OR EXISTS(SELECT 1 FROM message_candidates c LEFT JOIN turns t ON t.id=c.turn_id AND t.session_id=c.session_id WHERE t.id IS NULL)
  OR EXISTS(SELECT 1 FROM message_candidates GROUP BY session_id,turn_id HAVING min(slot)<>0 OR max(slot)<>count(*)-1 OR min(selection_epoch)<>max(selection_epoch))
  OR EXISTS(SELECT 1 FROM turns t WHERE
  (SELECT count(*) FROM message_candidates c WHERE c.session_id=t.session_id AND c.turn_id=t.id)
  != max(1,coalesce(json_array_length(CASE WHEN json_valid(t.state_json) THEN t.state_json END,'$.swipes'),0)))
  OR EXISTS(SELECT 1 FROM message_reordering) OR EXISTS(SELECT 1 FROM message_state p
  WHERE p.schema_version<>1 OR NOT EXISTS(SELECT 1 FROM message_candidates c WHERE c.session_id=p.session_id AND c.turn_id=p.turn_id AND c.candidate_id=p.candidate_id))`).Scan(&broken)
	if err != nil {
		return err
	}
	if broken {
		return ErrMessageStale
	}
	return tx.Commit()
}

func forkPages(ctx context.Context, tx *sql.Tx, src, dst string, id, newID int64) error {
	// Born pages already have fresh IDs. Copy only the stored subset. An absent
	// legacy row must remain absent in the branch, not become an empty object.
	var unmapped bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM message_candidates d LEFT JOIN message_candidates s ON s.session_id=? AND s.turn_id=? AND s.slot=d.slot WHERE d.session_id=? AND d.turn_id=? AND s.candidate_id IS NULL)`, src, id, dst, newID).Scan(&unmapped)
	if err != nil {
		return err
	}
	if unmapped {
		return ErrMessageStale
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM message_state WHERE session_id=? AND turn_id=?`, dst, newID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from)
  SELECT d.session_id,d.turn_id,d.candidate_id,p.revision,p.vars_json,'fork' FROM message_candidates s
  JOIN message_state p USING(session_id,turn_id,candidate_id)
  JOIN message_candidates d ON d.slot=s.slot AND d.session_id=? AND d.turn_id=?
  WHERE s.session_id=? AND s.turn_id=?`, dst, newID, src, id)
	return err
}
