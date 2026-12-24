package activity

import (
	"errors"
	"testing"
)

const testClock int64 = 1_700_000_000_000

func baseEvent(session, run, op string, seq int64, action Action, result ResultClass) Event {
	return Event{
		SessionID: session, RunID: run, Seq: seq, OperationID: op,
		TurnID: 42, CandidateID: "cA",
		SourceKind: SourceHost, SourceVersion: "v1", PermissionClass: PermissionWrite,
		Action: action, ResultClass: result,
		StartedAt: testClock + seq*10, EndedAt: testClock + seq*10 + 1,
	}
}

func execEv(session, run, op, call, digest string, attempt int, seq int64, action Action, result ResultClass) Event {
	ev := baseEvent(session, run, op, seq, action, result)
	ev.CallID, ev.ArgsDigest, ev.Attempt = call, digest, attempt
	return ev
}

func storyEv(session, run, op, grant string, seq int64, action Action, result ResultClass) Event {
	ev := baseEvent(session, run, op, seq, action, result)
	ev.GrantID = grant
	return ev
}

func mustApply(t *testing.T, r *Reducer, ev Event) ApplyResult {
	t.Helper()
	res, err := r.Apply(ev)
	if err != nil {
		t.Fatalf("apply seq %d action %s: %v", ev.Seq, ev.Action, err)
	}
	return res
}

func mustErr(t *testing.T, r *Reducer, ev Event, want error) {
	t.Helper()
	_, err := r.Apply(ev)
	if !errors.Is(err, want) {
		t.Fatalf("seq %d action %s: want %v, got %v", ev.Seq, ev.Action, want, err)
	}
}

func runView(t *testing.T, snap Snapshot, runID string) RunView {
	t.Helper()
	for _, run := range snap.Runs {
		if run.RunID == runID {
			return run
		}
	}
	t.Fatalf("run %s missing from snapshot", runID)
	return RunView{}
}

func TestExecutionCursorIdempotencyAndConflicts(t *testing.T) {
	r := NewReducer()
	auth := execEv("s1", "r1", "op1", "c1", "sha256:aa", 1, 1, ActionAuthorize, ResultAuthorized)
	start := execEv("s1", "r1", "op1", "c1", "sha256:aa", 1, 2, ActionStart, ResultRunning)
	ret := execEv("s1", "r1", "op1", "c1", "sha256:aa", 1, 3, ActionReturn, ResultReturned)
	mustApply(t, r, auth)
	mustApply(t, r, start)
	mustApply(t, r, ret)

	dup, err := r.Apply(start)
	if err != nil || !dup.Duplicate {
		t.Fatalf("duplicate cursor should be idempotent, got %+v err %v", dup, err)
	}
	view := runView(t, r.Snapshot(), "r1")
	if len(view.Executions) != 1 || view.Executions[0].State != ExecReturned || view.Executions[0].LastSeq != 3 {
		t.Fatalf("duplicate delivery changed state: %+v", view.Executions)
	}

	conflict := start
	conflict.ArgsDigest = "sha256:bb"
	mustErr(t, r, conflict, ErrDuplicateConflict)
	conflict = start
	conflict.Action, conflict.ResultClass = ActionReturn, ResultReturned
	mustErr(t, r, conflict, ErrDuplicateConflict)

	gap := execEv("s1", "r1", "op1", "c1", "sha256:aa", 1, 5, ActionCancel, ResultCancelled)
	mustErr(t, r, gap, ErrCursorGap)

	diffArgs := execEv("s1", "r1", "op1", "c1", "sha256:bb", 1, 4, ActionStart, ResultRunning)
	mustErr(t, r, diffArgs, ErrCallConflict)
	diffAttempt := execEv("s1", "r1", "op1", "c1", "sha256:aa", 2, 4, ActionStart, ResultRunning)
	mustErr(t, r, diffAttempt, ErrCallConflict)
	diffOp := execEv("s1", "r1", "op2", "c1", "sha256:aa", 1, 4, ActionStart, ResultRunning)
	mustErr(t, r, diffOp, ErrCallConflict)

	otherSession := execEv("s2", "r1", "op1", "c9", "sha256:cc", 1, 4, ActionAuthorize, ResultAuthorized)
	mustErr(t, r, otherSession, ErrIdentityMismatch)
	rebindOp := execEv("s1", "r2", "op1", "c9", "sha256:cc", 1, 1, ActionAuthorize, ResultAuthorized)
	mustErr(t, r, rebindOp, ErrIdentityMismatch)
	changeTarget := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 4, ActionAuthorize, ResultAuthorized)
	changeTarget.TurnID = 43
	mustErr(t, r, changeTarget, ErrIdentityMismatch)

	noIntent := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 4, ActionReturn, ResultReturned)
	mustErr(t, r, noIntent, ErrInvalidTransition)
	cancelReturned := execEv("s1", "r1", "op1", "c1", "sha256:aa", 1, 4, ActionCancel, ResultCancelled)
	mustErr(t, r, cancelReturned, ErrInvalidTransition)

	header := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 4, ActionAuthorize, ResultAuthorized)
	mustApply(t, r, header)
	earlyReturn := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 5, ActionReturn, ResultReturned)
	mustErr(t, r, earlyReturn, ErrInvalidTransition)
	deny := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 5, ActionDeny, ResultDenied)
	mustApply(t, r, deny)
	doubleDeny := execEv("s1", "r1", "op3", "c2", "sha256:dd", 1, 6, ActionDeny, ResultDenied)
	mustErr(t, r, doubleDeny, ErrInvalidTransition)

	// Follow-up events may omit the digest; the authorize digest stays authoritative.
	mustApply(t, r, execEv("s1", "r6", "op6", "c3", "sha256:ee", 1, 1, ActionAuthorize, ResultAuthorized))
	startNoDigest := execEv("s1", "r6", "op6", "c3", "", 0, 2, ActionStart, ResultRunning)
	mustApply(t, r, startNoDigest)
	mustApply(t, r, execEv("s1", "r6", "op6", "c3", "", 0, 3, ActionCancel, ResultCancelled))

	// Failed attempts must not consume cursor or mutate state.
	final := runView(t, r.Snapshot(), "r1")
	if len(final.Executions) != 2 || final.Executions[0].State != ExecReturned || final.Executions[1].State != ExecDenied {
		t.Fatalf("unexpected final executions: %+v", final.Executions)
	}
}

