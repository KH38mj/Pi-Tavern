package activity

import (
	"fmt"
	"slices"
)

// ExecState is the tool execution state on the execution axis.
type ExecState string

const (
	ExecAuthorized ExecState = "authorized"
	ExecRunning    ExecState = "running"
	ExecReturned   ExecState = "returned"
	ExecFailed     ExecState = "failed"
	ExecCancelled  ExecState = "cancelled"
	ExecDenied     ExecState = "denied"
)

// StoryState is the host transaction state on the story axis.
type StoryState string

const (
	StoryStaging   StoryState = "staging"
	StoryCommitted StoryState = "committed"
	StoryRejected  StoryState = "rejected"
	StoryRevoked   StoryState = "revoked"
)

// ExternalState tracks side effects outside the local transaction boundary.
type ExternalState string

const (
	ExternalPending   ExternalState = "pending"
	ExternalConfirmed ExternalState = "confirmed"
	ExternalUnknown   ExternalState = "unknown"
)

func (r *Reducer) applyExecution(ev Event) error {
	key := callKey{ev.RunID, ev.CallID}
	rec, ok := r.calls[key]
	if !ok {
		if ev.Action != ActionAuthorize && ev.Action != ActionDeny {
			return fmt.Errorf("%w: execution must be authorized before %s", ErrInvalidTransition, ev.Action)
		}
		rec = &execRecord{
			RunID:           ev.RunID,
			CallID:          ev.CallID,
			OperationID:     ev.OperationID,
			ArgsDigest:      ev.ArgsDigest,
			Attempt:         ev.Attempt,
			StartedAt:       ev.StartedAt,
			SourceKind:      ev.SourceKind,
			SourceVersion:   ev.SourceVersion,
			PermissionClass: ev.PermissionClass,
		}
		if ev.Action == ActionAuthorize {
			rec.State = ExecAuthorized
		} else {
			rec.State = ExecDenied
			rec.EndedAt = ev.EndedAt
		}
		rec.LastSeq = ev.Seq
		r.calls[key] = rec
		return nil
	}
	if rec.OperationID != ev.OperationID ||
		(ev.ArgsDigest != "" && rec.ArgsDigest != ev.ArgsDigest) ||
		(ev.Attempt != 0 && rec.Attempt != 0 && rec.Attempt != ev.Attempt) {
		return fmt.Errorf("%w: call identity or arguments differ", ErrCallConflict)
	}
	switch ev.Action {
	case ActionAuthorize:
		return fmt.Errorf("%w: call already authorized", ErrInvalidTransition)
	case ActionDeny:
		if rec.State != ExecAuthorized {
			return fmt.Errorf("%w: deny requires authorized state", ErrInvalidTransition)
		}
		rec.State = ExecDenied
		rec.EndedAt = ev.EndedAt
	case ActionStart:
		if rec.State != ExecAuthorized {
			return fmt.Errorf("%w: start requires authorized state", ErrInvalidTransition)
		}
		rec.State = ExecRunning
	case ActionReturn:
		if rec.State != ExecRunning {
			return fmt.Errorf("%w: return requires running state", ErrInvalidTransition)
		}
		rec.State = ExecReturned
		rec.EndedAt = ev.EndedAt
	case ActionFail:
		if rec.State != ExecRunning {
			return fmt.Errorf("%w: fail requires running state", ErrInvalidTransition)
		}
		rec.State = ExecFailed
		rec.EndedAt = ev.EndedAt
	case ActionCancel:
		if rec.State != ExecAuthorized && rec.State != ExecRunning {
			return fmt.Errorf("%w: cancel requires authorized or running state", ErrInvalidTransition)
		}
		rec.State = ExecCancelled
		rec.EndedAt = ev.EndedAt
	default:
		return fmt.Errorf("%w: unexpected execution action", ErrInvalidTransition)
	}
	if rec.Attempt == 0 && ev.Attempt != 0 {
		rec.Attempt = ev.Attempt
	}
	rec.LastSeq = ev.Seq
	return nil
}

