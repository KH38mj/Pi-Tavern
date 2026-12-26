package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

// Only the trusted host constructs these values. They are not script messages,
// model tools, permission grants or projections for a particular audience.
type WorldAnchor struct {
	SessionID, Head, CandidateID              string
	TurnID, SelectionEpoch, Revision, Version int64
}

// WorldChange is the player-visible part of one selected event or settlement.
type WorldChange struct {
	Rule    string `json:"rule"`
	Subject string `json:"subject"`
	Minute  int64  `json:"minute"`
	Amount  int64  `json:"amount"`
}

type WorldView struct {
	Recent  []WorldChange
	Profile world.RuleProfile `json:"-"`
	WorldAnchor
	world.Projection
}
type WorldWrite struct {
	Base    WorldAnchor
	Actor   string
	Command world.Command
}
type WorldReceipt struct {
	EventID string
	Version int64
}
type worldReceiptRecord struct {
	WorldReceipt
	digest string
}
type worldRAM struct {
	events   []world.Event
	receipts map[string]worldReceiptRecord
}

const receiptSchema = `
CREATE TABLE IF NOT EXISTS world_receipt(
 operation_id TEXT PRIMARY KEY,session_id TEXT NOT NULL,digest TEXT NOT NULL,
 event_id TEXT NOT NULL UNIQUE,version INTEGER NOT NULL CHECK(version>0));
CREATE INDEX IF NOT EXISTS world_receipt_session ON world_receipt(session_id);
CREATE TRIGGER IF NOT EXISTS world_receipt_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM world_receipt WHERE session_id=OLD.id;
END;`

