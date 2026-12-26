package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	ScratchCardID     = "__scratch__"
	ScratchCardName   = "📌 灵感归档"
	ScratchActiveName = "⚡ 灵感模式"
	EphemeralPrefix   = "tmp_"
	EphemeralTurnBase = int64(9_000_000_000_000)
)

// IsEphemeralSession reports whether a session ID lives exclusively in RAM without touching SQLite.
func IsEphemeralSession(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), EphemeralPrefix)
}

// IsEphemeralTurn reports whether a turn ID belongs to an in-memory ephemeral session.
func IsEphemeralTurn(turnID int64) bool {
	return turnID >= EphemeralTurnBase
}

type ephemeralEntry struct {
	world       worldRAM
	messages    ramPages
	session     Session
	worldSpec   *world.Spec
	wiStateJSON string
	turns       []Turn
	chapters    []SessionChapter
	varEvents   []VariableEvent
	revision    int64
	turnTxs     map[string]*ephemeralTurnTx
	turnAudit   []TurnAudit
}

func (s *Store) ensureEphemeralLocked() {
	if s.ephSessions == nil {
		s.ephSessions = make(map[string]*ephemeralEntry)
	}
	if s.ephTurnToSess == nil {
		s.ephTurnToSess = make(map[int64]string)
	}
	if s.ephNextTurnID < EphemeralTurnBase {
		s.ephNextTurnID = EphemeralTurnBase
	}
}

// Chapters share the monotonic ID space but are always addressed by session.
// Only actual turns belong in the reverse lookup used by turn mutation APIs.
func (s *Store) nextEphemeralIDLocked() int64 {
	s.ensureEphemeralLocked()
	s.ephNextTurnID++
	return s.ephNextTurnID
}

func (s *Store) allocEphemeralTurnIDLocked(sessionID string) int64 {
	id := s.nextEphemeralIDLocked()
	s.ephTurnToSess[id] = sessionID
	return id
}

func cloneSession(src Session) *Session {
	cp := src
	if len(src.WorldbookIDs) > 0 {
		cp.WorldbookIDs = make([]string, len(src.WorldbookIDs))
		copy(cp.WorldbookIDs, src.WorldbookIDs)
	}
	return &cp
}

func cloneTurns(src []Turn) []Turn {
	out := make([]Turn, len(src))
	copy(out, src)
	return out
}

// CreateEphemeralSession creates an in-memory temporary session (either cardless __scratch__ or card trial) with zero SQLite writes.
func (s *Store) CreateEphemeralSession(ctx context.Context, id, cardID, cardName, title, openingText, initialVarsJSON, scratchPrompt string) (*Session, error) {
	var swipes []string
	if openingText != "" {
		swipes = []string{openingText}
	}
	return s.CreateEphemeralSessionWithSwipes(ctx, id, cardID, cardName, title, swipes, 0, initialVarsJSON, scratchPrompt)
}

// CreateEphemeralSessionWithSwipes creates an ephemeral session whose opening turn carries all greetings as swipes.
func (s *Store) CreateEphemeralSessionWithSwipes(ctx context.Context, id, cardID, cardName, title string, swipes []string, swipeIndex int, initialVarsJSON, scratchPrompt string) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	openingText, stateJSON := buildGreetingTurnState(swipes, swipeIndex, time.Now().UnixMilli())
	id = strings.TrimSpace(id)
	if id == "" {
		id = fmt.Sprintf("%s%d", EphemeralPrefix, time.Now().UnixNano())
	} else if !IsEphemeralSession(id) {
		id = EphemeralPrefix + id
	}
	if strings.TrimSpace(cardID) == "" {
		cardID = ScratchCardID
	}
	if cardName == "" {
		if cardID == ScratchCardID {
			cardName = ScratchActiveName
		} else {
			cardName = cardID
		}
	}
	if strings.TrimSpace(initialVarsJSON) == "" {
		initialVarsJSON = "{}"
	}
	if strings.TrimSpace(title) == "" {
		if cardID == ScratchCardID {
			title = "灵感随手聊"
		} else {
			title = cardName + " · 无痕试玩"
		}
	}
	now := time.Now().UnixMilli()
	spec, err := s.captureCardWorldSpec(ctx, s.db, cardID)
	if err != nil {
		return nil, err
	}
	initialVarsJSON = stripRestoredOwnedVars(spec, initialVarsJSON)

	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	s.ensureEphemeralLocked()

	entry := &ephemeralEntry{
		session: Session{
			ID:            id,
			CardID:        cardID,
			CardName:      cardName,
			Title:         title,
			VarsJSON:      initialVarsJSON,
			ScratchPrompt: strings.TrimSpace(scratchPrompt),
			Ephemeral:     true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		worldSpec:   spec,
		wiStateJSON: "{}",
		turns:       make([]Turn, 0, 4),
	}
	if openingText != "" {
		tid := s.allocEphemeralTurnIDLocked(id)
		entry.turns = append(entry.turns, Turn{
			ID:        tid,
			SessionID: id,
			Role:      "assistant",
			Content:   openingText,
			StateJSON: stateJSON,
			CreatedAt: now,
		})
		entry.syncPages(entry.turns[len(entry.turns)-1], "new", nil)
	}
	s.ephSessions[id] = entry
	return cloneSession(entry.session), nil
}

