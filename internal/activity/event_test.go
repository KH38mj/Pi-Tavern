package activity

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func i64p(v int64) *int64 { return &v }

func validEvent() Event {
	return Event{
		SessionID: "s1", RunID: "r1", Seq: 1, OperationID: "op1",
		Attempt: 1, CallID: "c1", TurnID: 42, CandidateID: "cA",
		SourceKind: SourceTool, SourceVersion: "v1", PermissionClass: PermissionWrite,
		Action: ActionAuthorize, ResultClass: ResultAuthorized,
		ArgsDigest: "sha256:aa", StartedAt: 100,
	}
}

func TestEventValidateAndWhitelists(t *testing.T) {
	if err := validEvent().Validate(); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
	if ActionUsageRecord.Axis() != AxisUsage || ActionStage.Axis() != AxisStory || ActionExternalDispatch.Axis() != AxisExecution {
		t.Fatal("axis classification mismatch")
	}

	cases := []struct {
		name string
		mod  func(*Event)
	}{
		{"action result mismatch", func(e *Event) { e.ResultClass = ResultReturned }},
		{"unknown action", func(e *Event) { e.Action = "tool.raw" }},
		{"unknown source kind", func(e *Event) { e.SourceKind = "internet" }},
		{"unknown permission", func(e *Event) { e.PermissionClass = "root" }},
		{"slash in session", func(e *Event) { e.SessionID = "C:/Users/secret/card.png" }},
		{"backslash in call", func(e *Event) { e.CallID = `C:\Users\secret` }},
		{"dotdot candidate", func(e *Event) { e.CandidateID = "../../secret" }},
		{"space in source version", func(e *Event) { e.SourceVersion = "raw text body" }},
		{"missing args digest", func(e *Event) { e.ArgsDigest = "" }},
		{"missing call", func(e *Event) { e.CallID = "" }},
		{"nonterminal missing start", func(e *Event) { e.StartedAt = 0 }},
		{"terminal missing end", func(e *Event) {
			e.Action, e.ResultClass = ActionReturn, ResultReturned
			e.EndedAt = 0
		}},
		{"end before start", func(e *Event) {
			e.Action, e.ResultClass = ActionReturn, ResultReturned
			e.EndedAt = 99
		}},
		{"usage on execution", func(e *Event) { e.Usage = &Usage{Class: UsageUnknown} }},
		{"external without external permission", func(e *Event) {
			e.Action, e.ResultClass = ActionExternalDispatch, ResultPending
			e.ExternalOpID = "e1"
		}},
		{"story partial target turn", func(e *Event) {
			e.Action, e.ResultClass = ActionStage, ResultStaging
			e.CallID, e.ArgsDigest, e.Attempt = "", "", 0
			e.CandidateID, e.EndedAt = "", 101
		}},
		{"story partial target candidate", func(e *Event) {
			e.Action, e.ResultClass = ActionStage, ResultStaging
			e.CallID, e.ArgsDigest, e.Attempt = "", "", 0
			e.TurnID, e.EndedAt = 0, 101
		}},
		{"story commit missing target", func(e *Event) {
			e.Action, e.ResultClass = ActionCommit, ResultCommitted
			e.CallID, e.ArgsDigest, e.Attempt = "", "", 0
			e.TurnID, e.CandidateID, e.EndedAt = 0, "", 101
		}},
		{"grant missing id", func(e *Event) {
			e.Action, e.ResultClass = ActionGrantRevoke, ResultRevoked
			e.CallID, e.ArgsDigest, e.Attempt, e.EndedAt = "", "", 0, 101
		}},
		{"related self", func(e *Event) { e.RelatedSeqs = []int64{1} }},
		{"related zero", func(e *Event) { e.Seq = 2; e.RelatedSeqs = []int64{0} }},
		{"related unsorted", func(e *Event) { e.Seq = 4; e.RelatedSeqs = []int64{3, 2} }},
		{"negative attempt", func(e *Event) { e.Attempt = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := validEvent()
			tc.mod(&ev)
			err := ev.Validate()
			if !errors.Is(err, ErrInvalidShape) {
				t.Fatalf("want ErrInvalidShape, got %v", err)
			}
		})
	}
}

