package webui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

type worldKnowledgeRequest struct {
	Action       string   `json:"action"`
	SessionID    string   `json:"sessionId"`
	Present      []string `json:"present"`
	Exclusive    []string `json:"exclusive"`
	FactID       string   `json:"factId"`
	TargetFactID string   `json:"targetFactId"`
	ProposalID   string   `json:"proposalId"`
	Subject      string   `json:"subject"`
	Predicate    string   `json:"predicate"`
	Value        string   `json:"value"`
	Kind         string   `json:"kind"`
	BaseRevision int64    `json:"baseRevision"`
	Speaker      string   `json:"speaker"`
	Text         string   `json:"text"`
	Listeners    []string `json:"listeners"`
	Decision     string   `json:"decision"`
	Scope        string   `json:"scope"`
}

func parseWorldKnowledge(raw []byte) (worldKnowledgeRequest, bool) {
	var q worldKnowledgeRequest
	if !utf8.Valid(raw) {
		return q, false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || strings.TrimSpace(q.SessionID) == "" {
		return q, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return q, false
	}
	// Reject duplicate keys in the top-level JSON object.
	rawMap := make(map[string]struct{})
	tokDec := json.NewDecoder(strings.NewReader(string(raw)))
	if tok, err := tokDec.Token(); err != nil || tok != json.Delim('{') {
		return q, false
	}
	for tokDec.More() {
		k, err := tokDec.Token()
		ks, ok := k.(string)
		if err != nil || !ok {
			return q, false
		}
		if _, dup := rawMap[ks]; dup {
			return q, false
		}
		rawMap[ks] = struct{}{}
		var skip json.RawMessage
		if err := tokDec.Decode(&skip); err != nil {
			return q, false
		}
	}
	switch q.Action {
	case "inspect":
		return q, true
	case "recordFact", "record_fact", "recordSpeech", "record_speech",
		"lock", "unlock", "revise", "propose", "decide":
		// Write actions must carry the scope token; a missing one is a shape error.
		return q, strings.TrimSpace(q.Scope) != ""
	}
	return q, false
}

func audienceFromPresent(present []string) world.Audience {
	if len(present) == 0 {
		return world.Audience{Public: true}
	}
	return world.Audience{Readers: append([]string(nil), present...)}
}

func knowledgeResponse(v store.WorldView, detail world.KnowledgeDetail, viewID, scope string) map[string]any {
	type factOut struct {
		FactID    string `json:"factId"`
		Subject   string `json:"subject"`
		Predicate string `json:"predicate"`
		Value     string `json:"value"`
		Locked    bool   `json:"locked"`
		Revision  int64  `json:"revision"`
	}
	type speechOut struct {
		Speaker string `json:"speaker"`
		Text    string `json:"text"`
		Minute  int64  `json:"minute"`
	}
	type conflictOut struct {
		Left  string `json:"left"`
		Right string `json:"right"`
		From  int64  `json:"from"`
		To    *int64 `json:"to"`
	}
	type proposalOut struct {
		ProposalID   string `json:"proposalId"`
		TargetFactID string `json:"targetFactId"`
		Value        string `json:"value"`
		BaseRevision int64  `json:"baseRevision"`
		Status       string `json:"status"`
		Evidence     string `json:"evidence"`
	}
	facts := make([]factOut, 0, len(detail.Facts))
	for _, f := range detail.Facts {
		facts = append(facts, factOut{
			FactID: f.FactID, Subject: f.Subject, Predicate: f.Predicate,
			Value: f.Value, Locked: f.Locked, Revision: f.Revision,
		})
	}
	speech := make([]speechOut, 0, len(detail.Speech))
	for _, s := range detail.Speech {
		speech = append(speech, speechOut{Speaker: s.Speaker, Text: s.Text, Minute: s.Minute})
	}
	conflicts := make([]conflictOut, 0, len(detail.Conflicts))
	for _, c := range detail.Conflicts {
		conflicts = append(conflicts, conflictOut{Left: c.Left, Right: c.Right, From: c.From, To: c.To})
	}
	proposals := make([]proposalOut, 0, len(detail.Proposals))
	for _, p := range detail.Proposals {
		proposals = append(proposals, proposalOut{
			ProposalID: p.ProposalID, TargetFactID: p.TargetFactID,
			Value: p.Value, BaseRevision: p.BaseRevision,
			Status: p.Status, Evidence: p.Evidence,
		})
	}
	return map[string]any{
		"sessionId": v.SessionID,
		"scope":     scope,
		"viewId":    viewID,
		"minute":    v.Minute,
		"version":   v.Version,
		"facts":     facts,
		"speech":    speech,
		"conflicts": conflicts,
		"proposals": proposals,
	}
}

type worldKnowledgeChannel struct {
	mu     sync.Mutex
	anchor store.WorldAnchor
	scope  string
}

func (c *worldKnowledgeChannel) serve(w http.ResponseWriter, r *http.Request, db *store.Store, op *DesktopOperator) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, kind string) { writeJSON(w, code, map[string]string{"error": kind}) }
	if !op.Allows(r) {
		fail(403, "denied")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
	q, ok := parseWorldKnowledge(raw)
	if err != nil || !ok {
		fail(400, "invalid_shape")
		return
	}
	c.mu.Lock()
	code, out, errKind := c.run(r, db, q)
	c.mu.Unlock()
	if code != 200 {
		fail(code, errKind)
		return
	}
	writeJSON(w, 200, out)
}

