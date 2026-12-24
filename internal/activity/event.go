// Package activity defines the W4 per-run activity record vocabulary and a pure
// reducer that classifies execution, story and usage outcomes without storing
// raw parameters, content, credentials or filesystem paths.
package activity

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Stable rejection classes. Callers classify failures with errors.Is; wrapped
// messages never echo event payloads.
var (
	ErrInvalidShape      = errors.New("activity: invalid event shape")
	ErrIdentityMismatch  = errors.New("activity: identity mismatch")
	ErrCursorGap         = errors.New("activity: event cursor gap")
	ErrDuplicateConflict = errors.New("activity: duplicate cursor conflict")
	ErrCallConflict      = errors.New("activity: run call conflict")
	ErrInvalidTransition = errors.New("activity: invalid state transition")
	ErrRevoked           = errors.New("activity: authorization revoked")
	ErrExternalReplay    = errors.New("activity: external operation already dispatched")
	ErrUsageConflict     = errors.New("activity: usage attempt conflict")
)

// Axis separates evidence that must never be collapsed into one another.
type Axis string

const (
	AxisExecution Axis = "execution"
	AxisStory     Axis = "story"
	AxisUsage     Axis = "usage"
)

// Action is a closed whitelist of host-generated activity actions.
type Action string

const (
	ActionAuthorize        Action = "execute.authorize"
	ActionStart            Action = "execute.start"
	ActionReturn           Action = "execute.return"
	ActionFail             Action = "execute.fail"
	ActionCancel           Action = "execute.cancel"
	ActionDeny             Action = "execute.deny"
	ActionExternalDispatch Action = "external.dispatch"
	ActionExternalConfirm  Action = "external.confirm"
	ActionExternalUnknown  Action = "external.unknown"
	ActionStage            Action = "story.stage"
	ActionCommit           Action = "story.commit"
	ActionReject           Action = "story.reject"
	ActionRevoke           Action = "story.revoke"
	ActionGrantRevoke      Action = "grant.revoke"
	ActionUsageRecord      Action = "usage.record"
)

// ResultClass is a closed whitelist paired with each Action.
type ResultClass string

const (
	ResultAuthorized       ResultClass = "authorized"
	ResultRunning          ResultClass = "running"
	ResultReturned         ResultClass = "returned"
	ResultFailed           ResultClass = "failed"
	ResultCancelled        ResultClass = "cancelled"
	ResultAborted          ResultClass = "aborted"
	ResultDenied           ResultClass = "denied"
	ResultPending          ResultClass = "pending"
	ResultConfirmed        ResultClass = "confirmed"
	ResultUnknown          ResultClass = "unknown"
	ResultStaging          ResultClass = "staging"
	ResultCommitted        ResultClass = "committed"
	ResultRejected         ResultClass = "rejected"
	ResultRevisionConflict ResultClass = "revision_conflict"
	ResultRevoked          ResultClass = "revoked"
	ResultRecorded         ResultClass = "recorded"
)

// SourceKind identifies what originated the activity without carrying its text.
type SourceKind string

const (
	SourceModel  SourceKind = "model"
	SourceTool   SourceKind = "tool"
	SourceScript SourceKind = "script"
	SourcePlayer SourceKind = "player"
	SourceHost   SourceKind = "host"
)

// PermissionClass is the host-assigned capability class for the action.
type PermissionClass string

const (
	PermissionRead     PermissionClass = "read"
	PermissionWrite    PermissionClass = "write"
	PermissionExternal PermissionClass = "external"
	PermissionAdmin    PermissionClass = "admin"
)

// UsageClass keeps unknown, explicit zero, estimated and exact billing distinct.
type UsageClass string

const (
	UsageUnknown   UsageClass = "unknown"
	UsageZero      UsageClass = "zero"
	UsageEstimated UsageClass = "estimated"
	UsageExact     UsageClass = "exact"
)