func (s *Store) installWorld() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(worldSchema + receiptSchema); err != nil {
		return err
	}
	return tx.Commit()
}
func worldID() string { var b [16]byte; rand.Read(b[:]); return "w_" + hex.EncodeToString(b[:]) }
func worldDigest(v any) string {
	b, _ := json.Marshal(v)
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

// Namespace host operation IDs by origin even across SQL and RAM. Forks get
// new internal IDs, never a usable receipt or a replayable host operation.
func NewWorldOperation(sid string) string { return worldDigest(sid) + ":" + worldID() }

type worldLedger struct {
	sid             string
	revision, epoch int64
	profile         world.RuleProfile
	path            []world.Selection
	events          []world.Event
}

func (l *worldLedger) addTurn(id int64, raw string, pages []MessagePage) error {
	var st struct {
		Swipes     []json.RawMessage
		SwipeIndex int
	}
	if raw != "" && json.Unmarshal([]byte(raw), &st) != nil {
		return world.ErrInvalidPath
	}
	if len(pages) != max(1, len(st.Swipes)) || st.SwipeIndex < 0 || st.SwipeIndex >= len(pages) {
		return world.ErrInvalidPath
	}
	sel := world.Selection{TurnID: id, CandidateID: pages[st.SwipeIndex].CandidateID}
	l.epoch = pages[0].SelectionEpoch
	for _, p := range pages {
		if p.SessionID != l.sid || p.TurnID != id || p.SelectionEpoch != l.epoch || l.epoch <= 0 || !validMessageID(p.CandidateID) {
			return world.ErrInvalidPath
		}
		sel.Candidates = append(sel.Candidates, p.CandidateID)
	}
	l.path = append(l.path, sel)
	return nil
}
func readWorldLedger(ctx context.Context, tx *sql.Tx, sid string, through int64) (*worldLedger, error) {
	spec, err := loadSessionWorldSpecTx(ctx, tx, sid)
	if err != nil {
		return nil, err
	}
	l := &worldLedger{sid: sid, profile: world.ProfileFromSpec(spec)}
	if err := tx.QueryRowContext(ctx, `SELECT state_revision FROM sessions WHERE id=?`, sid).Scan(&l.revision); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.id,CASE WHEN coalesce(c.slot,0)=0 THEN t.state_json ELSE '' END,coalesce(c.slot,-1),coalesce(c.candidate_id,''),coalesce(c.selection_epoch,0)
 FROM turns t LEFT JOIN message_candidates c ON t.id=c.turn_id AND t.session_id=c.session_id
 WHERE t.session_id=? AND t.role<>'system' AND (?=0 OR t.id<=?) ORDER BY t.id,c.slot`, sid, through, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tid int64
	var raw string
	var pages []MessagePage
	for rows.Next() {
		var id, epoch int64
		var slot int
		var cand, state string
		if err = rows.Scan(&id, &state, &slot, &cand, &epoch); err != nil {
			return nil, err
		}
		if tid != id {
			if tid != 0 {
				if err = l.addTurn(tid, raw, pages); err != nil {
					return nil, err
				}
			}
			tid, raw, pages = id, state, pages[:0]
		}
		if id <= 0 || slot != len(pages) {
			return nil, world.ErrInvalidPath
		}
		pages = append(pages, MessagePage{SessionID: sid, TurnID: id, CandidateID: cand, SelectionEpoch: epoch})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if tid != 0 {
		if err = l.addTurn(tid, raw, pages); err != nil {
			return nil, err
		}
	}
	l.events, err = loadWorldEvents(ctx, tx, sid, through)
	return l, err
}
func (e *ephemeralEntry) worldLedger(through int64, profile ...world.RuleProfile) (*worldLedger, error) {
	if e == nil {
		return nil, sql.ErrNoRows
	}
	prof := world.DefaultRuleProfile()
	if len(profile) > 0 {
		prof = profile[0]
	}
	l := &worldLedger{sid: e.session.ID, revision: e.revision, profile: prof}
	for _, t := range e.turns {
		if t.Role == "system" || through > 0 && t.ID > through {
			continue
		}
		if err := l.addTurn(t.ID, t.StateJSON, e.messages.pages[t.ID]); err != nil {
			return nil, err
		}
	}
	for _, ev := range e.world.events {
		if through == 0 || ev.Command.TurnID <= through {
			l.events = append(l.events, ev)
		}
	}
	return l, nil
}
func (l *worldLedger) anchor() (WorldAnchor, error) {
	head, err := world.ResolveHead(l.sid, l.path, l.events)
	if err != nil {
		return WorldAnchor{}, err
	}
	a := WorldAnchor{SessionID: l.sid, Head: head, SelectionEpoch: l.epoch, Revision: l.revision, Version: int64(len(l.events))}
	if len(l.path) > 0 {
		last := l.path[len(l.path)-1]
		a.TurnID, a.CandidateID = last.TurnID, last.CandidateID
	}
	return a, nil
}
func (l *worldLedger) view() (WorldView, error) {
	a, err := l.anchor()
	if err != nil {
		return WorldView{}, err
	}
	p, err := world.ReplayWithProfile(l.sid, a.Head, l.events, l.profile)
	if err != nil {
		return WorldView{}, err
	}
	// Replay already validated the selected chain. Walk only that branch,
	// including effective settlement times, never the journal's global tail.
	recent := make([]WorldChange, 0, 12)
	id := a.Head
	for i := len(l.events) - 1; i >= 0 && id != "" && len(recent) < 12; i-- {
		e := l.events[i]
		if e.ID != id {
			continue
		}
		if e.Command.Rule != world.RecordNote && e.Command.Rule != world.RecordProposal && e.Command.Rule != world.DecideProposal {
			recent = append(recent, WorldChange{e.Command.Rule, e.Command.Subject, e.Minute, e.Command.Amount})
		}
		for j := len(e.Effects) - 1; j >= 0 && len(recent) < 12; j-- {
			effect := e.Effects[j]
			recent = append(recent, WorldChange{Rule: effect.Kind, Subject: effect.Subject, Minute: effect.Minute})
		}
		id = e.Parent
	}
	return WorldView{WorldAnchor: a, Projection: p, Recent: recent, Profile: l.profile}, nil
}

// snapshotWorld detaches the selected immutable events and candidate IDs
// under one read lock/transaction. Both projections use this same snapshot.
func (s *Store) snapshotWorld(ctx context.Context, sid string) (*worldLedger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if IsEphemeralSession(sid) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		e := s.ephSessions[sid]
		if e == nil {
			return nil, sql.ErrNoRows
		}
		return e.worldLedger(0, world.ProfileFromSpec(e.worldSpec))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return readWorldLedger(ctx, tx, sid, 0)
}

func (s *Store) WorldView(ctx context.Context, sid string) (WorldView, error) {
	l, err := s.snapshotWorld(ctx, sid)
	if err != nil {
		return WorldView{}, err
	}
	return l.view()
}

// WorldKnowledge requires the trusted host's frozen path and presence. No
// other candidate's evidence may contribute, including on A -> B -> A.
func (s *Store) WorldKnowledge(ctx context.Context, base WorldAnchor, minute int64, present []string) (world.Knowledge, error) {
	l, err := s.snapshotWorld(ctx, base.SessionID)
	if err != nil {
		return world.Knowledge{}, err
	}
	a, err := l.anchor()
	if err != nil {
		return world.Knowledge{}, err
	}
	if a != base {
		return world.Knowledge{}, ErrTurnConflict
	}
	return world.ReplayKnowledge(a.SessionID, a.Head, l.events, minute, present)
}

// Validate the live identity before consulting an old receipt. A matching retry
// may observe a newer version, but not a retired candidate or a new selection.
func (l *worldLedger) prepare(w WorldWrite, prior worldReceiptRecord) (world.Event, worldReceiptRecord, error) {
	var empty world.Event
	var zero worldReceiptRecord
	a, err := l.anchor()
	if err != nil {
		return empty, zero, err
	}
	b, c := w.Base, w.Command
	if (c.Rule == world.RecordNote || c.Rule == world.RecordProposal || c.Rule == world.DecideProposal) && w.Actor != "desktop" {
		return empty, zero, world.ErrInvalidCommand
	}
	if a.TurnID == 0 || b.TurnID != a.TurnID || b.CandidateID != a.CandidateID || b.SelectionEpoch != a.SelectionEpoch || c.TurnID != a.TurnID || c.CandidateID != a.CandidateID {
		return empty, zero, ErrTurnConflict
	}
	digest := worldDigest(w)
	if prior.Version != 0 {
		if prior.digest != digest {
			return empty, zero, world.ErrDuplicateOperation
		}
		if prior.Version < 1 || prior.Version > a.Version {
			return empty, zero, ErrWorldJournalCorrupt
		}
		e := l.events[prior.Version-1]
		if e.ID != prior.EventID || e.Command != c || e.Parent != b.Head {
			return empty, zero, ErrWorldJournalCorrupt
		}
		if _, err = world.ReplayWithProfile(l.sid, a.Head, l.events, l.profile); err != nil {
			return empty, zero, err
		}
		return empty, prior, nil
	}
	if a != b {
		return empty, zero, ErrTurnConflict
	}
	e, err := world.PlanWithProfile(l.sid, a.Head, l.events, c, worldID(), time.Now().UnixMilli(), l.profile)
	if err != nil {
		return empty, zero, err
	}
	return e, worldReceiptRecord{WorldReceipt{e.ID, a.Version + 1}, digest}, nil
}

// ApplyWorld handles an already authorized, independent player action. It must
// never be called by a model tool or used to stage a change to a pending turn.
func (s *Store) ApplyWorld(ctx context.Context, w WorldWrite) (WorldReceipt, error) {
	return s.applyWorld(ctx, w, nil)
}

// ApplyWorldView materializes the selected projection under the same write lock
// as the receipt. A failed read after commit must never masquerade as a rejected
// command. An exact replay returns the live view without a second mutation.
func (s *Store) ApplyWorldView(ctx context.Context, w WorldWrite) (WorldView, error) {
	var v WorldView
	if _, err := s.applyWorld(ctx, w, &v); err != nil {
		return WorldView{}, err
	}
	return v, nil
}

func (l worldLedger) prepareAction(w WorldWrite, prior worldReceiptRecord, out *WorldView) (world.Event, worldReceiptRecord, error) {
	event, rec, err := l.prepare(w, prior)
	if err == nil && out != nil {
		if event.ID != "" {
			l.events = append(l.events, event)
			l.revision++
		}
		*out, err = l.view()
	}
	return event, rec, err
}

func (s *Store) applyWorld(ctx context.Context, w WorldWrite, out *WorldView) (WorldReceipt, error) {
	var zero WorldReceipt
	sid, op := w.Base.SessionID, w.Command.OperationID
	if !validMessageID(w.Actor) || !validWorldOperation(sid, op) {
		return zero, world.ErrInvalidCommand
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if IsEphemeralSession(sid) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		e := s.ephSessions[sid]
		if e == nil {
			return zero, sql.ErrNoRows
		}
		l, err := e.worldLedger(0, world.ProfileFromSpec(e.worldSpec))
		if err != nil {
			return zero, err
		}
		event, rec, err := l.prepareAction(w, e.world.receipts[op], out)
		if err != nil {
			return zero, err
		}
		if err = ctx.Err(); err != nil {
			return zero, err
		}
		if event.ID != "" {
			if e.world.receipts == nil {
				e.world.receipts = make(map[string]worldReceiptRecord)
			}
			e.world.events = append(e.world.events, event)
			e.world.receipts[op] = rec
			e.revision++
			e.session.UpdatedAt = event.RecordedAt
		}
		return rec.WorldReceipt, nil
	}
	tx, err := s.beginMemoryWrite(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	l, err := readWorldLedger(ctx, tx, sid, 0)
	if err != nil {
		return zero, err
	}
	var prior worldReceiptRecord
	err = tx.QueryRowContext(ctx, `SELECT event_id,version,digest FROM world_receipt WHERE session_id=? AND operation_id=?`, sid, op).Scan(&prior.EventID, &prior.Version, &prior.digest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}
	event, rec, err := l.prepareAction(w, prior, out)
	if err != nil {
		return zero, err
	}
	if event.ID == "" {
		return rec.WorldReceipt, nil
	}
	if err = appendWorldEvent(ctx, tx, event); err != nil {
		return zero, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET state_revision=state_revision+1,updated_at=? WHERE id=? AND state_revision=?`, event.RecordedAt, sid, l.revision)
	if err != nil {
		return zero, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return zero, ErrTurnConflict
	}
	if err = recordWorldReceipt(ctx, tx, sid, op, rec); err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	return rec.WorldReceipt, nil
}