func (s *Store) getEphemeralSession(id string) (*Session, error) {
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	entry, ok := s.ephSessions[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return cloneSession(entry.session), nil
}

func (s *Store) listEphemeralTurns(sessionID string) ([]Turn, error) {
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return []Turn{}, nil
	}
	return cloneTurns(entry.turns), nil
}

func (s *Store) appendEphemeralTurn(sessionID, role, content, stateJSON string) (*Turn, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	now := time.Now().UnixMilli()
	tid := s.allocEphemeralTurnIDLocked(sessionID)
	t := Turn{
		ID:        tid,
		SessionID: sessionID,
		Role:      role,
		Content:   content,
		StateJSON: stateJSON,
		CreatedAt: now,
	}
	entry.turns = append(entry.turns, t)
	entry.syncPages(t, "new", nil)
	entry.session.UpdatedAt = now
	entry.revision++
	cp := t
	return &cp, nil
}

func (s *Store) updateEphemeralVars(sessionID, varsJSON string) error {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return sql.ErrNoRows
	}
	if entry.worldSpec != nil {
		if err := world.CheckVarsMutation(entry.worldSpec, entry.session.VarsJSON, varsJSON); err != nil {
			return err
		}
	}
	entry.session.VarsJSON = varsJSON
	entry.session.UpdatedAt = time.Now().UnixMilli()
	entry.revision++
	return nil
}

func (s *Store) getEphemeralWIState(sessionID string) string {
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok || strings.TrimSpace(entry.wiStateJSON) == "" {
		return "{}"
	}
	return entry.wiStateJSON
}

func (s *Store) updateEphemeralWIState(sessionID, wiStateJSON string) error {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return sql.ErrNoRows
	}
	entry.wiStateJSON = wiStateJSON
	entry.revision++
	return nil
}

func (entry *ephemeralEntry) storyTail(i int) bool {
	for _, t := range entry.turns[i+1:] {
		if t.Role != "system" {
			return false
		}
	}
	return true
}

// Chapters share the turn ID allocator, including already pruned chapter IDs.
func (s *Store) retireEphemeralHandlesLocked(sid string) {
	for id, owner := range s.ephTurnToSess {
		if owner == sid {
			delete(s.ephTurnToSess, id)
		}
	}
}

func (s *Store) deleteEphemeralSession(sessionID string) error {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	_, ok := s.ephSessions[sessionID]
	if !ok {
		return nil
	}
	s.retireEphemeralHandlesLocked(sessionID)
	delete(s.ephSessions, sessionID)
	return nil
}

func (s *Store) deleteLastEphemeralAssistantTurn(sessionID string) error {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return nil
	}
	idx := -1
	for i := len(entry.turns) - 1; i >= 0; i-- {
		if entry.turns[i].Role == "assistant" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	if err := entry.guardWorldSuffix(entry.turns[idx].ID); err != nil {
		return err
	}
	delete(entry.messages.pages, entry.turns[idx].ID)
	delete(s.ephTurnToSess, entry.turns[idx].ID)
	entry.turns = append(entry.turns[:idx], entry.turns[idx+1:]...)
	entry.revision++
	pruneEphemeralChaptersLocked(entry)
	return nil
}

