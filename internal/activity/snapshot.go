package activity

import (
	"fmt"
	"slices"
	"sort"
)

// RunStatus summarizes whether a run has commit evidence.
type RunStatus string

const (
	RunCommitted   RunStatus = "committed"
	RunUncommitted RunStatus = "uncommitted"
	RunNeedsReview RunStatus = "needs_review"
)

// UsageAmount aggregates reported counters for one usage class.
type UsageAmount struct {
	Requests     int   `json:"requests"`
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	CostMicros   int64 `json:"costMicros"`
}

// UsageTotals keeps classes separate. Unknown and explicit zero are counted as
// requests only, never as zero-cost exact usage.
type UsageTotals struct {
	Exact           UsageAmount `json:"exact"`
	Estimated       UsageAmount `json:"estimated"`
	ZeroRequests    int         `json:"zeroRequests"`
	UnknownRequests int         `json:"unknownRequests"`
}

// ExecutionView is the execution-axis projection for one tool call.
type ExecutionView struct {
	RunID         string    `json:"runId"`
	CallID        string    `json:"callId"`
	OperationID   string    `json:"operationId"`
	ArgsDigest    string    `json:"argsDigest"`
	Attempt       int       `json:"attempt,omitempty"`
	State         ExecState `json:"state"`
	ExternalOpIDs []string  `json:"externalOpIds,omitempty"`
	StartedAt     int64     `json:"startedAt"`
	EndedAt       int64     `json:"endedAt,omitempty"`
	LastSeq       int64     `json:"lastSeq"`
}

// StoryView is the story-axis projection for one operation.
type StoryView struct {
	SessionID       string     `json:"sessionId"`
	OperationID     string     `json:"operationId"`
	RunID           string     `json:"runId"`
	TurnID          int64      `json:"turnId"`
	CandidateID     string     `json:"candidateId"`
	GrantID         string     `json:"grantId,omitempty"`
	State           StoryState `json:"state"`
	StageSeq        int64      `json:"stageSeq"`
	CommitSeq       int64      `json:"commitSeq,omitempty"`
	RejectSeq       int64      `json:"rejectSeq,omitempty"`
	RevokeSeq       int64      `json:"revokeSeq,omitempty"`
	AuthInvalidated bool       `json:"authInvalidated,omitempty"`
	InvalidatedSeq  int64      `json:"invalidatedSeq,omitempty"`
	StartedAt       int64      `json:"startedAt"`
	EndedAt         int64      `json:"endedAt,omitempty"`
}

// ExternalOpView is the side-effect projection for one external intent.
type ExternalOpView struct {
	ExternalOpID string        `json:"externalOpId"`
	SessionID    string        `json:"sessionId"`
	RunID        string        `json:"runId"`
	OperationID  string        `json:"operationId"`
	CallID       string        `json:"callId"`
	ArgsDigest   string        `json:"argsDigest"`
	Attempt      int           `json:"attempt,omitempty"`
	State        ExternalState `json:"state"`
	DispatchSeq  int64         `json:"dispatchSeq"`
	SettledSeq   int64         `json:"settledSeq,omitempty"`
	StartedAt    int64         `json:"startedAt"`
	EndedAt      int64         `json:"endedAt,omitempty"`
}

// UsageAttemptView is one uniquely counted request attempt.
type UsageAttemptView struct {
	SessionID    string   `json:"sessionId"`
	RunID        string   `json:"runId"`
	Attempt      int      `json:"attempt"`
	Usage        Usage    `json:"usage"`
	CallIDs      []string `json:"callIds,omitempty"`
	OperationIDs []string `json:"operationIds"`
	FirstSeq     int64    `json:"firstSeq"`
}

// GrantView is an append-only revocation record.
type GrantView struct {
	SessionID string `json:"sessionId"`
	GrantID   string `json:"grantId"`
	RunID     string `json:"runId"`
	Seq       int64  `json:"seq"`
	RevokedAt int64  `json:"revokedAt"`
}

// RunView is the deterministic projection of one run across all three axes.
type RunView struct {
	SessionID     string             `json:"sessionId"`
	RunID         string             `json:"runId"`
	Status        RunStatus          `json:"status"`
	Committed     bool               `json:"committed"`
	NeedsReview   bool               `json:"needsReview"`
	Executions    []ExecutionView    `json:"executions"`
	Stories       []StoryView        `json:"stories"`
	ExternalOps   []ExternalOpView   `json:"externalOps"`
	UsageAttempts []UsageAttemptView `json:"usageAttempts"`
	Usage         UsageTotals        `json:"usage"`
}

