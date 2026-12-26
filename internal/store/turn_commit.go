package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// CommitTurnTransaction atomically applies all staged memory/variable/turn facts.
// If the session revision moved since Begin, it rejects the commit with ErrTurnConflict.
func (s *Store) CommitTurnTransaction(ctx context.Context, tx *TurnTransaction, payload TurnCommitPayload) (*Turn, error) {
	if tx == nil {
		return nil, ErrTurnRevoked
	}
	if IsEphemeralSession(tx.SessionID) {
		return s.commitEphemeralTurnTransaction(ctx, tx, payload)
	}

	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = sqlTx.Rollback()
		}
	}()

	var baseRevision int64
	var sessionID, status string
	err = sqlTx.QueryRowContext(ctx, `SELECT session_id, status, base_revision FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&sessionID, &status, &baseRevision)
	if err != nil || sessionID != tx.SessionID || status != "staging" {
		return nil, ErrTurnRevoked
	}
	var curVars, curWI string
	var curRevision int64
	var cardID string
	err = sqlTx.QueryRowContext(ctx, `SELECT COALESCE(vars_json,'{}'), COALESCE(wi_state_json,'{}'), COALESCE(state_revision,0), card_id FROM sessions WHERE id=?`, tx.SessionID).Scan(&curVars, &curWI, &curRevision, &cardID)
	if err != nil {
		return nil, err
	}
	spec, err := loadSessionWorldSpecTx(ctx, sqlTx, tx.SessionID)
	if err != nil {
		return nil, err
	}
	if curRevision != tx.BaseRevision || curRevision != baseRevision {
		now := time.Now().UnixMilli()
		if err := rejectStoryCommitTx(ctx, sqlTx, tx, now); err != nil {
			return nil, err
		}
		committed = true
		return nil, ErrTurnConflict
	}

	if err = payload.Message.validateTx(ctx, sqlTx, tx.SessionID); err != nil {
		if errors.Is(err, ErrTurnConflict) {
			now := time.Now().UnixMilli()
			if rejectErr := rejectStoryCommitTx(ctx, sqlTx, tx, now); rejectErr != nil {
				return nil, rejectErr
			}
			committed = true
			return nil, ErrTurnConflict
		}
		return nil, err
	}
	now := time.Now().UnixMilli()
	var running bool
	if err = sqlTx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM turn_tool_calls WHERE run_id=? AND status='running') OR EXISTS(SELECT 1 FROM external_effect WHERE run_id=? AND status='pending')`, tx.RunID, tx.RunID).Scan(&running); err != nil {
		return nil, err
	}
	if running {
		return nil, ErrTurnTransaction
	}
	var saved *Turn
	if payload.Regenerate {
		saved, err = applyRegenerateTurnTx(ctx, sqlTx, tx.SessionID, payload, now)
	} else {
		saved, err = insertAssistantTurnTx(ctx, sqlTx, tx.SessionID, payload.Content, payload.StateJSON, now)
	}
	if err != nil {
		return nil, err
	}

	swipeIndex := 0
	{
		var st TurnState
		if saved.StateJSON != "" && json.Unmarshal([]byte(saved.StateJSON), &st) == nil && len(st.Swipes) > 0 {
			swipeIndex = st.SwipeIndex
		}
	}
	if payload.Message.Initial != nil {
		res, e := sqlTx.ExecContext(ctx, `UPDATE message_state SET vars_json=?,init_from='turn' WHERE session_id=? AND turn_id=? AND candidate_id=(SELECT candidate_id FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?) AND revision=1`, string(payload.Message.Initial), tx.SessionID, saved.ID, tx.SessionID, saved.ID, swipeIndex)
		if e != nil {
			return nil, e
		}
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return nil, ErrTurnConflict
		}
	}
	if len(payload.WorldCommands) > 0 {
		if err = commitWorldTx(ctx, sqlTx, tx.RunID, saved, payload.WorldCommands); err != nil {
			return nil, err
		}
	}
	if err := appendStoryCommitForTurn(ctx, sqlTx, tx.SessionID, tx.RunID, saved.ID, swipeIndex); err != nil {
		return nil, err
	}
	if err := syncMemoriesActiveForTurnTx(ctx, sqlTx, tx.SessionID, saved.ID, swipeIndex); err != nil {
		return nil, err
	}
	if err := syncMemoryForgetsActiveForTurnTx(ctx, sqlTx, tx.SessionID, saved.ID, swipeIndex); err != nil {
		return nil, err
	}
	ops, err := loadTurnOpsTx(ctx, sqlTx, tx.RunID)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		switch op.OpType {
		case "memory_save":
			var mp StagedMemoryPayload
			if err := json.Unmarshal([]byte(op.PayloadJSON), &mp); err != nil {
				continue
			}
			if strings.TrimSpace(mp.Content) == "" || cardID == "" || cardID == ScratchCardID {
				continue
			}
			imp := mp.Importance
			if imp <= 0 {
				imp = 50
			}
			if imp > 100 {
				imp = 100
			}
			conf := mp.Confidence
			if conf < 0 {
				conf = 0
			}
			if conf > 1 {
				conf = 1
			}
			if conf == 0 {
				conf = 0.8
			}
			// Memory provenance is the committed assistant floor (and the active
			// swipe candidate) so swipe/delete can roll back exactly this version.
			if _, err := addMemoryTx(ctx, sqlTx, cardID, mp.Category, mp.Content, tx.SessionID, saved.ID, swipeIndex, imp, conf, true, now); err != nil {
				return nil, err
			}
		case "memory_forget":
			var mp StagedMemoryPayload
			if err := json.Unmarshal([]byte(op.PayloadJSON), &mp); err != nil {
				continue
			}
			if mp.MemoryID > 0 && cardID != "" {
				var exists int
				if err := sqlTx.QueryRowContext(ctx, `SELECT COUNT(1) FROM memories WHERE id=? AND card_id=? AND (source_session_id='' OR source_turn_id=0 OR source_session_id=?)`, mp.MemoryID, cardID, tx.SessionID).Scan(&exists); err != nil {
					return nil, err
				}
				if exists > 0 {
					var protected bool
					if err := sqlTx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_heads WHERE memory_id=? AND session_id=? AND (hidden=1 OR locked=1))`, mp.MemoryID, tx.SessionID).Scan(&protected); err != nil {
						return nil, err
					}
					if protected {
						return nil, ErrTurnConflict
					}
					// Forgetting is a reversible tombstone tied to this floor/candidate;
					// switching swipes or regenerating can reactivate the memory.
					if _, err := sqlTx.ExecContext(ctx, `INSERT INTO memory_forgets (card_id, memory_id, source_session_id, source_turn_id, source_swipe_index, active, created_at) VALUES (?, ?, ?, ?, ?, 1, ?)`, cardID, mp.MemoryID, tx.SessionID, saved.ID, swipeIndex, now); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	finalVars := payload.VarsJSON
	if finalVars == "" {
		finalVars = curVars
	}
	if finalVars != curVars && spec != nil {
		if err := world.CheckVarsMutation(spec, curVars, finalVars); err != nil {
			return nil, err
		}
	}
	finalWI := payload.WIStateJSON
	if finalWI == "" {
		finalWI = curWI
	}
	if _, err := sqlTx.ExecContext(ctx, `UPDATE sessions SET vars_json=?, wi_state_json=?, updated_at=?, state_revision=COALESCE(state_revision,0)+1 WHERE id=?`, finalVars, finalWI, now, tx.SessionID); err != nil {
		return nil, err
	}
	if finalVars != curVars {
		source := payload.VarsSource
		if source == "" {
			source = "runtime"
		}
		reason := payload.VarsReason
		if reason == "" {
			reason = "turn commit"
		}
		patch := BuildVariablePatch(curVars, finalVars)
		res, err := sqlTx.ExecContext(ctx, `INSERT INTO session_var_events(session_id,turn_id,source,reason,patch_json,before_json,after_json,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			tx.SessionID, saved.ID, source, reason, patch, curVars, finalVars, now)
		if err != nil {
			return nil, err
		}
		eventID, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		if err := recordActivityVarLinkTx(ctx, sqlTx, eventID, tx.SessionID, tx.RunID, saved.ID, now); err != nil {
			return nil, err
		}
	}
	if _, err := sqlTx.ExecContext(ctx, `UPDATE turn_transactions SET status='committed', turn_id=?, updated_at=? WHERE run_id=?`, saved.ID, now, tx.RunID); err != nil {
		return nil, err
	}
	if _, err := sqlTx.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		tx.RunID, tx.SessionID, "", "", "commit", 1, fmt.Sprintf("turn_id=%d ops=%d", saved.ID, len(ops)), now); err != nil {
		return nil, err
	}
	if err := sqlTx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	tx.Status = "committed"
	tx.TurnID = saved.ID
	tx.UpdatedAt = now
	return saved, nil
}