func TestThreeAxesCommitRejectAndPostCommitRevocation(t *testing.T) {
	r := NewReducer()
	// Run r1: tool returned and story committed.
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:a1", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:a1", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:a1", 1, 3, ActionReturn, ResultReturned))
	mustApply(t, r, storyEv("s1", "r1", "op1", "", 4, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r1", "op1", "", 5, ActionCommit, ResultCommitted))

	// Run r2: tool returned but story never committed.
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:a2", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:a2", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:a2", 1, 3, ActionReturn, ResultReturned))
	mustApply(t, r, storyEv("s1", "r2", "op2", "", 4, ActionStage, ResultStaging))

	// Run r3: commit rejected by revision conflict.
	mustApply(t, r, storyEv("s1", "r3", "op3", "", 1, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r3", "op3", "", 2, ActionReject, ResultRevisionConflict))

	// Run r4: committed, then revocation appends invalidation only.
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 1, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 2, ActionCommit, ResultCommitted))
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 3, ActionRevoke, ResultRevoked))

	snap := r.Snapshot()
	v1 := runView(t, snap, "r1")
	if !v1.Committed || v1.Status != RunCommitted || v1.NeedsReview {
		t.Fatalf("r1 should be committed: %+v", v1)
	}
	v2 := runView(t, snap, "r2")
	if v2.Committed || v2.Status != RunNeedsReview || !v2.NeedsReview {
		t.Fatalf("r2 returned without commit must need review: %+v", v2)
	}
	v3 := runView(t, snap, "r3")
	if v3.Committed || v3.Status != RunUncommitted || len(v3.Stories) != 1 || v3.Stories[0].State != StoryRejected {
		t.Fatalf("r3 rejected story must stay uncommitted: %+v", v3)
	}
	v4 := runView(t, snap, "r4")
	if !v4.Committed || v4.Status != RunCommitted || len(v4.Stories) != 1 {
		t.Fatalf("r4 committed story should survive revocation: %+v", v4)
	}
	story := v4.Stories[0]
	if story.State != StoryCommitted || story.CommitSeq != 2 || !story.AuthInvalidated || story.InvalidatedSeq != 3 || story.RevokeSeq != 0 {
		t.Fatalf("post-commit revocation must be append-only: %+v", story)
	}
	mustErr(t, r, storyEv("s1", "r4", "op4", "", 4, ActionCommit, ResultCommitted), ErrInvalidTransition)
	mustErr(t, r, storyEv("s1", "r4", "op4", "", 4, ActionReject, ResultRejected), ErrInvalidTransition)
	mustErr(t, r, storyEv("s1", "r4", "op4", "", 4, ActionRevoke, ResultRevoked), ErrInvalidTransition)

	// Story identity and stage ordering.
	badTarget := storyEv("s1", "r3", "op3", "", 3, ActionStage, ResultStaging)
	mustErr(t, r, badTarget, ErrInvalidTransition)
	mustApply(t, r, storyEv("s1", "r5", "op5", "", 1, ActionStage, ResultStaging))
	diffTurn := storyEv("s1", "r5", "op5", "", 2, ActionCommit, ResultCommitted)
	diffTurn.TurnID = 43
	mustErr(t, r, diffTurn, ErrIdentityMismatch)
	diffCand := storyEv("s1", "r5", "op5", "", 2, ActionCommit, ResultCommitted)
	diffCand.CandidateID = "cB"
	mustErr(t, r, diffCand, ErrIdentityMismatch)
	mustErr(t, r, storyEv("s1", "r6", "op6", "", 1, ActionCommit, ResultCommitted), ErrInvalidTransition)
}

