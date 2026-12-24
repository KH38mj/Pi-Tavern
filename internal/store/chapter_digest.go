package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// digestSchema is executed by the main migration path; tests install it directly.
// Source rows hold only chapter IDs mapped to a digest; triggers invalidate a
// digest inside SQLite on any chapter edit, disable, deletion or session delete.
const digestSchema = `
CREATE TABLE IF NOT EXISTS chapter_digests (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 session_id TEXT NOT NULL,
 view TEXT NOT NULL,
 policy TEXT NOT NULL,
 summary TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chapter_digests_scope ON chapter_digests(session_id, view, policy);
CREATE TABLE IF NOT EXISTS chapter_digest_sources (
 digest_id INTEGER NOT NULL,
 chapter_id INTEGER NOT NULL,
 seq INTEGER NOT NULL,
 PRIMARY KEY(digest_id, chapter_id),
 UNIQUE(digest_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_chapter_digest_sources_chapter ON chapter_digest_sources(chapter_id);
CREATE TRIGGER IF NOT EXISTS digest_chapter_edit AFTER UPDATE OF session_id, start_turn_id, end_turn_id, start_floor, end_floor, title, summary, state_note, hooks, pinned ON session_chapters BEGIN
 DELETE FROM chapter_digests WHERE id IN (SELECT digest_id FROM chapter_digest_sources WHERE chapter_id=NEW.id);
 DELETE FROM chapter_digest_sources WHERE NOT EXISTS (SELECT 1 FROM chapter_digests WHERE id=chapter_digest_sources.digest_id);
END;
CREATE TRIGGER IF NOT EXISTS digest_chapter_delete AFTER DELETE ON session_chapters BEGIN
 DELETE FROM chapter_digests WHERE id IN (SELECT digest_id FROM chapter_digest_sources WHERE chapter_id=OLD.id);
 DELETE FROM chapter_digest_sources WHERE NOT EXISTS (SELECT 1 FROM chapter_digests WHERE id=chapter_digest_sources.digest_id);
END;
CREATE TRIGGER IF NOT EXISTS digest_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM chapter_digest_sources WHERE digest_id IN (SELECT id FROM chapter_digests WHERE session_id=OLD.id);
 DELETE FROM chapter_digests WHERE session_id=OLD.id;
END;
`

const (
	// MaxDigestSummaryBytes caps one stored tier-2 digest; longer outputs are rejected.
	MaxDigestSummaryBytes = 8192
	minDigestChapters     = 2
	maxDigestChapters     = 8
	maxDigestKeyBytes     = 128
)

const digestChapterColumns = `c.id, c.session_id, c.chapter_index, c.start_turn_id, c.end_turn_id,
 c.start_floor, c.end_floor, c.title, c.summary, c.state_note, c.hooks, c.pinned, c.created_at, c.updated_at`

var (
	// ErrChapterDigestInvalid rejects malformed digest requests or scope arguments.
	ErrChapterDigestInvalid = errors.New("invalid chapter digest")
	// ErrChapterDigestConflict rejects stale source snapshots and overlapping ranges.
	ErrChapterDigestConflict = errors.New("chapter digest source or range conflict")
)

// ChapterDigest is one formal-session tier-2 digest covering 2..8 contiguous
// enabled chapters of a single view and policy version.
type ChapterDigest struct {
	SessionID string
	View      string
	Policy    string
	Summary   string
	Sources   []SessionChapter
}