func loadTurnOpsTx(ctx context.Context, tx *sql.Tx, runID string) ([]TurnOperation, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,run_id,call_id,op_type,payload_json,created_at FROM turn_transaction_ops WHERE run_id=? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnOperation
	for rows.Next() {
		var op TurnOperation
		if err := rows.Scan(&op.ID, &op.RunID, &op.CallID, &op.OpType, &op.PayloadJSON, &op.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func insertAssistantTurnTx(ctx context.Context, tx *sql.Tx, sessionID, content, stateJSON string, now int64) (*Turn, error) {
	stateJSON = publicTurnState(stateJSON)
	res, err := tx.ExecContext(ctx, `INSERT INTO turns(session_id,role,content,state_json,created_at) VALUES(?, 'assistant', ?, ?, ?)`, sessionID, content, stateJSON, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Turn{ID: id, SessionID: sessionID, Role: "assistant", Content: content, StateJSON: stateJSON, CreatedAt: now}, nil
}

func applyRegenerateTurnTx(ctx context.Context, tx *sql.Tx, sessionID string, payload TurnCommitPayload, now int64) (*Turn, error) {
	var last Turn
	err := tx.QueryRowContext(ctx, `SELECT id, session_id, role, content, state_json, created_at FROM turns WHERE session_id=? ORDER BY id DESC LIMIT 1`, sessionID).Scan(&last.ID, &last.SessionID, &last.Role, &last.Content, &last.StateJSON, &last.CreatedAt)
	if err != nil || last.Role != "assistant" {
		stBytes, _ := json.Marshal(TurnState{
			Traces:          payload.TracesRaw,
			PreVarsJSON:     payload.PreVarsJSON,
			PreWIStateJSON:  payload.PreWIStateJSON,
			PostVarsJSON:    payload.PostVarsJSON,
			PostWIStateJSON: payload.PostWIStateJSON,
		})
		return insertAssistantTurnTx(ctx, tx, sessionID, payload.Content, string(stBytes), now)
	}
	var st TurnState
	if last.StateJSON != "" {
		_ = json.Unmarshal([]byte(last.StateJSON), &st)
	}
	if len(st.Swipes) == 0 {
		origPreVars := st.PreVarsJSON
		if origPreVars == "" {
			origPreVars = payload.PreVarsJSON
		}
		origPreWI := st.PreWIStateJSON
		if origPreWI == "" {
			origPreWI = payload.PreWIStateJSON
		}
		st.Swipes = append(st.Swipes, SwipeCandidate{
			Content: last.Content, Traces: st.Traces,
			PreVarsJSON: origPreVars, PreWIStateJSON: origPreWI,
			PostVarsJSON: st.PostVarsJSON, PostWIStateJSON: st.PostWIStateJSON,
			CreatedAt: last.CreatedAt,
		})
	}
	st.Swipes = append(st.Swipes, SwipeCandidate{
		Content: payload.Content, Traces: payload.TracesRaw,
		PreVarsJSON: payload.PreVarsJSON, PreWIStateJSON: payload.PreWIStateJSON,
		PostVarsJSON: payload.PostVarsJSON, PostWIStateJSON: payload.PostWIStateJSON,
		CreatedAt: now,
	})
	st.SwipeIndex = len(st.Swipes) - 1
	st.Traces = payload.TracesRaw
	st.PreVarsJSON = payload.PreVarsJSON
	st.PreWIStateJSON = payload.PreWIStateJSON
	st.PostVarsJSON = payload.PostVarsJSON
	st.PostWIStateJSON = payload.PostWIStateJSON
	stateBytes, _ := json.Marshal(st)
	stateJSON := projectStoredTurnState(last.StateJSON, string(stateBytes))
	if err = changePages(ctx, tx, sessionID, last.ID, "append", st.SwipeIndex, len(st.Swipes)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turns SET content=?, state_json=? WHERE id=?`, payload.Content, stateJSON, last.ID); err != nil {
		return nil, err
	}
	last.Content = payload.Content
	last.StateJSON = stateJSON
	return &last, nil
}

func addMemoryTx(ctx context.Context, tx *sql.Tx, cardID, category, content, sourceSessionID string, sourceTurnID int64, sourceSwipeIndex int, importance int, confidence float64, setMeta bool, now int64) (*MemoryItem, error) {
	return writeMemoryTx(ctx, tx, cardID, category, content, sourceSessionID, sourceTurnID, sourceSwipeIndex, importance, confidence, setMeta, now, 0)
}

func writeMemoryTx(ctx context.Context, tx *sql.Tx, cardID, category, content, sourceSessionID string, sourceTurnID int64, sourceSwipeIndex int, importance int, confidence float64, setMeta bool, now, chapterID int64) (*MemoryItem, error) {
	content = strings.TrimSpace(content)
	if category == "" {
		category = "story"
	}
	var existing MemoryItem
	// Only an explicit replay of the same source tuple can reuse an old
	// unclassified row. Keep its ID, forget markers and review flag; never
	// attach such a row to a chapter, even for identical text at its tail.
	err := tx.QueryRowContext(ctx, `
 SELECT m.id, m.card_id, m.category, m.content, m.source_session_id, m.source_turn_id,
        m.importance, m.confidence, m.created_at, m.updated_at,
        o.memory_id IS NULL AND m.source_turn_id>0
 FROM memories m LEFT JOIN memory_origins o ON o.memory_id=m.id
 WHERE m.card_id=? AND m.content=? AND m.source_session_id=? AND m.source_turn_id=?
   AND COALESCE(m.source_swipe_index,0)=? AND (o.chapter_id=? OR (?=0 AND o.memory_id IS NULL))
 ORDER BY o.memory_id IS NULL, m.id LIMIT 1`, cardID, content, sourceSessionID, sourceTurnID, sourceSwipeIndex, chapterID, chapterID).
		Scan(&existing.ID, &existing.CardID, &existing.Category, &existing.Content, &existing.SourceSessionID, &existing.SourceTurnID, &existing.Importance, &existing.Confidence, &existing.CreatedAt, &existing.UpdatedAt, &existing.NeedsReview)
	existing.SourceChapterID = chapterID
	if err == nil {
		if setMeta {
			existing.Importance = importance
			existing.Confidence = confidence
		}
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET category=?, source_session_id=?, source_turn_id=?, source_swipe_index=?, active=1, importance=?, confidence=?, updated_at=? WHERE id=?`, category, sourceSessionID, sourceTurnID, sourceSwipeIndex, existing.Importance, existing.Confidence, now, existing.ID); err != nil {
			return nil, err
		}
		existing.Category = category
		existing.SourceSessionID = sourceSessionID
		existing.SourceTurnID = sourceTurnID
		existing.SourceSwipeIdx = sourceSwipeIndex
		existing.UpdatedAt = now
		return &existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO memories(card_id,category,content,source_session_id,source_turn_id,source_swipe_index,active,importance,confidence,created_at,updated_at) VALUES(?,?,?,?,?,?,1,?,?,?,?)`, cardID, category, content, sourceSessionID, sourceTurnID, sourceSwipeIndex, importance, confidence, now, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO memory_origins(memory_id,chapter_id) VALUES(?,?)`, id, chapterID); err != nil {
		return nil, err
	}
	return &MemoryItem{ID: id, SourceChapterID: chapterID, CardID: cardID, Category: category, Content: content, SourceSessionID: sourceSessionID, SourceTurnID: sourceTurnID, SourceSwipeIdx: sourceSwipeIndex, Importance: importance, Confidence: confidence, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) commitEphemeralTurnTransaction(ctx context.Context, tx *TurnTransaction, payload TurnCommitPayload) (*Turn, error) {
	s.ephMu.Lock()
	defer s.ephMu.Unlock()
	entry, ok := s.ephSessions[tx.SessionID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	spec := entry.worldSpec
	st, ok := entry.turnTxs[tx.RunID]
	if !ok || st.tx.Status != "staging" {
		return nil, ErrTurnRevoked
	}
	if entry.revision != tx.BaseRevision || entry.revision != st.tx.BaseRevision {
		entry.turnAudit = append(entry.turnAudit, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, Action: "commit_rejected", Allowed: false, Detail: "version conflict", CreatedAt: time.Now().UnixMilli()})
		return nil, ErrTurnConflict
	}
	if err := payload.Message.validateRAM(entry.messages.pages); err != nil {
		return nil, err
	}
	for _, c := range st.calls {
		if c.Status == "running" {
			return nil, ErrTurnTransaction
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Work on a private copy until the prospective page and world events have
	// both passed validation. No fallible operation follows publication.
	live := entry
	draft := *live
	draft.turns = cloneTurns(live.turns)
	draft.chapters = cloneChapters(live.chapters)
	draft.messages.pages = maps.Clone(live.messages.pages)
	entry = &draft
	now := time.Now().UnixMilli()
	var saved *Turn
	if payload.Regenerate {
		if len(entry.turns) > 0 && entry.turns[len(entry.turns)-1].Role == "assistant" {
			last := &entry.turns[len(entry.turns)-1]
			var ts TurnState
			if last.StateJSON != "" {
				_ = json.Unmarshal([]byte(last.StateJSON), &ts)
			}
			if len(ts.Swipes) == 0 {
				origPreVars := ts.PreVarsJSON
				if origPreVars == "" {
					origPreVars = payload.PreVarsJSON
				}
				origPreWI := ts.PreWIStateJSON
				if origPreWI == "" {
					origPreWI = payload.PreWIStateJSON
				}
				ts.Swipes = append(ts.Swipes, SwipeCandidate{Content: last.Content, Traces: ts.Traces, PreVarsJSON: origPreVars, PreWIStateJSON: origPreWI, PostVarsJSON: ts.PostVarsJSON, PostWIStateJSON: ts.PostWIStateJSON, CreatedAt: last.CreatedAt})
			}
			ts.Swipes = append(ts.Swipes, SwipeCandidate{Content: payload.Content, Traces: payload.TracesRaw, PreVarsJSON: payload.PreVarsJSON, PreWIStateJSON: payload.PreWIStateJSON, PostVarsJSON: payload.PostVarsJSON, PostWIStateJSON: payload.PostWIStateJSON, CreatedAt: now})
			ts.SwipeIndex = len(ts.Swipes) - 1
			ts.Traces = payload.TracesRaw
			ts.PreVarsJSON = payload.PreVarsJSON
			ts.PreWIStateJSON = payload.PreWIStateJSON
			ts.PostVarsJSON = payload.PostVarsJSON
			ts.PostWIStateJSON = payload.PostWIStateJSON
			stateBytes, _ := json.Marshal(ts)
			stateJSON := projectStoredTurnState(last.StateJSON, string(stateBytes))
			last.Content = payload.Content
			last.StateJSON = stateJSON
			removeEphemeralChaptersCoveringFloorLocked(entry, len(entry.turns))
			cp := *last
			saved = &cp
		} else {
			stBytes, _ := json.Marshal(TurnState{Traces: payload.TracesRaw, PreVarsJSON: payload.PreVarsJSON, PreWIStateJSON: payload.PreWIStateJSON, PostVarsJSON: payload.PostVarsJSON, PostWIStateJSON: payload.PostWIStateJSON})
			stBytes = []byte(publicTurnState(string(stBytes)))
			tid := s.allocEphemeralTurnIDLocked(tx.SessionID)
			saved = &Turn{ID: tid, SessionID: tx.SessionID, Role: "assistant", Content: payload.Content, StateJSON: string(stBytes), CreatedAt: now}
			entry.turns = append(entry.turns, *saved)
		}
	} else {
		tid := s.allocEphemeralTurnIDLocked(tx.SessionID)
		saved = &Turn{ID: tid, SessionID: tx.SessionID, Role: "assistant", Content: payload.Content, StateJSON: publicTurnState(payload.StateJSON), CreatedAt: now}
		entry.turns = append(entry.turns, *saved)
	}
	entry.syncPages(*saved, "append", payload.Message.Initial)
	if len(payload.WorldCommands) > 0 {
		if err := entry.commitWorldRAM(ctx, tx.RunID, saved.ID, payload.WorldCommands, world.ProfileFromSpec(spec)); err != nil {
			if len(entry.turns) > len(live.turns) {
				delete(s.ephTurnToSess, saved.ID)
			}
			return nil, err
		}
	}
	finalVars := payload.VarsJSON
	if finalVars == "" {
		finalVars = entry.session.VarsJSON
	}
	if finalVars != entry.session.VarsJSON && spec != nil {
		if err := world.CheckVarsMutation(spec, entry.session.VarsJSON, finalVars); err != nil {
			if len(entry.turns) > len(live.turns) {
				delete(s.ephTurnToSess, saved.ID)
			}
			return nil, err
		}
	}
	finalWI := payload.WIStateJSON
	if finalWI == "" {
		finalWI = entry.wiStateJSON
	}
	beforeVars := entry.session.VarsJSON
	entry.session.VarsJSON = finalVars
	entry.wiStateJSON = finalWI
	entry.session.UpdatedAt = now
	entry.revision++
	if finalVars != beforeVars {
		source := payload.VarsSource
		if source == "" {
			source = "runtime"
		}
		reason := payload.VarsReason
		if reason == "" {
			reason = "turn commit"
		}
		appendEphemeralVariableEventLocked(entry, tx.SessionID, saved.ID, source, reason, beforeVars, finalVars)
	}
	st.tx.Status = "committed"
	st.tx.TurnID = saved.ID
	st.tx.UpdatedAt = now
	st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, Action: "commit", Allowed: true, CreatedAt: now})
	tx.Status = "committed"
	tx.TurnID = saved.ID
	tx.UpdatedAt = now
	*live = *entry
	return saved, nil
}

// MemoryBelongsToCard reports whether a persisted memory id exists for the card.
func (s *Store) MemoryBelongsToCard(ctx context.Context, cardID string, id int64) (bool, error) {
	if id <= 0 || cardID == "" || cardID == ScratchCardID {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM memories WHERE id=? AND card_id=? LIMIT 1`, id, cardID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
