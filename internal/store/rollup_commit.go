package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrChapterRollupConflict rejects a chapter rollup commit when the generated
// source slice, its active swipe candidate, or the existing chapter list no
// longer matches what the archiver read before calling the model.
var ErrChapterRollupConflict = errors.New("chapter rollup source or chapter list changed")

// ChapterRollupTurn captures one source turn as seen by the archiver, including
// the active swipe candidate that the summary and extracted memories describe.
type ChapterRollupTurn struct {
	ID         int64
	Floor      int
	Role       string
	Content    string
	SwipeIndex int
	Candidate  string
}

// ChapterRollupSnapshot freezes the target floor slice and old chapter list.
type ChapterRollupSnapshot struct {
	Turns    []ChapterRollupTurn
	Chapters []SessionChapter
}

// ChapterRollupMemory is one distilled long-term memory item from the archiver.
type ChapterRollupMemory struct {
	Category string
	Content  string
}

// ChapterRollupCommit is the atomic payload for archiving one chapter together
// with the long-term memories distilled from its tail turn.
type ChapterRollupCommit struct {
	SessionID string
	Snapshot  ChapterRollupSnapshot
	Chapter   SessionChapter
	Memories  []ChapterRollupMemory
}

// CaptureChapterRollupSnapshot records the generation-time source slice and
// existing chapter list without holding any store lock across the model call.
func CaptureChapterRollupSnapshot(targetTurns []Turn, startFloor int, chapters []SessionChapter) ChapterRollupSnapshot {
	snap := ChapterRollupSnapshot{Chapters: cloneChapters(chapters)}
	for i, t := range targetTurns {
		snap.Turns = append(snap.Turns, chapterRollupTurnRef(t, startFloor+i))
	}
	return snap
}

func chapterRollupTurnRef(t Turn, floor int) ChapterRollupTurn {
	ref := ChapterRollupTurn{
		ID:         t.ID,
		Floor:      floor,
		Role:       t.Role,
		Content:    t.Content,
		SwipeIndex: 0,
		Candidate:  t.Content,
	}
	var st TurnState
	if t.StateJSON != "" && json.Unmarshal([]byte(t.StateJSON), &st) == nil &&
		len(st.Swipes) > 0 && st.SwipeIndex >= 0 && st.SwipeIndex < len(st.Swipes) {
		ref.SwipeIndex = st.SwipeIndex
		ref.Candidate = st.Swipes[st.SwipeIndex].Content
	}
	return ref
}

func verifyChapterRollupSnapshot(snapshot ChapterRollupSnapshot, turns []Turn, chapters []SessionChapter) error {
	if len(snapshot.Turns) == 0 {
		return fmt.Errorf("%w: empty source slice", ErrChapterRollupConflict)
	}
	startFloor := snapshot.Turns[0].Floor
	endFloor := snapshot.Turns[len(snapshot.Turns)-1].Floor
	if startFloor < 1 || endFloor < startFloor {
		return fmt.Errorf("%w: invalid floor range %d-%d", ErrChapterRollupConflict, startFloor, endFloor)
	}
	for i, ref := range snapshot.Turns {
		if ref.Floor != startFloor+i {
			return fmt.Errorf("%w: non-contiguous floors at %d", ErrChapterRollupConflict, ref.Floor)
		}
		if ref.Floor > len(turns) {
			return fmt.Errorf("%w: floor %d no longer exists", ErrChapterRollupConflict, ref.Floor)
		}
		current := chapterRollupTurnRef(turns[ref.Floor-1], ref.Floor)
		if current != ref {
			return fmt.Errorf("%w: floor %d changed since generation", ErrChapterRollupConflict, ref.Floor)
		}
	}
	if len(chapters) != len(snapshot.Chapters) {
		return fmt.Errorf("%w: chapter list length changed", ErrChapterRollupConflict)
	}
	for i := range chapters {
		if chapters[i] != snapshot.Chapters[i] {
			return fmt.Errorf("%w: chapter %d changed since generation", ErrChapterRollupConflict, snapshot.Chapters[i].ChapterIndex)
		}
	}
	for _, c := range chapters {
		if c.EndFloor >= startFloor && c.StartFloor <= endFloor {
			return fmt.Errorf("%w: target floors %d-%d overlap chapter %d", ErrChapterRollupConflict, startFloor, endFloor, c.ChapterIndex)
		}
	}
	return nil
}

func prepareRollupChapter(ch SessionChapter, sessionID string, snapshot ChapterRollupSnapshot, chapters []SessionChapter, now int64) SessionChapter {
	ch.SessionID = sessionID
	ch.ChapterIndex = 1
	for _, prior := range chapters {
		if prior.StartFloor < snapshot.Turns[0].Floor {
			ch.ChapterIndex = max(ch.ChapterIndex, prior.ChapterIndex+1)
		}
	}
	ch.StartTurnID = snapshot.Turns[0].ID
	ch.EndTurnID = snapshot.Turns[len(snapshot.Turns)-1].ID
	ch.StartFloor = snapshot.Turns[0].Floor
	ch.EndFloor = snapshot.Turns[len(snapshot.Turns)-1].Floor
	ch.Title = strings.TrimSpace(ch.Title)
	if ch.Title == "" {
		ch.Title = fmt.Sprintf("第 %d 章 · 第 %d-%d 楼", max(1, ch.ChapterIndex), ch.StartFloor, ch.EndFloor)
	}
	ch.Summary = strings.TrimSpace(ch.Summary)
	ch.StateNote = strings.TrimSpace(ch.StateNote)
	ch.Hooks = strings.TrimSpace(ch.Hooks)
	ch.CreatedAt = now
	ch.UpdatedAt = now
	return ch
}

func listTurnsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]Turn, error) {
	rows, err := tx.QueryContext(ctx, `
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

func listChaptersTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]SessionChapter, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
		       title, summary, state_note, hooks, pinned, created_at, updated_at
		FROM session_chapters WHERE session_id = ?
		ORDER BY chapter_index ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SessionChapter, 0)
	for rows.Next() {
		var c SessionChapter
		var pinnedInt int
		if err := rows.Scan(
			&c.ID, &c.SessionID, &c.ChapterIndex, &c.StartTurnID, &c.EndTurnID,
			&c.StartFloor, &c.EndFloor, &c.Title, &c.Summary, &c.StateNote, &c.Hooks,
			&pinnedInt, &c.CreatedAt, &c.UpdatedAt,
		); err != nil {
			return nil, err
		}
		c.Pinned = pinnedInt != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// CommitChapterRollup atomically verifies the generation-time source slice and
// chapter list, appends the new chapter, and stores the distilled memories.
// Conflict or any write failure rolls back the whole chapter. Ephemeral
// sessions validate under the in-memory lock and store the chapter in memory
// only; draft/scratch sessions never write formal memories.
func (s *Store) CommitChapterRollup(ctx context.Context, commit ChapterRollupCommit) (*SessionChapter, error) {
	return s.commitChapterRollup(ctx, commit, nil)
}

func (s *Store) CommitCatchupChapter(ctx context.Context, commit ChapterRollupCommit, c CatchupCharge) (*SessionChapter, error) {
	if IsEphemeralSession(commit.SessionID) {
		return nil, ErrCatchupDenied
	}
	return s.commitChapterRollup(ctx, commit, &c)
}

func (s *Store) commitChapterRollup(ctx context.Context, commit ChapterRollupCommit, charge *CatchupCharge) (*SessionChapter, error) {
	if IsEphemeralSession(commit.SessionID) {
		return s.commitEphemeralChapterRollup(ctx, commit)
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if charge != nil {
		if err := consumeCatchupTx(ctx, tx, commit.SessionID, 1, *charge); err != nil {
			return nil, err
		}
	}
	var cardID string
	if err := tx.QueryRowContext(ctx, `SELECT card_id FROM sessions WHERE id = ?`, commit.SessionID).Scan(&cardID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: session missing", ErrChapterRollupConflict)
		}
		return nil, err
	}
	turns, err := listTurnsTx(ctx, tx, commit.SessionID)
	if err != nil {
		return nil, err
	}
	chapters, err := listChaptersTx(ctx, tx, commit.SessionID)
	if err != nil {
		return nil, err
	}
	if err := verifyChapterRollupSnapshot(commit.Snapshot, turns, chapters); err != nil {
		return nil, err
	}

	now := time.Now().UnixMilli()
	ch := prepareRollupChapter(commit.Chapter, commit.SessionID, commit.Snapshot, chapters, now)
	pinnedInt := 0
	if ch.Pinned {
		pinnedInt = 1
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO session_chapters (
			session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
			title, summary, state_note, hooks, pinned, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ch.SessionID, ch.ChapterIndex, ch.StartTurnID, ch.EndTurnID, ch.StartFloor, ch.EndFloor,
		ch.Title, ch.Summary, ch.StateNote, ch.Hooks, pinnedInt, now, now)
	if err != nil {
		return nil, err
	}
	ch.ID, err = res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE session_chapters SET chapter_index=chapter_index+1 WHERE session_id=? AND id<>? AND chapter_index>=?`, ch.SessionID, ch.ID, ch.ChapterIndex); err != nil {
		return nil, err
	}

	if cardID != "" && cardID != ScratchCardID {
		tail := commit.Snapshot.Turns[len(commit.Snapshot.Turns)-1]
		for _, mi := range commit.Memories {
			if strings.TrimSpace(mi.Content) == "" {
				continue
			}
			if _, err := writeMemoryTx(ctx, tx, cardID, mi.Category, mi.Content, commit.SessionID, tail.ID, tail.SwipeIndex, 50, 0.8, false, now, ch.ID); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return &ch, nil
}

func (s *Store) commitEphemeralChapterRollup(ctx context.Context, commit ChapterRollupCommit) (*SessionChapter, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[commit.SessionID]
	if !ok {
		return nil, fmt.Errorf("%w: session missing", ErrChapterRollupConflict)
	}
	if err := verifyChapterRollupSnapshot(commit.Snapshot, entry.turns, entry.chapters); err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	ch := prepareRollupChapter(commit.Chapter, commit.SessionID, commit.Snapshot, entry.chapters, now)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch.ID = s.allocEphemeralTurnIDLocked(commit.SessionID)
	pos := 0
	for pos < len(entry.chapters) && entry.chapters[pos].StartFloor < ch.StartFloor {
		pos++
	}
	ch.ChapterIndex = pos + 1
	entry.chapters = append(entry.chapters, ch)
	copy(entry.chapters[pos+1:], entry.chapters[pos:])
	entry.chapters[pos] = ch
	reindexEphemeralChapters(entry.chapters)
	cp := ch
	return &cp, nil
}
