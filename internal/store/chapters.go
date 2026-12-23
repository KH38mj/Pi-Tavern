package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

// SessionChapter represents one immutable (prefix-cache friendly) archived chapter rollup
// bound to a concrete 1-based floor interval [StartFloor, EndFloor] of a session.
type SessionChapter struct {
	ID           int64  `json:"id"`
	SessionID    string `json:"sessionId"`
	ChapterIndex int    `json:"chapterIndex"`
	StartTurnID  int64  `json:"startTurnId"`
	EndTurnID    int64  `json:"endTurnId"`
	StartFloor   int    `json:"startFloor"` // 1-based inclusive
	EndFloor     int    `json:"endFloor"`   // 1-based inclusive
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	StateNote    string `json:"stateNote,omitempty"`
	Hooks        string `json:"hooks,omitempty"`
	Pinned       bool   `json:"pinned"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
}

// FlashbackHit represents a recalled verbatim floor slice from cold (archived) turns.
type FlashbackHit struct {
	Floor   int     `json:"floor"` // 1-based floor index
	TurnID  int64   `json:"turnId"`
	Role    string  `json:"role"`
	Content string  `json:"content"`
	Score   float64 `json:"score"`
}

func cloneChapters(src []SessionChapter) []SessionChapter {
	out := make([]SessionChapter, len(src))
	copy(out, src)
	return out
}

// ListSessionChapters returns all archived chapters of a session ordered by ChapterIndex ascending.
func (s *Store) ListSessionChapters(ctx context.Context, sessionID string) ([]SessionChapter, error) {
	if IsEphemeralSession(sessionID) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return []SessionChapter{}, nil
		}
		return cloneChapters(entry.chapters), nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
		       title, summary, state_note, hooks, pinned, created_at, updated_at
		FROM session_chapters
		WHERE session_id = ?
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

// AppendSessionChapter appends a newly frozen chapter card for [StartFloor..EndFloor].
func (s *Store) AppendSessionChapter(ctx context.Context, ch SessionChapter) (*SessionChapter, error) {
	now := time.Now().UnixMilli()
	ch.Title = strings.TrimSpace(ch.Title)
	if ch.Title == "" {
		ch.Title = fmt.Sprintf("第 %d 章 · 第 %d-%d 楼", max(1, ch.ChapterIndex), ch.StartFloor, ch.EndFloor)
	}
	ch.Summary = strings.TrimSpace(ch.Summary)
	ch.StateNote = strings.TrimSpace(ch.StateNote)
	ch.Hooks = strings.TrimSpace(ch.Hooks)
	ch.CreatedAt = now
	ch.UpdatedAt = now

	if IsEphemeralSession(ch.SessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[ch.SessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		if ch.ChapterIndex <= 0 {
			ch.ChapterIndex = len(entry.chapters) + 1
		}
		ch.ID = s.allocEphemeralTurnIDLocked(ch.SessionID)
		entry.chapters = append(entry.chapters, ch)
		cp := ch
		return &cp, nil
	}

	if ch.ChapterIndex <= 0 {
		var maxIdx sql.NullInt64
		_ = s.db.QueryRowContext(ctx, `SELECT MAX(chapter_index) FROM session_chapters WHERE session_id = ?`, ch.SessionID).Scan(&maxIdx)
		ch.ChapterIndex = int(maxIdx.Int64) + 1
	}
	pinnedInt := 0
	if ch.Pinned {
		pinnedInt = 1
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO session_chapters (
			session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
			title, summary, state_note, hooks, pinned, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ch.SessionID, ch.ChapterIndex, ch.StartTurnID, ch.EndTurnID, ch.StartFloor, ch.EndFloor,
		ch.Title, ch.Summary, ch.StateNote, ch.Hooks, pinnedInt, now, now)
	if err != nil {
		return nil, err
	}
	ch.ID, _ = res.LastInsertId()
	return &ch, nil
}

// UpdateSessionChapter edits an existing chapter card (manual correction or pinned toggle).
func (s *Store) UpdateSessionChapter(ctx context.Context, sessionID string, chapterID int64, title, summary, stateNote, hooks string, pinned bool) (*SessionChapter, error) {
	now := time.Now().UnixMilli()
	title = strings.TrimSpace(title)
	summary = strings.TrimSpace(summary)
	stateNote = strings.TrimSpace(stateNote)
	hooks = strings.TrimSpace(hooks)

	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		for i := range entry.chapters {
			if entry.chapters[i].ID == chapterID {
				if title != "" {
					entry.chapters[i].Title = title
				}
				entry.chapters[i].Summary = summary
				entry.chapters[i].StateNote = stateNote
				entry.chapters[i].Hooks = hooks
				entry.chapters[i].Pinned = pinned
				entry.chapters[i].UpdatedAt = now
				cp := entry.chapters[i]
				return &cp, nil
			}
		}
		return nil, sql.ErrNoRows
	}

	pinnedInt := 0
	if pinned {
		pinnedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE session_chapters
		SET title = CASE WHEN ? != '' THEN ? ELSE title END,
		    summary = ?, state_note = ?, hooks = ?, pinned = ?, updated_at = ?
		WHERE id = ? AND session_id = ?
	`, title, title, summary, stateNote, hooks, pinnedInt, now, chapterID, sessionID)
	if err != nil {
		return nil, err
	}
	chs, err := s.ListSessionChapters(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, c := range chs {
		if c.ID == chapterID {
			cp := c
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}

// DeleteSessionChapter removes a chapter (or trailing chapters) and re-indexes chapter numbers cleanly.
func (s *Store) DeleteSessionChapter(ctx context.Context, sessionID string, chapterID int64) error {
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil
		}
		kept := entry.chapters[:0]
		for _, c := range entry.chapters {
			if c.ID != chapterID {
				kept = append(kept, c)
			}
		}
		for i := range kept {
			kept[i].ChapterIndex = i + 1
		}
		entry.chapters = kept
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM session_chapters WHERE id = ? AND session_id = ?`, chapterID, sessionID); err != nil {
		return err
	}
	return nil // origin_drop_chapter reindexes in the DELETE statement.
}

// SyncChaptersWithTurns ensures that whenever floors are deleted or rolled back,
// any chapter whose EndFloor exceeds current floor count (or whose EndTurnID was removed) is cleanly pruned!
func (s *Store) SyncChaptersWithTurns(ctx context.Context, sessionID string) error {
	turns, err := s.ListTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	turnSet := make(map[int64]int, len(turns)) // turnID -> 1-based floor
	for idx, t := range turns {
		turnSet[t.ID] = idx + 1
	}
	maxFloor := len(turns)

	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil
		}
		kept := entry.chapters[:0]
		for _, c := range entry.chapters {
			if c.EndFloor > maxFloor {
				continue
			}
			if c.EndTurnID > 0 {
				if f, exists := turnSet[c.EndTurnID]; !exists {
					continue
				} else {
					c.EndFloor = f
				}
			}
			if c.StartTurnID > 0 {
				if f, exists := turnSet[c.StartTurnID]; exists {
					c.StartFloor = f
				}
			}
			kept = append(kept, c)
		}
		for i := range kept {
			kept[i].ChapterIndex = i + 1
		}
		entry.chapters = kept
		return nil
	}

	chs, err := s.ListSessionChapters(ctx, sessionID)
	if err != nil || len(chs) == 0 {
		return err
	}
	changed := false
	for _, c := range chs {
		invalid := c.EndFloor > maxFloor
		if !invalid && c.EndTurnID > 0 {
			if _, ok := turnSet[c.EndTurnID]; !ok {
				invalid = true
			}
		}
		if invalid {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM session_chapters WHERE id = ?`, c.ID)
			changed = true
		}
	}
	if changed {
		return s.reindexSQLiteChapters(ctx, sessionID)
	}
	return nil
}

