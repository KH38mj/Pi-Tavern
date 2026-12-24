package store

// No row means the writer predates provenance tracking. Zero is a known
// independent fact; a positive ID joins to the exact chapter and its range.
// Keep invalidation inside SQLite so all turn writers (including older builds
// reopening a migrated copy) invalidate in the same transaction as the edit.
const chapterOriginSchema = `
CREATE TABLE IF NOT EXISTS memory_origins (
 memory_id INTEGER PRIMARY KEY REFERENCES memories(id) ON DELETE CASCADE,
 chapter_id INTEGER NOT NULL CHECK(chapter_id>=0)
);
CREATE INDEX IF NOT EXISTS idx_origin_chapter ON memory_origins(chapter_id);
CREATE TRIGGER IF NOT EXISTS origin_forget AFTER DELETE ON memories BEGIN
 DELETE FROM memory_origins WHERE memory_id=OLD.id;
 DELETE FROM memory_forgets WHERE memory_id=OLD.id AND card_id=OLD.card_id;
END;
CREATE TRIGGER IF NOT EXISTS origin_reassigned AFTER UPDATE OF source_session_id,source_turn_id,source_swipe_index ON memories
WHEN (NEW.source_session_id<>OLD.source_session_id OR NEW.source_turn_id<>OLD.source_turn_id OR NEW.source_swipe_index<>OLD.source_swipe_index)
 AND NOT EXISTS(SELECT 1 FROM message_reordering WHERE session_id=OLD.source_session_id AND turn_id=OLD.source_turn_id) BEGIN
 DELETE FROM memory_origins WHERE memory_id=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS origin_drop_chapter AFTER DELETE ON session_chapters BEGIN
 DELETE FROM memories WHERE id IN (SELECT memory_id FROM memory_origins WHERE chapter_id=OLD.id)
  AND source_session_id=OLD.session_id AND source_turn_id=OLD.end_turn_id;
 DELETE FROM memory_origins WHERE chapter_id=OLD.id;
 UPDATE session_chapters SET chapter_index=chapter_index-1 WHERE session_id=OLD.session_id AND chapter_index>OLD.chapter_index;
END;
CREATE TRIGGER IF NOT EXISTS origin_edit AFTER UPDATE OF content,state_json ON turns
WHEN NOT EXISTS(SELECT 1 FROM message_reordering WHERE session_id=OLD.session_id AND turn_id=OLD.id)
 AND (NEW.content<>OLD.content OR
 COALESCE(json_extract(CASE WHEN json_valid(NEW.state_json) THEN NEW.state_json END,'$.swipeIndex'),0)<>
 COALESCE(json_extract(CASE WHEN json_valid(OLD.state_json) THEN OLD.state_json END,'$.swipeIndex'),0)) BEGIN
 DELETE FROM session_chapters WHERE session_id=OLD.session_id AND OLD.id BETWEEN start_turn_id AND end_turn_id;
END;
CREATE TRIGGER IF NOT EXISTS origin_remove_turn AFTER DELETE ON turns BEGIN
 DELETE FROM session_chapters WHERE session_id=OLD.session_id AND OLD.id BETWEEN start_turn_id AND end_turn_id;
 UPDATE session_chapters SET start_floor=start_floor-1,end_floor=end_floor-1
  WHERE session_id=OLD.session_id AND start_turn_id>OLD.id;
END;
`

func (s *Store) installChapterOrigins() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(chapterOriginSchema); err != nil {
		return err
	}
	return tx.Commit()
}