// Snapshot is an immutable projection suitable for persistence or UI reads.
type Snapshot struct {
	Runs          []RunView   `json:"runs"`
	RevokedGrants []GrantView `json:"revokedGrants,omitempty"`
}

// Snapshot builds a deterministic deep copy of the reduced state.
func (r *Reducer) Snapshot() Snapshot {
	var out Snapshot
	runIDs := make([]string, 0, len(r.runs))
	for id := range r.runs {
		runIDs = append(runIDs, id)
	}
	sort.Strings(runIDs)
	for _, id := range runIDs {
		run := r.runs[id]
		view := RunView{SessionID: run.SessionID, RunID: run.RunID}
		for _, rec := range r.calls {
			if rec.RunID != run.RunID {
				continue
			}
			view.Executions = append(view.Executions, ExecutionView{
				RunID: rec.RunID, CallID: rec.CallID, OperationID: rec.OperationID,
				ArgsDigest: rec.ArgsDigest, Attempt: rec.Attempt, State: rec.State,
				ExternalOpIDs: slices.Clone(rec.ExternalOpIDs), StartedAt: rec.StartedAt,
				EndedAt: rec.EndedAt, LastSeq: rec.LastSeq,
			})
		}
		sort.Slice(view.Executions, func(i, j int) bool { return view.Executions[i].CallID < view.Executions[j].CallID })
		for _, rec := range r.stories {
			if rec.RunID != run.RunID {
				continue
			}
			view.Stories = append(view.Stories, StoryView{
				SessionID: rec.SessionID, OperationID: rec.OperationID, RunID: rec.RunID,
				TurnID: rec.TurnID, CandidateID: rec.CandidateID, GrantID: rec.GrantID,
				State: rec.State, StageSeq: rec.StageSeq, CommitSeq: rec.CommitSeq,
				RejectSeq: rec.RejectSeq, RevokeSeq: rec.RevokeSeq,
				AuthInvalidated: rec.AuthInvalidated, InvalidatedSeq: rec.InvalidatedSeq,
				StartedAt: rec.StartedAt, EndedAt: rec.EndedAt,
			})
		}
		sort.Slice(view.Stories, func(i, j int) bool { return view.Stories[i].OperationID < view.Stories[j].OperationID })
		for _, rec := range r.externals {
			if rec.RunID != run.RunID {
				continue
			}
			view.ExternalOps = append(view.ExternalOps, ExternalOpView{
				ExternalOpID: rec.ExternalOpID, SessionID: rec.SessionID, RunID: rec.RunID,
				OperationID: rec.OperationID, CallID: rec.CallID, ArgsDigest: rec.ArgsDigest,
				Attempt: rec.Attempt, State: rec.State, DispatchSeq: rec.DispatchSeq,
				SettledSeq: rec.SettledSeq, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt,
			})
		}
		sort.Slice(view.ExternalOps, func(i, j int) bool { return view.ExternalOps[i].ExternalOpID < view.ExternalOps[j].ExternalOpID })
		for _, rec := range r.usage {
			if rec.RunID != run.RunID || rec.SessionID != run.SessionID {
				continue
			}
			view.UsageAttempts = append(view.UsageAttempts, UsageAttemptView{
				SessionID: rec.SessionID, RunID: rec.RunID, Attempt: rec.Attempt,
				Usage: cloneUsage(rec.Usage), CallIDs: slices.Clone(rec.CallIDs),
				OperationIDs: slices.Clone(rec.OperationIDs), FirstSeq: rec.FirstSeq,
			})
			view.Usage.add(rec.Usage)
		}
		sort.Slice(view.UsageAttempts, func(i, j int) bool { return view.UsageAttempts[i].Attempt < view.UsageAttempts[j].Attempt })
		view.evaluate()
		out.Runs = append(out.Runs, view)
	}
	for _, rec := range r.grants {
		out.RevokedGrants = append(out.RevokedGrants, GrantView{
			SessionID: rec.SessionID, GrantID: rec.GrantID, RunID: rec.RunID,
			Seq: rec.Seq, RevokedAt: rec.RevokedAt,
		})
	}
	sort.Slice(out.RevokedGrants, func(i, j int) bool {
		a, b := out.RevokedGrants[i], out.RevokedGrants[j]
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		return a.GrantID < b.GrantID
	})
	return out
}

func (t *UsageTotals) add(u Usage) {
	switch u.Class {
	case UsageUnknown:
		t.UnknownRequests++
	case UsageZero:
		t.ZeroRequests++
	case UsageEstimated:
		t.Estimated.Requests++
		t.Estimated.add(u)
	case UsageExact:
		t.Exact.Requests++
		t.Exact.add(u)
	}
}