// Usage is the whitelisted token/cost classification recorded once per
// (sessionId, runId, attempt). Nil counters mean the protocol did not report
// them; a pointer to zero is an explicit zero.
type Usage struct {
	Class        UsageClass `json:"class"`
	InputTokens  *int64     `json:"inputTokens,omitempty"`
	OutputTokens *int64     `json:"outputTokens,omitempty"`
	CostMicros   *int64     `json:"costMicros,omitempty"`
}

// Event is a trusted, host-generated activity record. It contains only opaque
// identifiers, whitelisted classifications, host hashes and counts.
type Event struct {
	SessionID       string          `json:"sessionId"`
	RunID           string          `json:"runId"`
	Seq             int64           `json:"seq"`
	OperationID     string          `json:"operationId"`
	Attempt         int             `json:"attempt,omitempty"`
	CallID          string          `json:"callId,omitempty"`
	TurnID          int64           `json:"turnId,omitempty"`
	CandidateID     string          `json:"candidateId,omitempty"`
	GrantID         string          `json:"grantId,omitempty"`
	SourceKind      SourceKind      `json:"sourceKind"`
	SourceVersion   string          `json:"sourceVersion"`
	PermissionClass PermissionClass `json:"permissionClass"`
	Action          Action          `json:"action"`
	ResultClass     ResultClass     `json:"resultClass"`
	ArgsDigest      string          `json:"argsDigest,omitempty"`
	ExternalOpID    string          `json:"externalOpId,omitempty"`
	Usage           *Usage          `json:"usage,omitempty"`
	RelatedSeqs     []int64         `json:"relatedSeqs,omitempty"`
	StartedAt       int64           `json:"startedAt"`
	EndedAt         int64           `json:"endedAt,omitempty"`
}

// Axis reports which of the three independent result axes the event updates.
func (a Action) Axis() Axis {
	switch a {
	case ActionUsageRecord:
		return AxisUsage
	case ActionStage, ActionCommit, ActionReject, ActionRevoke, ActionGrantRevoke:
		return AxisStory
	default:
		return AxisExecution
	}
}

var actionResults = map[Action]map[ResultClass]bool{
	ActionAuthorize:        {ResultAuthorized: true},
	ActionStart:            {ResultRunning: true},
	ActionReturn:           {ResultReturned: true},
	ActionFail:             {ResultFailed: true},
	ActionCancel:           {ResultCancelled: true, ResultAborted: true, ResultRevoked: true},
	ActionDeny:             {ResultDenied: true},
	ActionExternalDispatch: {ResultPending: true},
	ActionExternalConfirm:  {ResultConfirmed: true},
	ActionExternalUnknown:  {ResultUnknown: true},
	ActionStage:            {ResultStaging: true},
	ActionCommit:           {ResultCommitted: true},
	ActionReject:           {ResultRejected: true, ResultRevisionConflict: true},
	ActionRevoke:           {ResultRevoked: true},
	ActionGrantRevoke:      {ResultRevoked: true},
	ActionUsageRecord:      {ResultRecorded: true},
}

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// SessionRef keeps existing host tokens stable, but projects legacy keys
// (including user-defined names) to the same opaque form on write and replay.
// Reserve the prefix so a literal old key cannot alias another projection.
func SessionRef(key string) string {
	if key == "" || (!strings.HasPrefix(key, "sidref:") && checkToken("sessionId", key, 128, true) == nil) {
		return key
	}
	return fmt.Sprintf("sidref:%x", sha256.Sum256([]byte(key)))
}

func checkToken(field, value string, max int, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("%w: %s is required", ErrInvalidShape, field)
		}
		return nil
	}
	if len(value) > max || !tokenPattern.MatchString(value) {
		return fmt.Errorf("%w: %s must be an opaque host token", ErrInvalidShape, field)
	}
	for i := 0; i+1 < len(value); i++ {
		if value[i] == '.' && value[i+1] == '.' {
			return fmt.Errorf("%w: %s must be an opaque host token", ErrInvalidShape, field)
		}
	}
	return nil
}