func TestStoryUnboundStageBindsOnCommitAndRevokeReplay(t *testing.T) {
	r := NewReducer()
	stage := storyEv("s1", "r1", "op1", "", 1, ActionStage, ResultStaging)
	stage.TurnID, stage.CandidateID = 0, ""
	mustApply(t, r, stage)
	commit := storyEv("s1", "r1", "op1", "", 2, ActionCommit, ResultCommitted)
	commit.TurnID, commit.CandidateID = 77, "cReal"
	mustApply(t, r, commit)
	bad := storyEv("s1", "r1", "op1", "", 3, ActionRevoke, ResultRevoked)
	bad.TurnID, bad.CandidateID = 78, "cReal"
	mustErr(t, r, bad, ErrIdentityMismatch)
	zeroRevoke := storyEv("s1", "r1", "op1", "", 3, ActionRevoke, ResultRevoked)
	zeroRevoke.TurnID, zeroRevoke.CandidateID = 0, ""
	mustApply(t, r, zeroRevoke)
	v1 := runView(t, r.Snapshot(), "r1")
	if len(v1.Stories) != 1 || v1.Stories[0].TurnID != 77 || v1.Stories[0].CandidateID != "cReal" || !v1.Stories[0].AuthInvalidated {
		t.Fatalf("commit must bind the real target: %+v", v1.Stories)
	}

	// Unbound stage revoked without ever creating a reply target; replay is idempotent.
	r2 := NewReducer()
	stage2 := storyEv("s1", "r2", "op2", "", 1, ActionStage, ResultStaging)
	stage2.TurnID, stage2.CandidateID = 0, ""
	mustApply(t, r2, stage2)
	rev2 := storyEv("s1", "r2", "op2", "", 2, ActionRevoke, ResultRevoked)
	rev2.TurnID, rev2.CandidateID = 0, ""
	mustApply(t, r2, rev2)
	res, err := r2.Apply(rev2)
	if err != nil || !res.Duplicate {
		t.Fatalf("replayed revoke must be an idempotent duplicate: res=%+v err=%v", res, err)
	}
	v2 := runView(t, r2.Snapshot(), "r2")
	if len(v2.Stories) != 1 || v2.Stories[0].State != StoryRevoked || v2.Stories[0].TurnID != 0 {
		t.Fatalf("unbound revoke must stay targetless: %+v", v2.Stories)
	}
}