func (r *Reducer) applyExternal(ev Event) error {
	if ev.Action == ActionExternalDispatch {
		call, ok := r.calls[callKey{ev.RunID, ev.CallID}]
		if !ok || call.OperationID != ev.OperationID || call.ArgsDigest != ev.ArgsDigest {
			return fmt.Errorf("%w: external dispatch needs matching execution intent", ErrInvalidTransition)
		}
		if call.State != ExecAuthorized && call.State != ExecRunning {
			return fmt.Errorf("%w: execution is already terminal", ErrInvalidTransition)
		}
		if existing, found := r.externals[ev.ExternalOpID]; found {
			return fmt.Errorf("%w: external op is %s", ErrExternalReplay, existing.State)
		}
		intent := intentKey{ev.SessionID, ev.Action, ev.ArgsDigest}
		if prior, found := r.externalIntents[intent]; found {
			return fmt.Errorf("%w: intent already owned by %s", ErrExternalReplay, r.externals[prior].State)
		}
		rec := &externalRecord{
			ExternalOpID:    ev.ExternalOpID,
			SessionID:       ev.SessionID,
			RunID:           ev.RunID,
			OperationID:     ev.OperationID,
			CallID:          ev.CallID,
			ArgsDigest:      ev.ArgsDigest,
			Attempt:         ev.Attempt,
			State:           ExternalPending,
			DispatchSeq:     ev.Seq,
			StartedAt:       ev.StartedAt,
			SourceKind:      ev.SourceKind,
			SourceVersion:   ev.SourceVersion,
			PermissionClass: ev.PermissionClass,
		}
		r.externals[rec.ExternalOpID] = rec
		r.externalIntents[intent] = rec.ExternalOpID
		if !slices.Contains(call.ExternalOpIDs, rec.ExternalOpID) {
			call.ExternalOpIDs = append(call.ExternalOpIDs, rec.ExternalOpID)
			slices.Sort(call.ExternalOpIDs)
		}
		return nil
	}
	rec, ok := r.externals[ev.ExternalOpID]
	if !ok {
		return fmt.Errorf("%w: external receipt has no recorded intent", ErrInvalidTransition)
	}
	if rec.SessionID != ev.SessionID || rec.RunID != ev.RunID || rec.OperationID != ev.OperationID ||
		rec.CallID != ev.CallID || rec.ArgsDigest != ev.ArgsDigest ||
		(rec.Attempt != 0 && ev.Attempt != 0 && rec.Attempt != ev.Attempt) {
		return fmt.Errorf("%w: external receipt identity changed", ErrIdentityMismatch)
	}
	if rec.State != ExternalPending {
		return fmt.Errorf("%w: external op is already %s", ErrInvalidTransition, rec.State)
	}
	if ev.Action == ActionExternalConfirm {
		rec.State = ExternalConfirmed
	} else {
		rec.State = ExternalUnknown
	}
	rec.SettledSeq = ev.Seq
	rec.EndedAt = ev.EndedAt
	return nil
}

func (r *Reducer) applyStory(ev Event) error {
	key := opKey{ev.SessionID, ev.OperationID}
	rec, ok := r.stories[key]
	if ev.Action == ActionStage {
		if ok {
			return fmt.Errorf("%w: operation already staged", ErrInvalidTransition)
		}
		rec = &storyRecord{
			SessionID:       ev.SessionID,
			OperationID:     ev.OperationID,
			RunID:           ev.RunID,
			TurnID:          ev.TurnID,
			CandidateID:     ev.CandidateID,
			GrantID:         ev.GrantID,
			State:           StoryStaging,
			StageSeq:        ev.Seq,
			StartedAt:       ev.StartedAt,
			EndedAt:         ev.EndedAt,
			SourceKind:      ev.SourceKind,
			SourceVersion:   ev.SourceVersion,
			PermissionClass: ev.PermissionClass,
		}
		r.stories[key] = rec
		return nil
	}
	if !ok {
		return fmt.Errorf("%w: story action has no staged operation", ErrInvalidTransition)
	}
	if rec.RunID != ev.RunID {
		return fmt.Errorf("%w: story target changed", ErrIdentityMismatch)
	}
	if rec.TurnID != 0 && ev.TurnID != 0 && rec.TurnID != ev.TurnID {
		return fmt.Errorf("%w: story target changed", ErrIdentityMismatch)
	}
	if rec.CandidateID != "" && ev.CandidateID != "" && rec.CandidateID != ev.CandidateID {
		return fmt.Errorf("%w: story target changed", ErrIdentityMismatch)
	}
	grantID := rec.GrantID
	if ev.GrantID != "" {
		if rec.GrantID != "" && rec.GrantID != ev.GrantID {
			return fmt.Errorf("%w: story grant changed", ErrIdentityMismatch)
		}
		grantID = ev.GrantID
	}
	switch ev.Action {
	case ActionCommit:
		if rec.State != StoryStaging {
			return fmt.Errorf("%w: commit requires staging state", ErrInvalidTransition)
		}
		if rec.AuthInvalidated || r.grantRevoked(rec.SessionID, grantID) {
			return fmt.Errorf("%w: commit cannot follow revocation", ErrRevoked)
		}
		rec.GrantID = grantID
		rec.State = StoryCommitted
		rec.CommitSeq = ev.Seq
		rec.EndedAt = ev.EndedAt
	case ActionReject:
		if rec.State != StoryStaging {
			return fmt.Errorf("%w: reject requires staging state", ErrInvalidTransition)
		}
		rec.State = StoryRejected
		rec.RejectSeq = ev.Seq
		rec.EndedAt = ev.EndedAt
	case ActionRevoke:
		switch rec.State {
		case StoryStaging:
			rec.State = StoryRevoked
			rec.RevokeSeq = ev.Seq
			rec.EndedAt = ev.EndedAt
		case StoryCommitted:
			if rec.AuthInvalidated {
				return fmt.Errorf("%w: authorization already invalidated", ErrInvalidTransition)
			}
			rec.AuthInvalidated = true
			rec.InvalidatedSeq = ev.Seq
		default:
			return fmt.Errorf("%w: revoke requires staging or committed state", ErrInvalidTransition)
		}
	default:
		return fmt.Errorf("%w: unexpected story action", ErrInvalidTransition)
	}
	// Staging before the reply exists leaves the target unbound (zero); the
	// first accepted event that carries a target binds it for the rest of the
	// run. Binding happens only after the transition succeeds so a rejected
	// late event cannot rewrite the recorded story target.
	if rec.TurnID == 0 && ev.TurnID != 0 {
		rec.TurnID, rec.CandidateID = ev.TurnID, ev.CandidateID
	}
	if ev.GrantID != "" {
		rec.GrantID = grantID
	}
	return nil
}

