package activity

import (
	"fmt"
	"slices"
)

// ApplyResult reports whether the applied event was a cursor duplicate or a
// semantic no-op for an already recorded key.
type ApplyResult struct {
	RunID     string
	Seq       int64
	Duplicate bool
	NoOp      bool
}

type opKey struct {
	SessionID   string
	OperationID string
}

type callKey struct {
	RunID  string
	CallID string
}

type grantKey struct {
	SessionID string
	GrantID   string
}

type usageKey struct {
	SessionID string
	RunID     string
	Attempt   int
}

type intentKey struct {
	SessionID  string
	Action     Action
	ArgsDigest string
}

type runState struct {
	SessionID string
	RunID     string
	LastSeq   int64
	TurnID    int64
	Candidate string
}

type execRecord struct {
	RunID           string
	CallID          string
	OperationID     string
	ArgsDigest      string
	Attempt         int
	State           ExecState
	ExternalOpIDs   []string
	StartedAt       int64
	EndedAt         int64
	LastSeq         int64
	SourceKind      SourceKind
	SourceVersion   string
	PermissionClass PermissionClass
}

type storyRecord struct {
	SessionID       string
	OperationID     string
	RunID           string
	TurnID          int64
	CandidateID     string
	GrantID         string
	State           StoryState
	StageSeq        int64
	CommitSeq       int64
	RejectSeq       int64
	RevokeSeq       int64
	AuthInvalidated bool
	InvalidatedSeq  int64
	StartedAt       int64
	EndedAt         int64
	SourceKind      SourceKind
	SourceVersion   string
	PermissionClass PermissionClass
}

type externalRecord struct {
	ExternalOpID    string
	SessionID       string
	RunID           string
	OperationID     string
	CallID          string
	ArgsDigest      string
	Attempt         int
	State           ExternalState
	DispatchSeq     int64
	SettledSeq      int64
	StartedAt       int64
	EndedAt         int64
	SourceKind      SourceKind
	SourceVersion   string
	PermissionClass PermissionClass
}

type usageRecord struct {
	SessionID    string
	RunID        string
	Attempt      int
	Usage        Usage
	CallIDs      []string
	OperationIDs []string
	FirstSeq     int64
}

type grantRecord struct {
	SessionID string
	GrantID   string
	RunID     string
	Seq       int64
	RevokedAt int64
}

// Reducer is a pure, append-only state reducer over trusted host events. It
// performs no I/O and retains no raw event text beyond validated records.
type Reducer struct {
	runs            map[string]*runState
	events          map[string]map[int64]Event
	operations      map[opKey]string
	calls           map[callKey]*execRecord
	stories         map[opKey]*storyRecord
	externals       map[string]*externalRecord
	externalIntents map[intentKey]string
	grants          map[grantKey]*grantRecord
	usage           map[usageKey]*usageRecord
}

// NewReducer returns an empty activity reducer.
func NewReducer() *Reducer {
	return &Reducer{
		runs:            map[string]*runState{},
		events:          map[string]map[int64]Event{},
		operations:      map[opKey]string{},
		calls:           map[callKey]*execRecord{},
		stories:         map[opKey]*storyRecord{},
		externals:       map[string]*externalRecord{},
		externalIntents: map[intentKey]string{},
		grants:          map[grantKey]*grantRecord{},
		usage:           map[usageKey]*usageRecord{},
	}
}