func TestStoryStageRejectRevokeAllowUnboundTarget(t *testing.T) {
	for _, tc := range []struct {
		action Action
		result ResultClass
	}{
		{ActionStage, ResultStaging},
		{ActionReject, ResultRejected},
		{ActionRevoke, ResultRevoked},
	} {
		ev := validEvent()
		ev.Action, ev.ResultClass = tc.action, tc.result
		ev.CallID, ev.ArgsDigest, ev.Attempt = "", "", 0
		ev.TurnID, ev.CandidateID = 0, ""
		ev.EndedAt = 101
		if err := ev.Validate(); err != nil {
			t.Fatalf("%s without target must be valid: %v", tc.action, err)
		}
	}
}

func TestUsageClassesRejectMixedUnknownZeroAndEstimate(t *testing.T) {
	cases := []struct {
		name string
		u    Usage
		ok   bool
	}{
		{"unknown nil", Usage{Class: UsageUnknown}, true},
		{"unknown with counter", Usage{Class: UsageUnknown, InputTokens: i64p(0)}, false},
		{"zero explicit", Usage{Class: UsageZero, InputTokens: i64p(0), OutputTokens: i64p(0)}, true},
		{"zero missing output", Usage{Class: UsageZero, InputTokens: i64p(0)}, false},
		{"zero nonzero", Usage{Class: UsageZero, InputTokens: i64p(1), OutputTokens: i64p(0)}, false},
		{"zero cost nonzero", Usage{Class: UsageZero, InputTokens: i64p(0), OutputTokens: i64p(0), CostMicros: i64p(2)}, false},
		{"estimated", Usage{Class: UsageEstimated, InputTokens: i64p(7)}, true},
		{"estimated empty", Usage{Class: UsageEstimated}, false},
		{"exact", Usage{Class: UsageExact, OutputTokens: i64p(3)}, true},
		{"negative", Usage{Class: UsageExact, InputTokens: i64p(-1)}, false},
		{"unknown class", Usage{Class: "free"}, false},
	}
	for _, tc := range cases {
		err := tc.u.Validate()
		if tc.ok && err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, ErrInvalidShape) {
			t.Fatalf("%s: want ErrInvalidShape, got %v", tc.name, err)
		}
	}
}

func TestEventJSONContainsOnlyWhitelistedFieldsAndErrorsDoNotEchoInput(t *testing.T) {
	ev := validEvent()
	ev.Action, ev.ResultClass = ActionReturn, ResultReturned
	ev.EndedAt = 101
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"sessionId": true, "runId": true, "seq": true, "operationId": true,
		"attempt": true, "callId": true, "turnId": true, "candidateId": true,
		"grantId": true, "sourceKind": true, "sourceVersion": true,
		"permissionClass": true, "action": true, "resultClass": true,
		"argsDigest": true, "externalOpId": true, "usage": true,
		"relatedSeqs": true, "startedAt": true, "endedAt": true,
	}
	for key := range fields {
		if !allowed[key] {
			t.Fatalf("unexpected event json field %q", key)
		}
	}
	for _, forbidden := range []string{"args_json", "result_json", "content", "body", "path", "params"} {
		if strings.Contains(strings.ToLower(string(raw)), `"`+forbidden+`"`) {
			t.Fatalf("event json leaked forbidden field %q", forbidden)
		}
	}

	bad := validEvent()
	bad.SessionID = "PRIVATE_SENTINEL/C:\\secret"
	_, err = NewReducer().Apply(bad)
	if err == nil || !errors.Is(err, ErrInvalidShape) {
		t.Fatalf("want invalid shape, got %v", err)
	}
	if strings.Contains(err.Error(), "PRIVATE_SENTINEL") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error echoed rejected input: %v", err)
	}
}