func (a *UsageAmount) add(u Usage) {
	if u.InputTokens != nil {
		a.InputTokens += *u.InputTokens
	}
	if u.OutputTokens != nil {
		a.OutputTokens += *u.OutputTokens
	}
	if u.CostMicros != nil {
		a.CostMicros += *u.CostMicros
	}
}

func (v *RunView) evaluate() {
	committed := false
	needsReview := false
	returned := false
	for _, story := range v.Stories {
		if story.State == StoryCommitted {
			committed = true
		}
		if story.State == StoryStaging {
			needsReview = true
		}
	}
	for _, ext := range v.ExternalOps {
		if ext.State == ExternalPending || ext.State == ExternalUnknown {
			needsReview = true
		}
	}
	for _, exec := range v.Executions {
		switch exec.State {
		case ExecAuthorized, ExecRunning:
			needsReview = true
		case ExecReturned:
			returned = true
		}
	}
	if returned && !committed {
		needsReview = true
	}
	v.Committed = committed
	v.NeedsReview = needsReview
	switch {
	case needsReview:
		v.Status = RunNeedsReview
	case committed:
		v.Status = RunCommitted
	default:
		v.Status = RunUncommitted
	}
}

// AbandonRun appends recovery events for a forced exit: pending external side
// effects become unknown, open executions become cancelled/aborted and staging
// stories are revoked. It never re-dispatches external intents and is
// idempotent once the run has no open items.
func (r *Reducer) AbandonRun(sessionID, runID string, at int64) error {
	if at <= 0 {
		return fmt.Errorf("%w: abandon time is required", ErrInvalidShape)
	}
	run, ok := r.runs[runID]
	if !ok || run.SessionID != sessionID {
		return fmt.Errorf("%w: unknown run", ErrIdentityMismatch)
	}
	seq := run.LastSeq
	next := func() int64 { seq++; return seq }

	var externalIDs []string
	for id, rec := range r.externals {
		if rec.RunID == runID && rec.State == ExternalPending {
			externalIDs = append(externalIDs, id)
		}
	}
	sort.Strings(externalIDs)
	for _, id := range externalIDs {
		rec := r.externals[id]
		ev := Event{
			SessionID: rec.SessionID, RunID: rec.RunID, Seq: next(),
			OperationID: rec.OperationID, Attempt: rec.Attempt, CallID: rec.CallID,
			SourceKind: rec.SourceKind, SourceVersion: rec.SourceVersion,
			PermissionClass: PermissionExternal, Action: ActionExternalUnknown,
			ResultClass: ResultUnknown, ArgsDigest: rec.ArgsDigest,
			ExternalOpID: rec.ExternalOpID, RelatedSeqs: []int64{rec.DispatchSeq},
			StartedAt: at, EndedAt: at,
		}
		if _, err := r.Apply(ev); err != nil {
			return err
		}
	}

	var callIDs []string
	for key, rec := range r.calls {
		if key.RunID == runID && (rec.State == ExecAuthorized || rec.State == ExecRunning) {
			callIDs = append(callIDs, rec.CallID)
		}
	}
	sort.Strings(callIDs)
	for _, id := range callIDs {
		rec := r.calls[callKey{runID, id}]
		ev := Event{
			SessionID: sessionID, RunID: runID, Seq: next(),
			OperationID: rec.OperationID, Attempt: rec.Attempt, CallID: rec.CallID,
			SourceKind: rec.SourceKind, SourceVersion: rec.SourceVersion,
			PermissionClass: rec.PermissionClass, Action: ActionCancel,
			ResultClass: ResultAborted, ArgsDigest: rec.ArgsDigest,
			RelatedSeqs: []int64{rec.LastSeq}, StartedAt: at, EndedAt: at,
		}
		if _, err := r.Apply(ev); err != nil {
			return err
		}
	}

	var storyOps []string
	for key, rec := range r.stories {
		if key.SessionID == sessionID && rec.RunID == runID && rec.State == StoryStaging {
			storyOps = append(storyOps, rec.OperationID)
		}
	}
	sort.Strings(storyOps)
	for _, op := range storyOps {
		rec := r.stories[opKey{sessionID, op}]
		ev := Event{
			SessionID: sessionID, RunID: runID, Seq: next(), OperationID: op,
			TurnID: rec.TurnID, CandidateID: rec.CandidateID, GrantID: rec.GrantID,
			SourceKind: rec.SourceKind, SourceVersion: rec.SourceVersion,
			PermissionClass: rec.PermissionClass, Action: ActionRevoke,
			ResultClass: ResultRevoked, RelatedSeqs: []int64{rec.StageSeq},
			StartedAt: at, EndedAt: at,
		}
		if _, err := r.Apply(ev); err != nil {
			return err
		}
	}
	return nil
}