func (e Event) isTerminalAction() bool {
	switch e.Action {
	case ActionReturn, ActionFail, ActionCancel, ActionDeny, ActionExternalConfirm,
		ActionExternalUnknown, ActionCommit, ActionReject, ActionRevoke,
		ActionGrantRevoke, ActionUsageRecord:
		return true
	}
	return false
}

// Validate checks shape, whitelists, cursor-independent identity fields and
// action/result pairing. Cross-event identity and transitions are checked by
// Reducer.Apply.
func (e Event) Validate() error {
	if e.Seq < 1 {
		return fmt.Errorf("%w: seq must be >= 1", ErrInvalidShape)
	}
	if err := checkToken("sessionId", e.SessionID, 128, true); err != nil {
		return err
	}
	if err := checkToken("runId", e.RunID, 128, true); err != nil {
		return err
	}
	if err := checkToken("operationId", e.OperationID, 128, true); err != nil {
		return err
	}
	if err := checkToken("callId", e.CallID, 128, false); err != nil {
		return err
	}
	if err := checkToken("candidateId", e.CandidateID, 128, false); err != nil {
		return err
	}
	if err := checkToken("grantId", e.GrantID, 128, false); err != nil {
		return err
	}
	if err := checkToken("externalOpId", e.ExternalOpID, 128, false); err != nil {
		return err
	}
	if err := checkToken("argsDigest", e.ArgsDigest, 80, false); err != nil {
		return err
	}
	if err := checkToken("sourceVersion", e.SourceVersion, 64, true); err != nil {
		return err
	}
	if e.Attempt < 0 || e.TurnID < 0 {
		return fmt.Errorf("%w: attempt and turnId must not be negative", ErrInvalidShape)
	}
	if e.StartedAt <= 0 {
		return fmt.Errorf("%w: startedAt is required", ErrInvalidShape)
	}
	if e.EndedAt != 0 && e.EndedAt < e.StartedAt {
		return fmt.Errorf("%w: endedAt precedes startedAt", ErrInvalidShape)
	}
	if e.isTerminalAction() && e.EndedAt <= 0 {
		return fmt.Errorf("%w: endedAt is required for terminal action", ErrInvalidShape)
	}
	if !validSourceKind(e.SourceKind) {
		return fmt.Errorf("%w: unknown sourceKind", ErrInvalidShape)
	}
	if !validPermission(e.PermissionClass) {
		return fmt.Errorf("%w: unknown permissionClass", ErrInvalidShape)
	}
	allowed, ok := actionResults[e.Action]
	if !ok {
		return fmt.Errorf("%w: unknown action", ErrInvalidShape)
	}
	if !allowed[e.ResultClass] {
		return fmt.Errorf("%w: resultClass does not match action", ErrInvalidShape)
	}
	if e.Usage != nil && e.Action != ActionUsageRecord {
		return fmt.Errorf("%w: usage only belongs to usage.record", ErrInvalidShape)
	}
	lastRef := int64(0)
	for _, ref := range e.RelatedSeqs {
		if ref <= 0 || ref >= e.Seq || ref <= lastRef {
			return fmt.Errorf("%w: relatedSeqs must be ascending earlier seqs", ErrInvalidShape)
		}
		lastRef = ref
	}
	return e.validateActionFields()
}

func validSourceKind(k SourceKind) bool {
	switch k {
	case SourceModel, SourceTool, SourceScript, SourcePlayer, SourceHost:
		return true
	}
	return false
}

func validPermission(p PermissionClass) bool {
	switch p {
	case PermissionRead, PermissionWrite, PermissionExternal, PermissionAdmin:
		return true
	}
	return false
}