func knowledgeViewID(v store.WorldView, present []string) (string, error) {
	head := v.Head
	if head == "" {
		head = "genesis"
	}
	return world.ViewID(v.SessionID, head, v.CandidateID, v.SelectionEpoch, v.Version, present)
}

func (c *worldKnowledgeChannel) run(r *http.Request, db *store.Store, q worldKnowledgeRequest) (int, map[string]any, string) {
	ctx := r.Context()
	v, err := db.WorldView(ctx, q.SessionID)
	if err != nil || v.TurnID == 0 {
		return 409, nil, "stale_target"
	}
	viewID, err := knowledgeViewID(v, q.Present)
	if err != nil {
		return 400, nil, "invalid_shape"
	}

	if q.Action != "inspect" {
		// Writes must echo the scope token issued for the current world anchor.
		if c.anchor.SessionID != q.SessionID || q.Scope != c.scope || c.anchor != v.WorldAnchor {
			return 409, nil, "stale_target"
		}
		opID := store.NewWorldOperation(q.SessionID)
		aud := audienceFromPresent(q.Present)
		if !aud.Valid() {
			return 400, nil, "invalid_shape"
		}
		switch q.Action {
		case "recordFact", "record_fact":
			kind := q.Kind
			if kind == "" {
				kind = "initial"
			}
			_, err = db.RecordWorldFact(ctx, v.WorldAnchor, opID, "desktop", store.FactRecordRequest{
				Kind:         kind,
				FactID:       q.FactID,
				Subject:      q.Subject,
				Predicate:    q.Predicate,
				Value:        q.Value,
				BaseRevision: q.BaseRevision,
				Scope:        aud,
			})
		case "revise":
			kind := q.Kind
			if kind == "" {
				kind = "correct"
			}
			factID := q.FactID
			if factID == "" {
				factID = q.TargetFactID
			}
			_, err = db.RecordWorldFact(ctx, v.WorldAnchor, opID, "desktop", store.FactRecordRequest{
				Kind:         kind,
				FactID:       factID,
				Value:        q.Value,
				BaseRevision: q.BaseRevision,
				Scope:        aud,
			})
		case "recordSpeech", "record_speech":
			listeners := q.Listeners
			if len(listeners) == 0 && len(q.Present) > 0 {
				for _, p := range q.Present {
					if p != q.Speaker {
						listeners = append(listeners, p)
					}
				}
			}
			_, err = db.RecordWorldSpeech(ctx, v.WorldAnchor, opID, "desktop", store.SpeechRecordRequest{
				Speaker:   q.Speaker,
				Text:      q.Text,
				Listeners: listeners,
				Scope:     aud,
			})
		case "lock", "unlock":
			factID := q.FactID
			if factID == "" {
				factID = q.TargetFactID
			}
			_, err = db.SetWorldFactLock(ctx, v.WorldAnchor, opID, "desktop", factID, q.BaseRevision, q.Action == "lock", aud)
		case "propose":
			target := q.TargetFactID
			if target == "" {
				target = q.FactID
			}
			propID := q.ProposalID
			if propID == "" {
				var tokErr error
				propID, tokErr = newPageLeaseID('p')
				if tokErr != nil {
					return 500, nil, "internal_error"
				}
			}
			_, err = db.ProposeFactChange(ctx, v.WorldAnchor, opID, "desktop", store.FactProposalRequest{
				ProposalID:   propID,
				TargetFactID: target,
				BaseRevision: q.BaseRevision,
				Value:        q.Value,
				Scope:        aud,
			})
		case "decide":
			target := q.TargetFactID
			if target == "" {
				target = q.FactID
			}
			_, err = db.DecideFactProposal(ctx, v.WorldAnchor, opID, "desktop", q.ProposalID, target, q.BaseRevision, q.Decision)
		}
		if err != nil {
			switch {
			case errors.Is(err, store.ErrTurnConflict):
				return 409, nil, "stale_target"
			case errors.Is(err, world.ErrDuplicateOperation):
				return 409, nil, "operation_conflict"
			case errors.Is(err, world.ErrProposalTerminal), errors.Is(err, world.ErrProposalConflict),
				errors.Is(err, world.ErrFactLocked), errors.Is(err, world.ErrFactLockState),
				errors.Is(err, world.ErrFactRevisionOrder):
				return 409, nil, "revision_conflict"
			default:
				return 400, nil, "invalid_shape"
			}
		}
		v, err = db.WorldView(ctx, q.SessionID)
		if err != nil || v.TurnID == 0 {
			return 409, nil, "stale_target"
		}
		viewID, err = knowledgeViewID(v, q.Present)
		if err != nil {
			return 400, nil, "invalid_shape"
		}
	}

	detail, err := db.WorldKnowledgeDetail(ctx, v.WorldAnchor, v.Minute, q.Exclusive, q.Present)
	if err != nil {
		if errors.Is(err, store.ErrTurnConflict) {
			return 409, nil, "stale_target"
		}
		return 400, nil, "invalid_shape"
	}
	token := c.scope
	if token == "" || c.anchor != v.WorldAnchor {
		tok, tokErr := newPageLeaseID('k')
		if tokErr != nil {
			return 500, nil, "internal_error"
		}
		token = tok
		c.anchor = v.WorldAnchor
		c.scope = token
	}
	return 200, knowledgeResponse(v, detail, viewID, token), ""
}