func (s *Store) reindexSQLiteChapters(ctx context.Context, sessionID string) error {
	chs, err := s.ListSessionChapters(ctx, sessionID)
	if err != nil {
		return err
	}
	for idx, c := range chs {
		want := idx + 1
		if c.ChapterIndex != want {
			_, _ = s.db.ExecContext(ctx, `UPDATE session_chapters SET chapter_index = ? WHERE id = ?`, want, c.ID)
		}
	}
	return nil
}

// chapterHotFloorReserve is the number of newest floors that must always stay
// verbatim in the hot window; a chapter covering them is never injected.
const chapterHotFloorReserve = 2

// ComputeColdCutIndex returns how many leading turns (0..N) are covered by a
// contiguous pinned chapter prefix that starts at floor 1 without gaps or
// overlap and keeps at least the newest two floors hot. The legacy minHotTurns
// argument is intentionally ignored: manual rollup may leave fewer than the
// configured hot window live, but never fewer than two floors.
//
// Deprecated: use SelectChapterPrefix to verify the actual floor IDs.
func ComputeColdCutIndex(totalTurns int, chapters []SessionChapter, minHotTurns int) int {
	_, cut := selectChapterPrefix(nil, totalTurns, chapters)
	return cut
}

// SelectChapterPrefix returns the contiguous injectable chapter prefix that may
// replace raw turns [0:cutIndex). Every chapter must be pinned (enabled), carry
// a non-empty summary, start at floor 1, chain without gaps, overlap, or
// misalignment, and match the actual turn IDs at both endpoints. The newest two
// floors always remain hot, so callers either inject complete chapters that
// replace their raw turns or fall back to raw history at any discontinuity.
func SelectChapterPrefix(turns []Turn, chapters []SessionChapter) ([]SessionChapter, int) {
	return selectChapterPrefix(turns, len(turns), chapters)
}

