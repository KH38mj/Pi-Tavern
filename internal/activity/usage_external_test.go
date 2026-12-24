package activity

import (
	"errors"
	"reflect"
	"testing"
)

func usageEv(session, run, op, call string, attempt int, seq int64, u Usage) Event {
	ev := baseEvent(session, run, op, seq, ActionUsageRecord, ResultRecorded)
	ev.Attempt, ev.CallID, ev.Usage = attempt, call, &u
	return ev
}

func extEv(session, run, op, call, digest, extID string, attempt int, seq int64, action Action, result ResultClass) Event {
	ev := baseEvent(session, run, op, seq, action, result)
	ev.CallID, ev.ArgsDigest, ev.ExternalOpID, ev.Attempt = call, digest, extID, attempt
	ev.PermissionClass, ev.SourceKind = PermissionExternal, SourceTool
	return ev
}

func TestUsageDedupByAttemptAndClassSeparation(t *testing.T) {
	r := NewReducer()
	for i, call := range []string{"c1", "c2", "c3", "c4"} {
		mustApply(t, r, execEv("s1", "r1", "op1", call, "sha256:t"+call, 1, int64(i+1), ActionAuthorize, ResultAuthorized))
	}
	exact := Usage{Class: UsageExact, InputTokens: i64p(10), OutputTokens: i64p(5), CostMicros: i64p(100)}
	// One request attempt referenced by four tools must count once.
	mustApply(t, r, usageEv("s1", "r1", "op1", "c1", 1, 5, exact))
	for seq, call := range []string{"c2", "c3", "c4"} {
		res := mustApply(t, r, usageEv("s1", "r1", "op1", call, 1, int64(6+seq), exact))
		if !res.NoOp {
			t.Fatalf("repeat reference to same usage attempt should not bill again: %+v", res)
		}
	}
	v := runView(t, r.Snapshot(), "r1")
	if len(v.UsageAttempts) != 1 || v.Usage.Exact.Requests != 1 || v.Usage.Exact.InputTokens != 10 ||
		v.Usage.Exact.OutputTokens != 5 || v.Usage.Exact.CostMicros != 100 {
		t.Fatalf("attempt was double-counted: %+v", v.Usage)
	}
	if got := v.UsageAttempts[0].CallIDs; !reflect.DeepEqual(got, []string{"c1", "c2", "c3", "c4"}) {
		t.Fatalf("tool associations missing: %v", got)
	}

	// Same attempt with different usage is a conflict, not a merge.
	diff := Usage{Class: UsageExact, InputTokens: i64p(11), OutputTokens: i64p(5), CostMicros: i64p(100)}
	mustErr(t, r, usageEv("s1", "r1", "op1", "c5", 1, 9, diff), ErrUsageConflict)
	mustErr(t, r, usageEv("s1", "r1", "op1", "c5", 1, 9, Usage{Class: UsageZero, InputTokens: i64p(0), OutputTokens: i64p(0)}), ErrUsageConflict)

	// A different attempt with identical counts is a separate request.
	mustApply(t, r, usageEv("s1", "r1", "op1", "c5", 2, 9, exact))
	mustApply(t, r, usageEv("s1", "r1", "op1", "", 3, 10, Usage{Class: UsageEstimated, InputTokens: i64p(7)}))
	mustApply(t, r, usageEv("s1", "r1", "op1", "", 4, 11, Usage{Class: UsageZero, InputTokens: i64p(0), OutputTokens: i64p(0)}))
	mustApply(t, r, usageEv("s1", "r1", "op1", "", 5, 12, Usage{Class: UsageUnknown}))
	v = runView(t, r.Snapshot(), "r1")
	if v.Usage.Exact.Requests != 2 || v.Usage.Exact.InputTokens != 20 || v.Usage.Exact.OutputTokens != 10 || v.Usage.Exact.CostMicros != 200 {
		t.Fatalf("two different attempts should each bill once: %+v", v.Usage.Exact)
	}
	if v.Usage.Estimated.Requests != 1 || v.Usage.Estimated.InputTokens != 7 ||
		v.Usage.ZeroRequests != 1 || v.Usage.UnknownRequests != 1 {
		t.Fatalf("usage classes collapsed: %+v", v.Usage)
	}
	if len(v.UsageAttempts) != 5 {
		t.Fatalf("want 5 unique attempts, got %d", len(v.UsageAttempts))
	}

	// Tool call attempt binding is enforced.
	mustErr(t, r, usageEv("s1", "r1", "op1", "c1", 2, 13, exact), ErrCallConflict)

	// Another run reuses attempt numbers but bills independently.
	mustApply(t, r, usageEv("s1", "r2", "op2", "cx", 1, 1, exact))
	v2 := runView(t, r.Snapshot(), "r2")
	if v2.Usage.Exact.Requests != 1 || v2.Usage.Exact.InputTokens != 10 {
		t.Fatalf("second run usage wrong: %+v", v2.Usage)
	}
	v = runView(t, r.Snapshot(), "r1")
	if v.Usage.Exact.Requests != 2 || v.Usage.Exact.InputTokens != 20 {
		t.Fatalf("second run changed first run usage: %+v", v.Usage)
	}
}