func TestGrantRevocationOrdering(t *testing.T) {
	r := NewReducer()
	// Grant revoked before commit blocks the commit.
	mustApply(t, r, storyEv("s1", "r1", "op1", "g1", 1, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r1", "op-grant", "g1", 2, ActionGrantRevoke, ResultRevoked))
	commit := storyEv("s1", "r1", "op1", "g1", 3, ActionCommit, ResultCommitted)
	mustErr(t, r, commit, ErrRevoked)
	if res := mustApply(t, r, storyEv("s1", "r1", "op-grant", "g1", 3, ActionGrantRevoke, ResultRevoked)); !res.NoOp {
		t.Fatalf("repeat grant revoke should be an idempotent no-op, got %+v", res)
	}
	mustErr(t, r, storyEv("s1", "r1", "op1", "g1", 4, ActionCommit, ResultCommitted), ErrRevoked)
	v1 := runView(t, r.Snapshot(), "r1")
	if v1.Committed || len(v1.Stories) != 1 || v1.Stories[0].State != StoryStaging || !v1.Stories[0].AuthInvalidated {
		t.Fatalf("staged story under revoked grant must not commit: %+v", v1.Stories)
	}

	// Granted commit happens before revocation: commit stays authoritative.
	mustApply(t, r, storyEv("s2", "r2", "op2", "g2", 1, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s2", "r2", "op2", "g2", 2, ActionCommit, ResultCommitted))
	mustApply(t, r, storyEv("s2", "r2", "op-grant2", "g2", 3, ActionGrantRevoke, ResultRevoked))
	v2 := runView(t, r.Snapshot(), "r2")
	if !v2.Committed || len(v2.Stories) != 1 {
		t.Fatalf("post-commit revoke must not rewrite commit: %+v", v2)
	}
	if st := v2.Stories[0]; st.State != StoryCommitted || st.CommitSeq != 2 || !st.AuthInvalidated || st.InvalidatedSeq != 3 {
		t.Fatalf("unexpected post-commit invalidation: %+v", st)
	}

	// Revocation recorded before staging still blocks later commit.
	mustApply(t, r, storyEv("s3", "r3", "op-grant3", "g3", 1, ActionGrantRevoke, ResultRevoked))
	mustApply(t, r, storyEv("s3", "r3", "op3", "g3", 2, ActionStage, ResultStaging))
	mustErr(t, r, storyEv("s3", "r3", "op3", "g3", 3, ActionCommit, ResultCommitted), ErrRevoked)
	snap := r.Snapshot()
	if len(snap.RevokedGrants) != 3 {
		t.Fatalf("want 3 revoked grants, got %+v", snap.RevokedGrants)
	}
}

func TestCancelUpstreamFailureAndCommitSurvivesStreamBreak(t *testing.T) {
	r := NewReducer()
	// Tool returned, then transaction revoked: never committed.
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:b1", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:b1", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r1", "op1", "c1", "sha256:b1", 1, 3, ActionReturn, ResultReturned))
	mustApply(t, r, storyEv("s1", "r1", "op1", "", 4, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r1", "op1", "", 5, ActionRevoke, ResultRevoked))

	// Running call cancelled before commit.
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:b2", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:b2", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r2", "op2", "c2", "sha256:b2", 1, 3, ActionCancel, ResultCancelled))

	// Upstream failure.
	mustApply(t, r, execEv("s1", "r3", "op3", "c3", "sha256:b3", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r3", "op3", "c3", "sha256:b3", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r3", "op3", "c3", "sha256:b3", 1, 3, ActionFail, ResultFailed))

	// Committed run followed by stream break (no more events) stays committed.
	mustApply(t, r, execEv("s1", "r4", "op4", "c4", "sha256:b4", 1, 1, ActionAuthorize, ResultAuthorized))
	mustApply(t, r, execEv("s1", "r4", "op4", "c4", "sha256:b4", 1, 2, ActionStart, ResultRunning))
	mustApply(t, r, execEv("s1", "r4", "op4", "c4", "sha256:b4", 1, 3, ActionReturn, ResultReturned))
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 4, ActionStage, ResultStaging))
	mustApply(t, r, storyEv("s1", "r4", "op4", "", 5, ActionCommit, ResultCommitted))
	if err := r.AbandonRun("s1", "r4", testClock+999); err != nil {
		t.Fatalf("abandon committed run: %v", err)
	}

	snap := r.Snapshot()
	v1 := runView(t, snap, "r1")
	if v1.Committed || v1.Status != RunNeedsReview || len(v1.Stories) != 1 || v1.Stories[0].State != StoryRevoked {
		t.Fatalf("returned-then-revoked run must not look committed: %+v", v1)
	}
	v2 := runView(t, snap, "r2")
	if v2.Committed || v2.Status != RunUncommitted || v2.Executions[0].State != ExecCancelled {
		t.Fatalf("cancelled run should be uncommitted: %+v", v2)
	}
	v3 := runView(t, snap, "r3")
	if v3.Committed || v3.Status != RunUncommitted || v3.Executions[0].State != ExecFailed {
		t.Fatalf("failed run should be uncommitted: %+v", v3)
	}
	v4 := runView(t, snap, "r4")
	if !v4.Committed || v4.Status != RunCommitted || len(v4.Stories) != 1 || v4.Stories[0].State != StoryCommitted {
		t.Fatalf("committed run must survive stream break: %+v", v4)
	}
}