func selectChapterPrefix(turns []Turn, totalTurns int, chapters []SessionChapter) ([]SessionChapter, int) {
	if totalTurns <= chapterHotFloorReserve || len(chapters) == 0 {
		return nil, 0
	}
	sorted := make([]SessionChapter, len(chapters))
	copy(sorted, chapters)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].StartFloor != sorted[j].StartFloor {
			return sorted[i].StartFloor < sorted[j].StartFloor
		}
		if sorted[i].ChapterIndex != sorted[j].ChapterIndex {
			return sorted[i].ChapterIndex < sorted[j].ChapterIndex
		}
		return sorted[i].ID < sorted[j].ID
	})
	maxUsableFloor := totalTurns - chapterHotFloorReserve
	expectedStart := 1
	var usable []SessionChapter
	for _, c := range sorted {
		if !c.Pinned || strings.TrimSpace(c.Summary) == "" {
			break
		}
		if c.StartFloor != expectedStart || c.EndFloor < c.StartFloor || c.EndFloor > maxUsableFloor {
			break
		}
		if turns != nil {
			if c.StartTurnID <= 0 || c.EndTurnID <= 0 {
				break
			}
			if turns[c.StartFloor-1].ID != c.StartTurnID || turns[c.EndFloor-1].ID != c.EndTurnID {
				break
			}
		}
		usable = append(usable, c)
		expectedStart = c.EndFloor + 1
	}
	if len(usable) == 0 {
		return nil, 0
	}
	return usable, usable[len(usable)-1].EndFloor
}