func TestExternalOpsDedupAcrossRunsAndForcedExit(t *testing.T) {
	r := NewReducer()
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:d1", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:d1", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, extEv("s1", "r1", "op1", "c1", "sha256:d1", "e1", 1, 3, ActionExternalDispatch, ResultPending))
	mustApply(t, r, extEv("s1", "r1", "op1", "c1", "sha256:d1", "e1", 1, 4, ActionExternalConfirm, ResultConfirmed))
	v1 := runView(t, r.Snapshot(), "r1")
	if len(v1.ExternalOps) != 1 || v1.ExternalOps[0].State != ExternalConfirmed {
		t.Fatalf("confirmed external op wrong: %+v", v1.ExternalOps)
	}
	mustErr(t, r, extEv("s1", "r1", "op1", "c1", "sha256:d1", "e1", 1, 5, ActionExternalConfirm, ResultConfirmed), ErrInvalidTransition)

	// Same externalOpId cannot be dispatched again from another run.
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:d2", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:d2", 1, 2, ActionStart, ResultRunning))
	mustErr(t, r, extEv("s1", "r2", "op2", "c2", "sha256:d2", "e1", 1, 3, ActionExternalDispatch, ResultPending), ErrExternalReplay)
	// Same external intent (args digest) with a fresh externalOpId across runs is also rejected.
	mustApply(t, r, execEv("s1", "r2", "op2", "c3", "sha256:d1", 1, 3, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r2", "op2", "c3", "sha256:d1", 1, 4, ActionStart, ResultRunning))
	mustErr(t, r, extEv("s1", "r2", "op2", "c3", "sha256:d1", "e2", 1, 5, ActionExternalDispatch, ResultPending), ErrExternalReplay)

	// Forced exit after external dispatch: unknown, cancelled and revoked without replay.
	mustApply(t, r, execEv("s1", "r4", "op4", "c5", "sha256:d4", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r4", "op4", "c5", "sha256:d4", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, extEv("s1", "r4", "op4", "c5", "sha256:d4", "e4", 1, 3, ActionExternalDispatch, ResultPending))
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 4, ActionStage, ResultStaging))
	before := runView(t, r.Snapshot(), "r4")
	if before.Status != RunNeedsReview || before.ExternalOps[0].State != ExternalPending {
		t.Fatalf("pre-abandon state wrong: %+v", before)
	}
	if err := r.AbandonRun("s1", "r4", testClock+500); err != nil {
		t.Fatalf("abandon run: %v", err)
	}
	after := runView(t, r.Snapshot(), "r4")
	if after.Status != RunNeedsReview || len(after.ExternalOps) != 1 || after.ExternalOps[0].State != ExternalUnknown ||
		after.ExternalOps[0].SettledSeq != 5 {
		t.Fatalf("pending external must become unknown: %+v", after.ExternalOps)
	}
	if len(after.Executions) != 1 || after.Executions[0].State != ExecCancelled {
		t.Fatalf("open execution must cancel on abandon: %+v", after.Executions)
	}
	if len(after.Stories) != 1 || after.Stories[0].State != StoryRevoked || after.Stories[0].RevokeSeq != 7 {
		t.Fatalf("staging story must revoke on abandon: %+v", after.Stories)
	}
	if err := r.AbandonRun("s1", "r4", testClock+600); err != nil {
		t.Fatalf("second abandon should be idempotent: %v", err)
	}
	if again := runView(t, r.Snapshot(), "r4"); !reflect.DeepEqual(after, again) {
		t.Fatalf("second abandon changed projection:\n%+v\n%+v", after, again)
	}
	// Unknown receipt cannot be confirmed later and the intent cannot replay.
	mustErr(t, r, extEv("s1", "r4", "op4", "c5", "sha256:d4", "e4", 1, 8, ActionExternalConfirm, ResultConfirmed), ErrInvalidTransition)
	mustApply(t, r, execEv("s1", "r5", "op5", "c6", "sha256:d4", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r5", "op5", "c6", "sha256:d4", 1, 2, ActionStart, ResultRunning))
	mustErr(t, r, extEv("s1", "r5", "op5", "c6", "sha256:d4", "e5", 1, 3, ActionExternalDispatch, ResultPending), ErrExternalReplay)

	// Tool returned while external receipt is still pending, then forced exit.
	mustApply(t, r, execEv("s1", "r8", "op8", "c9", "sha256:d8", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r8", "op8", "c9", "sha256:d8", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, extEv("s1", "r8", "op8", "c9", "sha256:d8", "e8", 1, 3, ActionExternalDispatch, ResultPending))
	mustApply(t, r, execEv("s1", "r8", "op8", "c9", "sha256:d8", 1, 4, ActionReturn, ResultReturned))
	if err := r.AbandonRun("s1", "r8", testClock+700); err != nil {
		t.Fatalf("abandon returned call: %v", err)
	}
	v8 := runView(t, r.Snapshot(), "r8")
	if len(v8.ExternalOps) != 1 || v8.ExternalOps[0].State != ExternalUnknown ||
		len(v8.Executions) != 1 || v8.Executions[0].State != ExecReturned ||
		v8.Committed || v8.Status != RunNeedsReview {
		t.Fatalf("returned call with unknown external must remain uncommitted/review: %+v", v8)
	}

	// Dispatch without execution intent and mismatched receipts fail closed.
	mustErr(t, r, extEv("s1", "r9", "op9", "c10", "sha256:d9", "e9", 1, 1, ActionExternalDispatch, ResultPending), ErrInvalidTransition)
	mustApply(t, r, execEv("s1", "r10", "op10", "c10", "sha256:d10", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r10", "op10", "c10", "sha256:d10", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, extEv("s1", "r10", "op10", "c10", "sha256:d10", "e10", 1, 3, ActionExternalDispatch, ResultPending))
	mustErr(t, r, extEv("s1", "r10", "op10", "c11", "sha256:d10", "e10", 1, 4, ActionExternalConfirm, ResultConfirmed), ErrIdentityMismatch)
	mustErr(t, r, extEv("s1", "r10", "op10", "c10", "sha256:d11", "e10", 1, 4, ActionExternalConfirm, ResultConfirmed), ErrIdentityMismatch)
}

func TestReplayFixtureDuplicatesReconnectAndDeterminism(t *testing.T) {
	events := []Event{
		execEv("s1", "r1", "op1", "c1", "sha256:f1", 1, 1, ActionAuthorize, ResultAuthorized),
		execEv("s1", "r1", "op1", "c1", "sha256:f1", 1, 2, ActionStart, ResultRunning),
		execEv("s1", "r1", "op1", "c1", "sha256:f1", 1, 3, ActionReturn, ResultReturned),
		storyEv("s1", "r1", "op1", "", 4, ActionStage, ResultStaging),
		storyEv("s1", "r1", "op1", "", 5, ActionCommit, ResultCommitted),
	}
	f := NewReplayFixture()
	if err := f.Feed(events...); err != nil {
		t.Fatalf("feed fixture: %v", err)
	}
	dup, err := f.Apply(events[1])
	if err != nil || !dup.Duplicate {
		t.Fatalf("duplicate feed should be idempotent: %+v %v", dup, err)
	}
	if len(f.Events()) != len(events) {
		t.Fatalf("duplicate event stored twice: %d", len(f.Events()))
	}
	if got := f.Reconnect("r1", 2); len(got) != 3 || got[0].Seq != 3 || got[2].Seq != 5 {
		t.Fatalf("reconnect suffix wrong: %+v", got)
	}
	if got := f.Reconnect("r1", 99); len(got) != len(events) {
		t.Fatalf("invalid cursor should reread whole page: %+v", got)
	}
	if got := f.Reconnect("r1", -1); len(got) != len(events) {
		t.Fatalf("negative cursor should reread whole page: %+v", got)
	}
	if got := f.Reconnect("missing", 0); len(got) != 0 {
		t.Fatalf("unknown run should have no events: %+v", got)
	}

	snap := f.Snapshot()
	fresh, err := f.ReplayFresh()
	if err != nil {
		t.Fatalf("replay fresh: %v", err)
	}
	if !reflect.DeepEqual(snap, fresh) {
		t.Fatalf("fresh replay differs from live reduction:\n%+v\n%+v", snap, fresh)
	}
	direct, err := Replay(f.Events())
	if err != nil || !reflect.DeepEqual(snap, direct) {
		t.Fatalf("direct replay differs: err=%v", err)
	}
	conflict := events[2]
	conflict.ArgsDigest = "sha256:other"
	if _, err := f.Apply(conflict); err == nil || !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("conflicting duplicate must reject, got %v", err)
	}
	if len(f.Events()) != len(events) || !reflect.DeepEqual(snap, f.Snapshot()) {
		t.Fatal("rejected event mutated fixture")
	}
	gap := execEv("s1", "r2", "op2", "c2", "sha256:f2", 1, 2, ActionAuthorize, ResultAuthorized)
	if err := f.Feed(gap); err == nil || !errors.Is(err, ErrCursorGap) {
		t.Fatalf("gap must reject, got %v", err)
	}
}