// Apply validates and applies one event. Repeated delivery of an identical
// event at an already recorded cursor is idempotent; different content at the
// same cursor, a cursor gap, identity changes and conflicting call/usage keys
// are rejected without mutating state.
func (r *Reducer) Apply(ev Event) (ApplyResult, error) {
	if err := ev.Validate(); err != nil {
		return ApplyResult{}, err
	}
	if session, ok := r.runSession(ev.RunID); ok && session != ev.SessionID {
		return ApplyResult{}, fmt.Errorf("%w: run belongs to another session", ErrIdentityMismatch)
	}
	if run, ok := r.runs[ev.RunID]; ok {
		last := run.LastSeq
		if ev.Seq <= last {
			prev, found := r.events[ev.RunID][ev.Seq]
			if !found {
				return ApplyResult{}, fmt.Errorf("%w: cursor missing from stored log", ErrCursorGap)
			}
			if eventEqual(prev, ev) {
				return ApplyResult{RunID: ev.RunID, Seq: ev.Seq, Duplicate: true}, nil
			}
			return ApplyResult{}, fmt.Errorf("%w: seq %d already has different content", ErrDuplicateConflict, ev.Seq)
		}
		if ev.Seq != last+1 {
			return ApplyResult{}, fmt.Errorf("%w: expected seq %d", ErrCursorGap, last+1)
		}
	} else if ev.Seq != 1 {
		return ApplyResult{}, fmt.Errorf("%w: new run must start at seq 1", ErrCursorGap)
	}
	refs := r.events[ev.RunID]
	for _, ref := range ev.RelatedSeqs {
		if _, ok := refs[ref]; !ok {
			return ApplyResult{}, fmt.Errorf("%w: related seq is not present in this run", ErrInvalidShape)
		}
	}
	if owner, ok := r.operations[opKey{ev.SessionID, ev.OperationID}]; ok && owner != ev.RunID {
		return ApplyResult{}, fmt.Errorf("%w: operation belongs to another run", ErrIdentityMismatch)
	}
	if run, ok := r.runs[ev.RunID]; ok {
		if run.TurnID != 0 && ev.TurnID != 0 && run.TurnID != ev.TurnID {
			return ApplyResult{}, fmt.Errorf("%w: run turn identity changed", ErrIdentityMismatch)
		}
		if run.Candidate != "" && ev.CandidateID != "" && run.Candidate != ev.CandidateID {
			return ApplyResult{}, fmt.Errorf("%w: run candidate identity changed", ErrIdentityMismatch)
		}
	}

	res := ApplyResult{RunID: ev.RunID, Seq: ev.Seq}
	var noOp bool
	var err error
	switch ev.Action {
	case ActionAuthorize, ActionStart, ActionReturn, ActionFail, ActionCancel, ActionDeny:
		err = r.applyExecution(ev)
	case ActionExternalDispatch, ActionExternalConfirm, ActionExternalUnknown:
		err = r.applyExternal(ev)
	case ActionStage, ActionCommit, ActionReject, ActionRevoke:
		err = r.applyStory(ev)
	case ActionGrantRevoke:
		noOp, err = r.applyGrantRevoke(ev)
	case ActionUsageRecord:
		noOp, err = r.applyUsage(ev)
	default:
		err = fmt.Errorf("%w: unknown action", ErrInvalidShape)
	}
	if err != nil {
		return ApplyResult{}, err
	}

	r.bindRun(ev)
	r.bindOperation(ev)
	r.recordEvent(ev)
	res.NoOp = noOp
	return res, nil
}

func (r *Reducer) runSession(runID string) (string, bool) {
	run, ok := r.runs[runID]
	if !ok {
		return "", false
	}
	return run.SessionID, true
}

func (r *Reducer) bindRun(ev Event) {
	run, ok := r.runs[ev.RunID]
	if !ok {
		run = &runState{SessionID: ev.SessionID, RunID: ev.RunID}
		r.runs[ev.RunID] = run
	}
	if run.TurnID == 0 && ev.TurnID != 0 {
		run.TurnID = ev.TurnID
	}
	if run.Candidate == "" && ev.CandidateID != "" {
		run.Candidate = ev.CandidateID
	}
}

func (r *Reducer) bindOperation(ev Event) {
	key := opKey{ev.SessionID, ev.OperationID}
	if _, ok := r.operations[key]; !ok {
		r.operations[key] = ev.RunID
	}
}

func (r *Reducer) recordEvent(ev Event) {
	if r.events[ev.RunID] == nil {
		r.events[ev.RunID] = map[int64]Event{}
	}
	copied := cloneEvent(ev)
	r.events[ev.RunID][ev.Seq] = copied
	r.runs[ev.RunID].LastSeq = ev.Seq
}

func cloneEvent(ev Event) Event {
	if ev.Usage != nil {
		u := cloneUsage(*ev.Usage)
		ev.Usage = &u
	}
	ev.RelatedSeqs = slices.Clone(ev.RelatedSeqs)
	return ev
}

func cloneUsage(u Usage) Usage {
	out := Usage{Class: u.Class}
	out.InputTokens = cloneInt64(u.InputTokens)
	out.OutputTokens = cloneInt64(u.OutputTokens)
	out.CostMicros = cloneInt64(u.CostMicros)
	return out
}

func cloneInt64(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func int64Equal(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func usageEqual(a, b Usage) bool {
	return a.Class == b.Class &&
		int64Equal(a.InputTokens, b.InputTokens) &&
		int64Equal(a.OutputTokens, b.OutputTokens) &&
		int64Equal(a.CostMicros, b.CostMicros)
}

func eventEqual(a, b Event) bool {
	if a.SessionID != b.SessionID || a.RunID != b.RunID || a.Seq != b.Seq ||
		a.OperationID != b.OperationID || a.Attempt != b.Attempt ||
		a.CallID != b.CallID || a.TurnID != b.TurnID ||
		a.CandidateID != b.CandidateID || a.GrantID != b.GrantID ||
		a.SourceKind != b.SourceKind || a.SourceVersion != b.SourceVersion ||
		a.PermissionClass != b.PermissionClass || a.Action != b.Action ||
		a.ResultClass != b.ResultClass || a.ArgsDigest != b.ArgsDigest ||
		a.ExternalOpID != b.ExternalOpID || a.StartedAt != b.StartedAt ||
		a.EndedAt != b.EndedAt {
		return false
	}
	if !slices.Equal(a.RelatedSeqs, b.RelatedSeqs) {
		return false
	}
	if a.Usage == nil || b.Usage == nil {
		return a.Usage == nil && b.Usage == nil
	}
	return usageEqual(*a.Usage, *b.Usage)
}