// SearchColdTurns performs sub-millisecond pure-Go BM25 retrieval (CJK character bigrams + ASCII words)
// across cold turns [0 : coldEndIdx), returning the top matching verbatim floors (with paired context).
func SearchColdTurns(turns []Turn, coldEndIdx int, query string, maxPairs int) []FlashbackHit {
	if coldEndIdx <= 0 || len(turns) == 0 {
		return nil
	}
	if coldEndIdx > len(turns) {
		coldEndIdx = len(turns)
	}
	if maxPairs <= 0 {
		maxPairs = 2
	}
	qTokens := tokenizeMixedBM25(query)
	if len(qTokens) == 0 {
		return nil
	}
	// Deduplicate query terms
	qFreq := make(map[string]int, len(qTokens))
	for _, tk := range qTokens {
		qFreq[tk]++
	}

	nDocs := coldEndIdx
	docTokens := make([]map[string]int, nDocs)
	docLens := make([]int, nDocs)
	df := make(map[string]int, len(qFreq))
	totalLen := 0

	for i := 0; i < nDocs; i++ {
		cleaned := stripHTMLAndTagsFast(turns[i].Content)
		tks := tokenizeMixedBM25(cleaned)
		docLens[i] = len(tks)
		totalLen += len(tks)
		tf := make(map[string]int, min(len(tks), 64))
		for _, tk := range tks {
			if _, needed := qFreq[tk]; needed {
				tf[tk]++
			}
		}
		for tk := range tf {
			df[tk]++
		}
		docTokens[i] = tf
	}
	if totalLen == 0 {
		return nil
	}
	avgDL := float64(totalLen) / float64(nDocs)
	const k1 = 1.5
	const b = 0.75

	type scoredIdx struct {
		idx   int
		score float64
	}
	var candidates []scoredIdx
	for i := 0; i < nDocs; i++ {
		tfMap := docTokens[i]
		if len(tfMap) == 0 {
			continue
		}
		score := 0.0
		dl := float64(docLens[i])
		for term := range qFreq {
			f := float64(tfMap[term])
			if f == 0 {
				continue
			}
			n := float64(df[term])
			// Smooth BM25 IDF that stays strictly positive even in small cold corpora
			idf := math.Log(1.0 + (float64(nDocs)-n+0.5)/(n+0.5))
			if len([]rune(term)) >= 2 && !isCommonStopBigram(term) {
				idf += 0.35
			}
			tfNorm := (f * (k1 + 1.0)) / (f + k1*(1.0-b+b*(dl/maxFloat(avgDL, 1.0))))
			score += idf * tfNorm
		}
		// Require meaningful match above noise floor
		if score >= 1.15 {
			candidates = append(candidates, scoredIdx{idx: i, score: score})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.Slice(candidates, func(a, b int) bool {
		if math.Abs(candidates[a].score-candidates[b].score) > 1e-6 {
			return candidates[a].score > candidates[b].score
		}
		return candidates[a].idx > candidates[b].idx
	})

	selected := make(map[int]float64)
	pickedGroups := 0
	for _, cand := range candidates {
		if pickedGroups >= maxPairs {
			break
		}
		if _, already := selected[cand.idx]; already {
			continue
		}
		selected[cand.idx] = cand.score
		// Pair with immediate neighbor response/prompt so dialogue context is complete!
		if turns[cand.idx].Role == "user" && cand.idx+1 < coldEndIdx {
			if _, ok := selected[cand.idx+1]; !ok {
				selected[cand.idx+1] = cand.score * 0.9
			}
		} else if turns[cand.idx].Role == "assistant" && cand.idx-1 >= 0 && turns[cand.idx-1].Role == "user" {
			if _, ok := selected[cand.idx-1]; !ok {
				selected[cand.idx-1] = cand.score * 0.9
			}
		}
		pickedGroups++
	}

	indices := make([]int, 0, len(selected))
	for idx := range selected {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	hits := make([]FlashbackHit, 0, len(indices))
	for _, idx := range indices {
		t := turns[idx]
		txt := strings.TrimSpace(stripHTMLAndTagsFast(t.Content))
		if txt == "" {
			continue
		}
		runes := []rune(txt)
		if len(runes) > 480 {
			txt = string(runes[:480]) + "…"
		}
		hits = append(hits, FlashbackHit{
			Floor:   idx + 1,
			TurnID:  t.ID,
			Role:    t.Role,
			Content: txt,
			Score:   math.Round(selected[idx]*100) / 100,
		})
	}
	return hits
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func stripHTMLAndTagsFast(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			b.WriteByte(' ')
			continue
		}
		if r == '>' && inTag {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func tokenizeMixedBM25(text string) []string {
	text = strings.ToLower(text)
	var tokens []string
	var asciiBuf []rune
	var cjkRun []rune

	flushASCII := func() {
		if len(asciiBuf) >= 2 {
			w := string(asciiBuf)
			if !isASCIIStopWord(w) {
				tokens = append(tokens, w)
			}
		}
		asciiBuf = asciiBuf[:0]
	}
	flushCJK := func() {
		if len(cjkRun) == 1 {
			r := string(cjkRun)
			if !isCommonStopBigram(r) {
				tokens = append(tokens, r)
			}
		} else if len(cjkRun) >= 2 {
			for i := 0; i < len(cjkRun)-1; i++ {
				bg := string(cjkRun[i : i+2])
				if !isCommonStopBigram(bg) {
					tokens = append(tokens, bg)
				}
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			flushASCII()
			cjkRun = append(cjkRun, r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			flushCJK()
			asciiBuf = append(asciiBuf, r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return tokens
}

func isASCIIStopWord(w string) bool {
	switch w {
	case "the", "and", "for", "that", "this", "with", "you", "are", "was", "have", "from", "div", "span", "style", "class", "html", "body":
		return true
	}
	return false
}

func isCommonStopBigram(bg string) bool {
	switch bg {
	case "的", "了", "在", "是", "我", "你", "他", "她", "它", "们",
		"我们", "你们", "他们", "她们", "这个", "那个", "什么", "怎么", "一个", "没有",
		"可以", "就是", "自己", "知道", "看着", "起来", "出来", "进来", "一下", "一点":
		return true
	}
	return false
}