func (e Event) validateActionFields() error {
	switch e.Action {
	case ActionAuthorize, ActionDeny, ActionExternalDispatch:
		if e.CallID == "" || e.ArgsDigest == "" {
			return fmt.Errorf("%w: callId and argsDigest are required", ErrInvalidShape)
		}
	case ActionStart, ActionReturn, ActionFail, ActionCancel:
		if e.CallID == "" {
			return fmt.Errorf("%w: callId is required", ErrInvalidShape)
		}
	case ActionExternalConfirm, ActionExternalUnknown:
		if e.CallID == "" || e.ArgsDigest == "" || e.ExternalOpID == "" {
			return fmt.Errorf("%w: external identity fields are required", ErrInvalidShape)
		}
	case ActionStage, ActionCommit, ActionReject, ActionRevoke:
		if (e.TurnID == 0) != (e.CandidateID == "") {
			return fmt.Errorf("%w: turnId and candidateId must be set together for story actions", ErrInvalidShape)
		}
		if e.Action == ActionCommit && e.TurnID == 0 {
			return fmt.Errorf("%w: turnId and candidateId are required for story commit", ErrInvalidShape)
		}
		if e.CallID != "" || e.Attempt != 0 || e.ArgsDigest != "" || e.ExternalOpID != "" {
			return fmt.Errorf("%w: story actions carry only operation identity", ErrInvalidShape)
		}
	case ActionGrantRevoke:
		if e.GrantID == "" {
			return fmt.Errorf("%w: grantId is required", ErrInvalidShape)
		}
		if e.CallID != "" || e.Attempt != 0 || e.ArgsDigest != "" || e.ExternalOpID != "" || e.Usage != nil {
			return fmt.Errorf("%w: grant revoke carries only grant identity", ErrInvalidShape)
		}
	case ActionUsageRecord:
		if e.Attempt < 1 || e.Usage == nil {
			return fmt.Errorf("%w: usage.record needs attempt and usage", ErrInvalidShape)
		}
		if e.ExternalOpID != "" {
			return fmt.Errorf("%w: usage.record cannot carry externalOpId", ErrInvalidShape)
		}
		return e.Usage.Validate()
	}
	if e.Action != ActionExternalDispatch && e.Action != ActionExternalConfirm && e.Action != ActionExternalUnknown && e.ExternalOpID != "" {
		return fmt.Errorf("%w: externalOpId only belongs to external actions", ErrInvalidShape)
	}
	if (e.Action == ActionExternalDispatch || e.Action == ActionExternalConfirm || e.Action == ActionExternalUnknown) && e.PermissionClass != PermissionExternal {
		return fmt.Errorf("%w: external actions require external permissionClass", ErrInvalidShape)
	}
	return nil
}

// Validate checks the usage classification and counters.
func (u Usage) Validate() error {
	for _, count := range []*int64{u.InputTokens, u.OutputTokens, u.CostMicros} {
		if count != nil && *count < 0 {
			return fmt.Errorf("%w: usage counters must not be negative", ErrInvalidShape)
		}
	}
	switch u.Class {
	case UsageUnknown:
		if u.InputTokens != nil || u.OutputTokens != nil || u.CostMicros != nil {
			return fmt.Errorf("%w: unknown usage must not claim counters", ErrInvalidShape)
		}
	case UsageZero:
		if u.InputTokens == nil || u.OutputTokens == nil || *u.InputTokens != 0 || *u.OutputTokens != 0 {
			return fmt.Errorf("%w: zero usage needs explicit zero tokens", ErrInvalidShape)
		}
		if u.CostMicros != nil && *u.CostMicros != 0 {
			return fmt.Errorf("%w: zero usage cost must be zero", ErrInvalidShape)
		}
	case UsageEstimated, UsageExact:
		if u.InputTokens == nil && u.OutputTokens == nil && u.CostMicros == nil {
			return fmt.Errorf("%w: %s usage needs at least one counter", ErrInvalidShape, u.Class)
		}
	default:
		return fmt.Errorf("%w: unknown usage class", ErrInvalidShape)
	}
	return nil
}