func (r *Reducer) grantRevoked(sessionID, grantID string) bool {
	if sessionID == "" || grantID == "" {
		return false
	}
	_, ok := r.grants[grantKey{sessionID, grantID}]
	return ok
}

func (r *Reducer) applyGrantRevoke(ev Event) (bool, error) {
	key := grantKey{ev.SessionID, ev.GrantID}
	if _, ok := r.grants[key]; ok {
		return true, nil
	}
	r.grants[key] = &grantRecord{
		SessionID: ev.SessionID,
		GrantID:   ev.GrantID,
		RunID:     ev.RunID,
		Seq:       ev.Seq,
		RevokedAt: ev.EndedAt,
	}
	for _, story := range r.stories {
		if story.SessionID != ev.SessionID || story.GrantID != ev.GrantID {
			continue
		}
		if story.AuthInvalidated || (story.State != StoryStaging && story.State != StoryCommitted) {
			continue
		}
		story.AuthInvalidated = true
		story.InvalidatedSeq = ev.Seq
	}
	return false, nil
}

func (r *Reducer) applyUsage(ev Event) (bool, error) {
	if ev.CallID != "" {
		if call, ok := r.calls[callKey{ev.RunID, ev.CallID}]; ok && call.Attempt != 0 && call.Attempt != ev.Attempt {
			return false, fmt.Errorf("%w: tool call belongs to another attempt", ErrCallConflict)
		}
	}
	key := usageKey{ev.SessionID, ev.RunID, ev.Attempt}
	rec, ok := r.usage[key]
	if ok {
		if !usageEqual(rec.Usage, *ev.Usage) {
			return false, fmt.Errorf("%w: attempt already has different usage", ErrUsageConflict)
		}
		if ev.CallID != "" && !slices.Contains(rec.CallIDs, ev.CallID) {
			rec.CallIDs = append(rec.CallIDs, ev.CallID)
			slices.Sort(rec.CallIDs)
		}
		if !slices.Contains(rec.OperationIDs, ev.OperationID) {
			rec.OperationIDs = append(rec.OperationIDs, ev.OperationID)
			slices.Sort(rec.OperationIDs)
		}
		return true, nil
	}
	u := cloneUsage(*ev.Usage)
	rec = &usageRecord{
		SessionID:    ev.SessionID,
		RunID:        ev.RunID,
		Attempt:      ev.Attempt,
		Usage:        u,
		OperationIDs: []string{ev.OperationID},
		FirstSeq:     ev.Seq,
	}
	if ev.CallID != "" {
		rec.CallIDs = []string{ev.CallID}
	}
	r.usage[key] = rec
	return false, nil
}