func validDigestKey(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || len(s) > maxDigestKeyBytes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validateDigest(d ChapterDigest) error {
	if !validDigestKey(d.SessionID) || IsEphemeralSession(d.SessionID) {
		return fmt.Errorf("%w: invalid session", ErrChapterDigestInvalid)
	}
	if !validDigestKey(d.View) || !validDigestKey(d.Policy) {
		return fmt.Errorf("%w: invalid view or policy", ErrChapterDigestInvalid)
	}
	if strings.TrimSpace(d.Summary) == "" || len(d.Summary) > MaxDigestSummaryBytes || strings.ContainsRune(d.Summary, 0) {
		return fmt.Errorf("%w: empty or oversized summary", ErrChapterDigestInvalid)
	}
	if len(d.Sources) < minDigestChapters || len(d.Sources) > maxDigestChapters {
		return fmt.Errorf("%w: need %d..%d sources", ErrChapterDigestInvalid, minDigestChapters, maxDigestChapters)
	}
	seen := make(map[int64]bool, len(d.Sources))
	prevEnd := 0
	for i, c := range d.Sources {
		if c.ID <= 0 || seen[c.ID] || c.SessionID != d.SessionID || !c.Pinned ||
			strings.TrimSpace(c.Summary) == "" || c.StartFloor < 1 || c.EndFloor < c.StartFloor ||
			c.StartTurnID <= 0 || c.EndTurnID < c.StartTurnID {
			return fmt.Errorf("%w: disabled or invalid source chapter", ErrChapterDigestInvalid)
		}
		if i > 0 && c.StartFloor != prevEnd+1 {
			return fmt.Errorf("%w: non-contiguous source floors", ErrChapterDigestInvalid)
		}
		seen[c.ID] = true
		prevEnd = c.EndFloor
	}
	return nil
}

type digestRowScanner interface {
	Scan(dest ...any) error
}

func scanDigestChapter(sc digestRowScanner) (SessionChapter, error) {
	var c SessionChapter
	var pinned int
	err := sc.Scan(&c.ID, &c.SessionID, &c.ChapterIndex, &c.StartTurnID, &c.EndTurnID,
		&c.StartFloor, &c.EndFloor, &c.Title, &c.Summary, &c.StateNote, &c.Hooks,
		&pinned, &c.CreatedAt, &c.UpdatedAt)
	c.Pinned = pinned != 0
	return c, err
}

// SaveDigest verifies every source chapter snapshot field-by-field against
// SQLite and inserts the digest atomically. Same-scope floor ranges may not
// duplicate or overlap; other sessions and views stay isolated.
func (s *Store) SaveDigest(ctx context.Context, d ChapterDigest) error {
	return s.saveDigest(ctx, d, nil)
}

func (s *Store) CommitCatchupDigest(ctx context.Context, d ChapterDigest, c CatchupCharge) error {
	return s.saveDigest(ctx, d, &c)
}

func (s *Store) saveDigest(ctx context.Context, d ChapterDigest, charge *CatchupCharge) error {
	if err := validateDigest(d); err != nil {
		return err
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if charge != nil {
		if err := consumeCatchupTx(ctx, tx, d.SessionID, 2, *charge); err != nil {
			return err
		}
	}
	sources := make([]SessionChapter, len(d.Sources))
	for i, want := range d.Sources {
		cur, err := scanDigestChapter(tx.QueryRowContext(ctx,
			`SELECT `+digestChapterColumns+` FROM session_chapters c WHERE c.id = ? AND c.session_id = ?`,
			want.ID, d.SessionID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: source chapter %d missing", ErrChapterDigestConflict, want.ID)
		}
		if err != nil {
			return err
		}
		if cur != want {
			return fmt.Errorf("%w: source chapter %d changed", ErrChapterDigestConflict, want.ID)
		}
		sources[i] = cur
	}
	start, end := sources[0].StartFloor, sources[len(sources)-1].EndFloor
	overlaps, err := digestRangeOverlaps(ctx, tx, d, start, end)
	if err != nil {
		return err
	}
	if overlaps {
		return fmt.Errorf("%w: floors %d-%d overlap an existing digest", ErrChapterDigestConflict, start, end)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO chapter_digests(session_id, view, policy, summary) VALUES(?, ?, ?, ?)`,
		d.SessionID, d.View, d.Policy, d.Summary)
	if err != nil {
		return err
	}
	digestID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for i, c := range sources {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chapter_digest_sources(digest_id, chapter_id, seq) VALUES(?, ?, ?)`,
			digestID, c.ID, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func digestRangeOverlaps(ctx context.Context, tx *sql.Tx, d ChapterDigest, start, end int) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.id, MIN(c.start_floor), MAX(c.end_floor)
		FROM chapter_digests d
		JOIN chapter_digest_sources s ON s.digest_id = d.id
		JOIN session_chapters c ON c.id = s.chapter_id
		WHERE d.session_id = ? AND d.view = ? AND d.policy = ?
		GROUP BY d.id`, d.SessionID, d.View, d.Policy)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var lo, hi int
		if err := rows.Scan(&id, &lo, &hi); err != nil {
			return false, err
		}
		if lo <= end && start <= hi {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ListDigests returns the formal-session digests of one scope ordered by their
// first covered floor, with current chapter rows reconstructed from the source map.
func (s *Store) ListDigests(ctx context.Context, sid, view, policy string) ([]ChapterDigest, error) {
	if !validDigestKey(sid) || IsEphemeralSession(sid) || !validDigestKey(view) || !validDigestKey(policy) {
		return nil, fmt.Errorf("%w: invalid scope", ErrChapterDigestInvalid)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.session_id, d.view, d.policy, d.summary, `+digestChapterColumns+`, s.seq
		FROM chapter_digests d
		JOIN chapter_digest_sources s ON s.digest_id = d.id
		JOIN session_chapters c ON c.id = s.chapter_id
		WHERE d.session_id = ? AND d.view = ? AND d.policy = ?
		ORDER BY (SELECT MIN(c2.start_floor) FROM chapter_digest_sources s2
			JOIN session_chapters c2 ON c2.id = s2.chapter_id WHERE s2.digest_id = d.id) ASC, d.id ASC, s.seq ASC`,
		sid, view, policy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ChapterDigest, 0)
	var lastID int64
	for rows.Next() {
		var id int64
		var d ChapterDigest
		var c SessionChapter
		var pinned, seq int
		if err := rows.Scan(&id, &d.SessionID, &d.View, &d.Policy, &d.Summary,
			&c.ID, &c.SessionID, &c.ChapterIndex, &c.StartTurnID, &c.EndTurnID,
			&c.StartFloor, &c.EndFloor, &c.Title, &c.Summary, &c.StateNote, &c.Hooks,
			&pinned, &c.CreatedAt, &c.UpdatedAt, &seq); err != nil {
			return nil, err
		}
		c.Pinned = pinned != 0
		if id != lastID {
			d.Sources = []SessionChapter{c}
			out = append(out, d)
			lastID = id
		} else {
			out[len(out)-1].Sources = append(out[len(out)-1].Sources, c)
		}
	}
	return out, rows.Err()
}