func (s *Store) getEphemeralTurn(turnID int64) (*Turn, error) {
	s.ephMu.RLock()
	defer s.ephMu.RUnlock()
	sid, ok := s.ephTurnToSess[turnID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	entry, ok := s.ephSessions[sid]
	if !ok {
		return nil, sql.ErrNoRows
	}
	for _, t := range entry.turns {
		if t.ID == turnID {
			cp := t
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (s *Store) updateEphemeralTurnContent(turnID int64, content string) (*Turn, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	sid, ok := s.ephTurnToSess[turnID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	entry, ok := s.ephSessions[sid]
	if !ok {
		return nil, sql.ErrNoRows
	}
	for i := range entry.turns {
		if entry.turns[i].ID == turnID {
			if entry.turns[i].Content == content {
				cp := entry.turns[i]
				return &cp, nil
			}
			if err := entry.guardWorldSuffix(turnID); err != nil {
				return nil, err
			}
			var st TurnState
			if entry.turns[i].StateJSON != "" {
				_ = json.Unmarshal([]byte(entry.turns[i].StateJSON), &st)
			}
			if len(st.Swipes) > 0 && st.SwipeIndex >= 0 && st.SwipeIndex < len(st.Swipes) {
				st.Swipes[st.SwipeIndex].Content = content
				if b, err := json.Marshal(st); err == nil {
					entry.turns[i].StateJSON = projectStoredTurnState(entry.turns[i].StateJSON, string(b))
				}
			} else {
				entry.turns[i].StateJSON = publicTurnState(entry.turns[i].StateJSON)
			}
			entry.turns[i].Content = content
			entry.syncPages(entry.turns[i], "edit", nil)
			removeEphemeralChaptersCoveringFloorLocked(entry, i+1)
			entry.revision++
			cp := entry.turns[i]
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (s *Store) deleteEphemeralTurn(turnID int64, truncateAfter bool) error {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	sid, ok := s.ephTurnToSess[turnID]
	if !ok {
		return sql.ErrNoRows
	}
	entry, ok := s.ephSessions[sid]
	if !ok {
		return sql.ErrNoRows
	}
	idx := -1
	for i, t := range entry.turns {
		if t.ID == turnID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return sql.ErrNoRows
	}
	if err := entry.guardWorldSuffix(turnID); err != nil {
		return err
	}
	var removed, remaining []Turn
	if truncateAfter {
		removed = append(removed, entry.turns[idx:]...)
		remaining = append(remaining, entry.turns[:idx]...)
		for _, t := range entry.turns[idx:] {
			delete(s.ephTurnToSess, t.ID)
		}
		entry.turns = entry.turns[:idx]
	} else {
		removed = append(removed, entry.turns[idx])
		remaining = append(remaining, entry.turns[:idx]...)
		remaining = append(remaining, entry.turns[idx+1:]...)
		delete(s.ephTurnToSess, entry.turns[idx].ID)
		entry.turns = remaining
	}
	beforeVars, beforeWI := entry.session.VarsJSON, entry.wiStateJSON
	nextVars, nextWI, varsSet, wiSet := rollbackSnapshotTarget(remaining, removed, beforeVars, beforeWI)
	if varsSet && strings.TrimSpace(nextVars) == "" {
		nextVars = "{}"
	}
	if wiSet && strings.TrimSpace(nextWI) == "" {
		nextWI = "{}"
	}
	if varsSet {
		entry.session.VarsJSON = stripRestoredOwnedVars(entry.worldSpec, nextVars)
	}
	if wiSet {
		entry.wiStateJSON = nextWI
	}
	if varsSet && nextVars != beforeVars {
		appendEphemeralVariableEventLocked(entry, sid, 0, "turn_delete", deleteReason(turnID), beforeVars, nextVars)
	}
	if varsSet || wiSet {
		entry.session.UpdatedAt = time.Now().UnixMilli()
	}
	entry.revision++
	for _, t := range removed {
		delete(entry.messages.pages, t.ID)
	}
	pruneEphemeralChaptersLocked(entry)
	return nil
}

func removeEphemeralChaptersCoveringFloorLocked(entry *ephemeralEntry, floor int) {
	if entry == nil || floor <= 0 || len(entry.chapters) == 0 {
		return
	}
	kept := entry.chapters[:0]
	removed := false
	for _, c := range entry.chapters {
		if c.StartFloor <= floor && floor <= c.EndFloor {
			removed = true
			continue
		}
		kept = append(kept, c)
	}
	if !removed {
		entry.chapters = kept
		return
	}
	reindexEphemeralChapters(kept)
	entry.chapters = kept
}

func reindexEphemeralChapters(chapters []SessionChapter) {
	for i := range chapters {
		chapters[i].ChapterIndex = i + 1
	}
}

func validEphemeralChaptersForTurns(turns []Turn, chapters []SessionChapter) []SessionChapter {
	turnSet := make(map[int64]int, len(turns))
	for i, t := range turns {
		turnSet[t.ID] = i + 1
	}
	kept := make([]SessionChapter, 0, len(chapters))
	for _, c := range chapters {
		if c.StartTurnID <= 0 || c.EndTurnID <= 0 || c.EndFloor < c.StartFloor {
			continue
		}
		startFloor, startOK := turnSet[c.StartTurnID]
		endFloor, endOK := turnSet[c.EndTurnID]
		if !startOK || !endOK || startFloor > endFloor {
			continue
		}
		// The original span proves no turn inside the chapter was deleted or truncated.
		if endFloor-startFloor != c.EndFloor-c.StartFloor {
			continue
		}
		c.StartFloor, c.EndFloor = startFloor, endFloor
		kept = append(kept, c)
	}
	reindexEphemeralChapters(kept)
	return kept
}

func pruneEphemeralChaptersLocked(entry *ephemeralEntry) {
	if entry == nil || len(entry.chapters) == 0 {
		return
	}
	entry.chapters = validEphemeralChaptersForTurns(entry.turns, entry.chapters)
}

func (s *Store) commitEphemeralAssistantTurn(sessionID, content, stateJSON, varsJSON, wiStateJSON string) (*Turn, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	now := time.Now().UnixMilli()
	tid := s.allocEphemeralTurnIDLocked(sessionID)
	t := Turn{
		ID:        tid,
		SessionID: sessionID,
		Role:      "assistant",
		Content:   content,
		StateJSON: stateJSON,
		CreatedAt: now,
	}
	entry.turns = append(entry.turns, t)
	entry.syncPages(t, "new", nil)
	if varsJSON != "" {
		entry.session.VarsJSON = stripRestoredOwnedVars(entry.worldSpec, varsJSON)
	}
	if wiStateJSON != "" {
		entry.wiStateJSON = wiStateJSON
	}
	entry.session.UpdatedAt = now
	entry.revision++
	cp := t
	return &cp, nil
}

func (s *Store) appendEphemeralTurnSwipe(sessionID, content string, tracesRaw json.RawMessage, preVars, preWI, postVars, postWI string) (*Turn, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	if len(entry.turns) == 0 || entry.turns[len(entry.turns)-1].Role != "assistant" {
		preVars = stripRestoredOwnedVars(entry.worldSpec, preVars)
		postVars = stripRestoredOwnedVars(entry.worldSpec, postVars)
		stBytes, _ := json.Marshal(TurnState{
			Traces:          tracesRaw,
			PreVarsJSON:     preVars,
			PreWIStateJSON:  preWI,
			PostVarsJSON:    postVars,
			PostWIStateJSON: postWI,
		})
		now := time.Now().UnixMilli()
		tid := s.allocEphemeralTurnIDLocked(sessionID)
		t := Turn{
			ID:        tid,
			SessionID: sessionID,
			Role:      "assistant",
			Content:   content,
			StateJSON: publicTurnState(string(stBytes)),
			CreatedAt: now,
		}
		entry.turns = append(entry.turns, t)
		entry.syncPages(t, "new", nil)
		if postVars != "" {
			entry.session.VarsJSON = postVars
		}
		if postWI != "" {
			entry.wiStateJSON = postWI
		}
		entry.session.UpdatedAt = now
		entry.revision++
		cp := t
		return &cp, nil
	}

	lastIdx := len(entry.turns) - 1
	last := &entry.turns[lastIdx]
	preVars = stripRestoredOwnedVars(entry.worldSpec, preVars)
	postVars = stripRestoredOwnedVars(entry.worldSpec, postVars)
	var st TurnState
	if last.StateJSON != "" {
		_ = json.Unmarshal([]byte(last.StateJSON), &st)
	}
	if len(st.Swipes) == 0 {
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
			PostVarsJSON:    stripRestoredOwnedVars(entry.worldSpec, st.PostVarsJSON),
			PostWIStateJSON: st.PostWIStateJSON,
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
	stateBytes, _ := json.Marshal(st)
	last.Content = content
	last.StateJSON = projectStoredTurnState(last.StateJSON, string(stateBytes))
	entry.syncPages(*last, "append", nil)
	if postVars != "" {
		entry.session.VarsJSON = postVars
	}
	if postWI != "" {
		entry.wiStateJSON = postWI
	}
	entry.session.UpdatedAt = now
	removeEphemeralChaptersCoveringFloorLocked(entry, lastIdx+1)
	entry.revision++
	cp := *last
	return &cp, nil
}

func (s *Store) switchEphemeralTurnSwipe(turnID int64, targetIdx int) (*Turn, *Session, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	sid, ok := s.ephTurnToSess[turnID]
	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	entry, ok := s.ephSessions[sid]
	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	for i := range entry.turns {
		if entry.turns[i].ID != turnID {
			continue
		}
		t := &entry.turns[i]
		var st TurnState
		if t.StateJSON != "" {
			_ = json.Unmarshal([]byte(t.StateJSON), &st)
		}
		if len(st.Swipes) == 0 {
			cp := *t
			return &cp, cloneSession(entry.session), nil
		}
		for i := range st.Swipes {
			st.Swipes[i].PreVarsJSON = stripRestoredOwnedVars(entry.worldSpec, st.Swipes[i].PreVarsJSON)
			st.Swipes[i].PostVarsJSON = stripRestoredOwnedVars(entry.worldSpec, st.Swipes[i].PostVarsJSON)
		}
		st.PreVarsJSON = stripRestoredOwnedVars(entry.worldSpec, st.PreVarsJSON)
		st.PostVarsJSON = stripRestoredOwnedVars(entry.worldSpec, st.PostVarsJSON)
		n := len(st.Swipes)
		idx := ((targetIdx % n) + n) % n
		if st.SwipeIndex >= 0 && st.SwipeIndex < n && st.SwipeIndex == idx {
			cp := *t
			return &cp, cloneSession(entry.session), nil
		}
		if !entry.storyTail(i) && (entry.pageEdited(turnID) || swipeCandidatesHaveState(&st, st.Swipes)) {
			return nil, nil, ErrHistoricalSwipeNeedsFork
		}
		if err := entry.guardWorldHistorySuffix(turnID, entry.storyTail(i)); err != nil {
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
		t.Content = cand.Content
		t.StateJSON = projectStoredTurnState(t.StateJSON, string(stateBytes))
		entry.syncPages(*t, "switch", nil)
		beforeVars := entry.session.VarsJSON
		if cand.PostVarsJSON != "" {
			entry.session.VarsJSON = cand.PostVarsJSON
		}
		if cand.PostWIStateJSON != "" {
			entry.wiStateJSON = cand.PostWIStateJSON
		}
		appendEphemeralVariableEventLocked(entry, sid, turnID, "swipe_switch", fmt.Sprintf("swipe %d", idx), beforeVars, entry.session.VarsJSON)
		entry.session.UpdatedAt = time.Now().UnixMilli()
		removeEphemeralChaptersCoveringFloorLocked(entry, i+1)
		entry.revision++
		cp := *t
		return &cp, cloneSession(entry.session), nil
	}
	return nil, nil, sql.ErrNoRows
}

func (s *Store) forkEphemeralSession(newID, srcSessionID string, upToTurnID int64) (*Session, error) {
	if !IsEphemeralSession(newID) {
		newID = EphemeralPrefix + strings.TrimSpace(newID)
	}
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	src, ok := s.ephSessions[srcSessionID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	forkVars, forkWI := src.session.VarsJSON, src.wiStateJSON
	var forkRemaining, forkRemoved []Turn
	for _, turn := range src.turns {
		if upToTurnID > 0 && turn.ID > upToTurnID {
			forkRemoved = append(forkRemoved, turn)
		} else {
			forkRemaining = append(forkRemaining, turn)
		}
	}
	var forkVarsSet bool
	forkVars, forkWI, forkVarsSet, _ = rollbackSnapshotTarget(forkRemaining, forkRemoved, forkVars, forkWI)
	if !forkVarsSet {
		for _, ev := range src.varEvents {
			if upToTurnID > 0 && ev.TurnID > upToTurnID {
				continue
			}
			if strings.TrimSpace(ev.AfterJSON) != "" {
				forkVars = ev.AfterJSON
			}
		}
	}
	forkVars = stripRestoredOwnedVars(src.worldSpec, forkVars)
	srcLedger, err := src.worldLedger(upToTurnID, world.ProfileFromSpec(src.worldSpec))
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	next := &ephemeralEntry{
		session: Session{
			ID:                newID,
			CardID:            src.session.CardID,
			CardName:          src.session.CardName,
			Title:             src.session.Title + " · 分支",
			VarsJSON:          forkVars,
			ScratchPrompt:     src.session.ScratchPrompt,
			LoreOverridesJSON: src.session.LoreOverridesJSON,
			PersonaID:         src.session.PersonaID,
			WorldbookIDs:      append([]string(nil), src.session.WorldbookIDs...),
			Ephemeral:         true,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		worldSpec:   src.worldSpec,
		wiStateJSON: forkWI,
		turns:       make([]Turn, 0, len(src.turns)),
	}
	turnIDMap := make(map[int64]int64, len(src.turns))
	var newHandles []int64
	cleanup := true
	defer func() {
		if cleanup {
			for _, id := range newHandles {
				delete(s.ephTurnToSess, id)
			}
		}
	}()
	for _, t := range src.turns {
		if upToTurnID > 0 && t.ID > upToTurnID {
			break
		}
		tid := s.allocEphemeralTurnIDLocked(newID)
		newHandles = append(newHandles, tid)
		turnIDMap[t.ID] = tid
		pages, err := src.messages.read(t.ID)
		if err != nil {
			return nil, err
		}
		if next.messages.pages == nil {
			next.messages.pages = make(map[int64][]MessagePage)
		}
		for i := range pages {
			pages[i].SessionID = newID
			pages[i].TurnID = tid
			pages[i].CandidateID = newTurnRunID()
			pages[i].SelectionEpoch = 1
		}
		next.messages.pages[tid] = pages
		next.turns = append(next.turns, Turn{
			ID:        tid,
			SessionID: newID,
			Role:      t.Role,
			Content:   t.Content,
			StateJSON: publicTurnState(t.StateJSON),
			CreatedAt: t.CreatedAt,
		})
	}
	mappedChapters := make([]SessionChapter, 0, len(src.chapters))
	for _, ch := range src.chapters {
		startID, startOK := turnIDMap[ch.StartTurnID]
		endID, endOK := turnIDMap[ch.EndTurnID]
		if ch.StartTurnID <= 0 || ch.EndTurnID <= 0 || !startOK || !endOK {
			continue
		}
		cp := ch
		cp.ID = s.nextEphemeralIDLocked()
		cp.SessionID = newID
		cp.StartTurnID = startID
		cp.EndTurnID = endID
		mappedChapters = append(mappedChapters, cp)
	}
	next.chapters = validEphemeralChaptersForTurns(next.turns, mappedChapters)
	for _, ev := range src.varEvents {
		cp := ev
		cp.SessionID = newID
		if mapped, ok := turnIDMap[ev.TurnID]; ok {
			cp.TurnID = mapped
		} else if ev.TurnID > 0 {
			continue // event after the fork point (or from removed turns)
		}
		next.varEvents = append(next.varEvents, cp)
	}
	nextLedger := &worldLedger{sid: newID, revision: next.revision}
	for _, t := range next.turns {
		if t.Role == "system" {
			continue
		}
		if err = nextLedger.addTurn(t.ID, t.StateJSON, next.messages.pages[t.ID]); err != nil {
			return nil, err
		}
	}
	events, err := remapLedger(srcLedger, nextLedger, turnIDMap)
	if err != nil {
		return nil, err
	}
	next.world.events = events
	s.ephSessions[newID] = next
	cleanup = false
	return cloneSession(next.session), nil
}

// ResetEphemeralSession wipes turns and restores initial opening/vars inside an ephemeral session while preserving its ScratchPrompt.
func (s *Store) ResetEphemeralSession(ctx context.Context, sessionID, openingText, initialVarsJSON string) (*Session, []Turn, error) {
	var swipes []string
	if openingText != "" {
		swipes = []string{openingText}
	}
	return s.ResetEphemeralSessionWithSwipes(ctx, sessionID, swipes, 0, initialVarsJSON)
}

// ResetEphemeralSessionWithSwipes clears an ephemeral thread and reseeds its greeting turn with swipes.
func (s *Store) ResetEphemeralSessionWithSwipes(_ context.Context, sessionID string, swipes []string, swipeIndex int, initialVarsJSON string) (*Session, []Turn, error) {
	openingText, stateJSON := buildGreetingTurnState(swipes, swipeIndex, time.Now().UnixMilli())
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[sessionID]
	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	if err := entry.guardWorldAny(); err != nil {
		return nil, nil, err
	}
	s.retireEphemeralHandlesLocked(sessionID)
	entry.turns = entry.turns[:0]
	entry.messages = ramPages{}
	entry.chapters = nil
	entry.varEvents = nil
	if strings.TrimSpace(initialVarsJSON) == "" {
		initialVarsJSON = "{}"
	}
	initialVarsJSON = stripRestoredOwnedVars(entry.worldSpec, initialVarsJSON)
	now := time.Now().UnixMilli()
	entry.session.VarsJSON = initialVarsJSON
	entry.wiStateJSON = "{}"
	entry.session.UpdatedAt = now
	if openingText != "" {
		tid := s.allocEphemeralTurnIDLocked(sessionID)
		entry.turns = append(entry.turns, Turn{
			ID:        tid,
			SessionID: sessionID,
			Role:      "assistant",
			Content:   openingText,
			StateJSON: stateJSON,
			CreatedAt: now,
		})
		entry.syncPages(entry.turns[len(entry.turns)-1], "new", nil)
	}
	return cloneSession(entry.session), cloneTurns(entry.turns), nil
}

func (s *Store) replaceEphemeralTurnSwipes(turnID int64, swipes []string, swipeIndex int) (*Turn, *Session, error) {
	if len(swipes) == 0 {
		return nil, nil, fmt.Errorf("swipes cannot be empty")
	}
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	sid, ok := s.ephTurnToSess[turnID]
	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	entry, ok := s.ephSessions[sid]
	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	for i := range entry.turns {
		if entry.turns[i].ID != turnID {
			continue
		}
		t := &entry.turns[i]
		if err := entry.guardWorldSuffix(turnID); err != nil {
			return nil, nil, err
		}
		var st TurnState
		if t.StateJSON != "" {
			_ = json.Unmarshal([]byte(t.StateJSON), &st)
		}
		now := time.Now().UnixMilli()
		n := len(swipes)
		idx := ((swipeIndex % n) + n) % n
		cands := make([]SwipeCandidate, n)
		for j, content := range swipes {
			if j < len(st.Swipes) {
				cands[j] = st.Swipes[j]
			} else {
				cands[j] = SwipeCandidate{CreatedAt: now}
			}
			cands[j].Content = content
			cands[j].PreVarsJSON = stripRestoredOwnedVars(entry.worldSpec, cands[j].PreVarsJSON)
			cands[j].PostVarsJSON = stripRestoredOwnedVars(entry.worldSpec, cands[j].PostVarsJSON)
		}
		if !entry.storyTail(i) && (entry.pageEdited(turnID) || swipeCandidatesHaveState(&st, cands)) {
			return nil, nil, ErrHistoricalSwipeNeedsFork
		}
		st.Swipes = cands
		beforeContent := t.Content
		beforeIdx := st.SwipeIndex
		st.SwipeIndex = idx
		cand := cands[idx]
		st.Traces = cand.Traces
		st.PreVarsJSON = cand.PreVarsJSON
		st.PreWIStateJSON = cand.PreWIStateJSON
		st.PostVarsJSON = cand.PostVarsJSON
		st.PostWIStateJSON = cand.PostWIStateJSON
		stateBytes, _ := json.Marshal(st)
		t.Content = cand.Content
		t.StateJSON = projectStoredTurnState(t.StateJSON, string(stateBytes))
		entry.syncPages(*t, "replace", nil)
		beforeVars := entry.session.VarsJSON
		if cand.PostVarsJSON != "" {
			entry.session.VarsJSON = cand.PostVarsJSON
		}
		if cand.PostWIStateJSON != "" {
			entry.wiStateJSON = cand.PostWIStateJSON
		}
		appendEphemeralVariableEventLocked(entry, sid, turnID, "swipe_replace", fmt.Sprintf("swipe %d", idx), beforeVars, entry.session.VarsJSON)
		entry.session.UpdatedAt = now
		if beforeContent != t.Content || beforeIdx != st.SwipeIndex {
			removeEphemeralChaptersCoveringFloorLocked(entry, i+1)
		}
		entry.revision++
		cp := *t
		return &cp, cloneSession(entry.session), nil
	}
	return nil, nil, sql.ErrNoRows
}

// UpdateSessionScratchPrompt updates the optional custom system prompt (and optionally title) on either ephemeral or persisted sessions.
func (s *Store) UpdateSessionScratchPrompt(ctx context.Context, sessionID, scratchPrompt, customTitle string) (*Session, error) {
	cleanPrompt := strings.TrimSpace(scratchPrompt)
	cleanTitle := strings.TrimSpace(customTitle)
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		entry.session.ScratchPrompt = cleanPrompt
		if cleanTitle != "" {
			entry.session.Title = cleanTitle
		}
		entry.session.UpdatedAt = time.Now().UnixMilli()
		return cloneSession(entry.session), nil
	}

	now := time.Now().UnixMilli()
	if cleanTitle != "" {
		_, err := s.db.ExecContext(ctx, `UPDATE sessions SET scratch_prompt = ?, title = ?, updated_at = ? WHERE id = ?`, cleanPrompt, cleanTitle, now, sessionID)
		if err != nil {
			return nil, err
		}
	} else {
		_, err := s.db.ExecContext(ctx, `UPDATE sessions SET scratch_prompt = ?, updated_at = ? WHERE id = ?`, cleanPrompt, now, sessionID)
		if err != nil {
			return nil, err
		}
	}
	return s.GetSession(ctx, sessionID)
}

// UpdateSessionLoreOverrides updates per-session worldbook status/content overrides on either ephemeral or persisted sessions.
func (s *Store) UpdateSessionLoreOverrides(ctx context.Context, sessionID, overridesJSON string) (*Session, error) {
	trimmed := strings.TrimSpace(overridesJSON)
	if trimmed == "" {
		trimmed = "{}"
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, fmt.Errorf("invalid loreOverridesJson: %w", err)
	}
	normalized := "{}"
	if len(parsed) > 0 {
		if b, err := json.Marshal(parsed); err == nil {
			normalized = string(b)
		}
	}

	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		if normalized == "{}" {
			entry.session.LoreOverridesJSON = ""
		} else {
			entry.session.LoreOverridesJSON = normalized
		}
		entry.session.UpdatedAt = time.Now().UnixMilli()
		return cloneSession(entry.session), nil
	}

	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET lore_overrides_json = ?, updated_at = ? WHERE id = ?`, normalized, now, sessionID); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

// PromoteSession atomically persists an in-memory ephemeral session (including all turns, swipes, vars, WI state, and scratch prompt) into SQLite.
func (s *Store) PromoteSession(ctx context.Context, tmpSessionID, permID, customTitle string) (*Session, []Turn, error) {
	if !IsEphemeralSession(tmpSessionID) {
		sess, err := s.GetSession(ctx, tmpSessionID)
		if err != nil {
			return nil, nil, err
		}
		turns, err := s.ListTurns(ctx, tmpSessionID)
		return sess, turns, err
	}
	permID = strings.TrimPrefix(strings.TrimSpace(permID), EphemeralPrefix)
	if permID == "" {
		permID = fmt.Sprintf("s_%d", time.Now().UnixNano())
	}

	if IsEphemeralSession(permID) {
		return nil, nil, ErrMessageDenied
	}
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[tmpSessionID]
	var snapSession Session
	var snapWI string
	var snapTurns []Turn
	var snapChapters []SessionChapter
	if ok {
		snapSession = entry.session
		snapSession.VarsJSON = stripRestoredOwnedVars(entry.worldSpec, snapSession.VarsJSON)
		snapWI = entry.wiStateJSON
		snapTurns = cloneTurns(entry.turns)
		snapChapters = validEphemeralChaptersForTurns(snapTurns, cloneChapters(entry.chapters))
	}

	if !ok {
		return nil, nil, sql.ErrNoRows
	}
	srcLedger, err := entry.worldLedger(0, world.ProfileFromSpec(entry.worldSpec))
	if err != nil {
		return nil, nil, err
	}

	title := strings.TrimSpace(customTitle)
	if title == "" {
		title = strings.TrimSuffix(snapSession.Title, " · 无痕试玩")
		if snapSession.CardID == ScratchCardID && (title == "" || title == "灵感随手聊") {
			// Auto-derive a concise title from first user message when promoting a scratch chat
			for _, t := range snapTurns {
				if t.Role == "user" && strings.TrimSpace(t.Content) != "" {
					runes := []rune(strings.TrimSpace(strings.ReplaceAll(t.Content, "\n", " ")))
					if len(runes) > 22 {
						title = string(runes[:22]) + "…"
					} else {
						title = string(runes)
					}
					break
				}
			}
		}
		if title == "" {
			title = snapSession.Title
		}
	}
	if strings.TrimSpace(snapWI) == "" {
		snapWI = "{}"
	}
	now := time.Now().UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	loreOverrides := strings.TrimSpace(snapSession.LoreOverridesJSON)
	if loreOverrides == "" {
		loreOverrides = "{}"
	}
	wbBytes, _ := json.Marshal(snapSession.WorldbookIDs)
	wbJSON := string(wbBytes)
	if len(snapSession.WorldbookIDs) == 0 {
		wbJSON = "[]"
	}
	specJSON, err := encodeWorldSpecSnapshot(entry.worldSpec)
	if err != nil {
		return nil, nil, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (id, card_id, title, vars_json, wi_state_json, scratch_prompt, lore_overrides_json, persona_id, worldbook_ids_json, world_spec_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, permID, snapSession.CardID, title, snapSession.VarsJSON, snapWI, snapSession.ScratchPrompt, loreOverrides, snapSession.PersonaID, wbJSON, specJSON, snapSession.CreatedAt, now)
	if err != nil {
		return nil, nil, err
	}
	turnIDMap := make(map[int64]int64, len(snapTurns))
	for _, t := range snapTurns {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO turns (session_id, role, content, state_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, permID, t.Role, t.Content, publicTurnState(t.StateJSON), t.CreatedAt)
		if err != nil {
			return nil, nil, err
		}
		newTID, _ := res.LastInsertId()
		turnIDMap[t.ID] = newTID
		if err := promotePages(ctx, tx, permID, newTID, entry.messages.pages[t.ID]); err != nil {
			return nil, nil, err
		}
	}
	for _, ch := range snapChapters {
		startTurnID, startOK := turnIDMap[ch.StartTurnID]
		endTurnID, endOK := turnIDMap[ch.EndTurnID]
		if !startOK || !endOK {
			continue
		}
		pinnedInt := 0
		if ch.Pinned {
			pinnedInt = 1
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO session_chapters (
				session_id, chapter_index, start_turn_id, end_turn_id, start_floor, end_floor,
				title, summary, state_note, hooks, pinned, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, permID, ch.ChapterIndex, startTurnID, endTurnID,
			ch.StartFloor, ch.EndFloor, ch.Title, ch.Summary, ch.StateNote, ch.Hooks, pinnedInt, ch.CreatedAt, now)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := copyWorldTx(ctx, tx, srcLedger, permID, turnIDMap); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}

	s.retireEphemeralHandlesLocked(tmpSessionID)
	delete(s.ephSessions, tmpSessionID)
	savedSess, err := s.GetSession(ctx, permID)
	if err != nil {
		return nil, nil, err
	}
	savedTurns, err := s.ListTurns(ctx, permID)
	return savedSess, savedTurns, err
}
