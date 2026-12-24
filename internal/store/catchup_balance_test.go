package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func withCatchupCommitTx(t *testing.T, st *Store, c CatchupCharge) error {
	t.Helper()
	tx, err := st.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	return checkCatchupCommitTx(context.Background(), tx, c)
}

func recordCatchupSuccess(t *testing.T, st *Store, c CatchupCharge) {
	t.Helper()
	if err := st.RecordUsage(context.Background(), c.SessionID, UsageAttempt{
		RunID: c.RunID, Attempt: 1, Purpose: "rollup", Protocol: c.Protocol, Status: "success",
		Input: int64Ptr(int64(c.Input)), Output: int64Ptr(int64(c.Output)), CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("RecordUsage success: %v", err)
	}
}

func TestCatchupBalanceReportsRemainingAndRejectsInvalidSnapshots(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cb_a")
	createCatchupSession(t, ctx, st, "sess_cb_b")
	g := testCatchupGrant("grant_cb_a", "sess_cb_a")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	calls, input, err := st.CatchupBalance(ctx, g)
	if err != nil || calls != 2 || input != 100 {
		t.Fatalf("initial balance=(%d,%d) err=%v, want (2,100) nil", calls, input, err)
	}
	c1 := testCatchupCharge(g, "op_cb", "run_cb_1", 1, 1, 40, 10)
	if err := st.ReserveCatchup(ctx, c1); err != nil {
		t.Fatalf("ReserveCatchup: %v", err)
	}
	if _, _, err := st.CatchupBalance(ctx, g); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("pending balance err=%v, want %v", err, ErrCatchupDenied)
	}
	recordCatchupSuccess(t, st, c1)
	calls, input, err = st.CatchupBalance(ctx, g)
	if err != nil || calls != 1 || input != 60 {
		t.Fatalf("post-batch balance=(%d,%d) err=%v, want (1,60) nil", calls, input, err)
	}
	cross := g
	cross.SessionID = "sess_cb_b"
	scope := g
	scope.Scope = "scope-v2"
	epoch := g
	epoch.Epoch = 2
	wider := g
	wider.Calls = 3
	shorter := g
	shorter.ExpiresAt--
	for name, bad := range map[string]CatchupGrant{
		"cross session": cross, "scope": scope, "epoch": epoch, "calls": wider, "expires": shorter,
	} {
		if _, _, err := st.CatchupBalance(ctx, bad); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("%s balance err=%v, want %v", name, err, ErrCatchupDenied)
		}
	}
	if _, _, err := st.CatchupBalance(ctx, testCatchupGrant("grant_cb_missing", "sess_cb_a")); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("missing balance err=%v, want %v", err, ErrCatchupDenied)
	}
	ephemeral := testCatchupGrant("grant_cb_eph", "ephemeral_sess_cb")
	if _, _, err := st.CatchupBalance(ctx, ephemeral); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("ephemeral balance err=%v, want %v", err, ErrCatchupDenied)
	}
	expired := testCatchupGrant("grant_cb_exp", "sess_cb_a")
	expired.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
	if err := st.PutCatchupGrant(ctx, expired); err != nil {
		t.Fatalf("PutCatchupGrant expired: %v", err)
	}
	if _, _, err := st.CatchupBalance(ctx, expired); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("expired balance err=%v, want %v", err, ErrCatchupDenied)
	}
	revoked := testCatchupGrant("grant_cb_rev", "sess_cb_a")
	if err := st.PutCatchupGrant(ctx, revoked); err != nil {
		t.Fatalf("PutCatchupGrant revoked: %v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, revoked.SessionID, revoked.ID); err != nil {
		t.Fatalf("RevokeCatchupGrant: %v", err)
	}
	if _, _, err := st.CatchupBalance(ctx, revoked); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("revoked balance err=%v, want %v", err, ErrCatchupDenied)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("balance calls mutated calls_used=%d", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 1 {
		t.Fatalf("balance wrote charges=%d", got)
	}
}

func TestCatchupCommitCheckRequiresValidBoundSuccessfulCharge(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cc_a")
	createCatchupSession(t, ctx, st, "sess_cc_b")

	g := testCatchupGrant("grant_cc_ok", "sess_cc_a")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	c := testCatchupCharge(g, "op_cc", "run_cc_1", 1, 1, 50, 20)
	if err := st.ReserveCatchup(ctx, c); err != nil {
		t.Fatalf("ReserveCatchup: %v", err)
	}
	if err := withCatchupCommitTx(t, st, c); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("pending commit err=%v, want %v", err, ErrCatchupDenied)
	}
	recordCatchupSuccess(t, st, c)
	if err := withCatchupCommitTx(t, st, c); err != nil {
		t.Fatalf("successful commit check: %v", err)
	}
	mismatches := map[string]func(*CatchupCharge){
		"grant id":  func(x *CatchupCharge) { x.GrantID = "grant_other" },
		"session":   func(x *CatchupCharge) { x.SessionID = "sess_cc_b" },
		"scope":     func(x *CatchupCharge) { x.Scope = "scope-v2" },
		"epoch":     func(x *CatchupCharge) { x.Epoch = 2 },
		"operation": func(x *CatchupCharge) { x.OperationID = "op_other" },
		"run id":    func(x *CatchupCharge) { x.RunID = "run_cc_other" },
		"batch no":  func(x *CatchupCharge) { x.BatchNo = 2 },
		"tier":      func(x *CatchupCharge) { x.Tier = 2 },
		"input":     func(x *CatchupCharge) { x.Input = 49 },
		"output":    func(x *CatchupCharge) { x.Output = 21 },
	}
	for name, mutate := range mismatches {
		bad := c
		mutate(&bad)
		if err := withCatchupCommitTx(t, st, bad); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("%s commit err=%v, want %v", name, err, ErrCatchupDenied)
		}
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 1 {
		t.Fatalf("commit check wrote charges=%d", got)
	}

	for _, status := range []string{"error", "cancelled"} {
		gf := testCatchupGrant("grant_cc_"+status, "sess_cc_a")
		if err := st.PutCatchupGrant(ctx, gf); err != nil {
			t.Fatalf("PutCatchupGrant %s: %v", status, err)
		}
		cf := testCatchupCharge(gf, "op_"+status, "run_cc_"+status, 1, 1, 20, 10)
		if err := st.ReserveCatchup(ctx, cf); err != nil {
			t.Fatalf("ReserveCatchup %s: %v", status, err)
		}
		if err := st.RecordUsage(ctx, cf.SessionID, UsageAttempt{
			RunID: cf.RunID, Attempt: 1, Purpose: "rollup", Protocol: cf.Protocol, Status: status,
			Input: int64Ptr(20), Output: int64Ptr(10), CreatedAt: 1000,
		}); err != nil {
			t.Fatalf("RecordUsage %s: %v", status, err)
		}
		if err := withCatchupCommitTx(t, st, cf); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("%s usage commit err=%v, want %v", status, err, ErrCatchupDenied)
		}
	}

	gr := testCatchupGrant("grant_cc_rev", "sess_cc_a")
	if err := st.PutCatchupGrant(ctx, gr); err != nil {
		t.Fatalf("PutCatchupGrant revoked: %v", err)
	}
	cr := testCatchupCharge(gr, "op_rev", "run_cc_rev", 1, 1, 20, 10)
	if err := st.ReserveCatchup(ctx, cr); err != nil {
		t.Fatalf("ReserveCatchup revoked: %v", err)
	}
	recordCatchupSuccess(t, st, cr)
	if err := st.RevokeCatchupGrant(ctx, gr.SessionID, gr.ID); err != nil {
		t.Fatalf("RevokeCatchupGrant: %v", err)
	}
	if err := withCatchupCommitTx(t, st, cr); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("revoked commit err=%v, want %v", err, ErrCatchupDenied)
	}

	ge := testCatchupGrant("grant_cc_exp", "sess_cc_a")
	ge.ExpiresAt = time.Now().Add(300 * time.Millisecond).UnixMilli()
	if err := st.PutCatchupGrant(ctx, ge); err != nil {
		t.Fatalf("PutCatchupGrant short expiry: %v", err)
	}
	ce := testCatchupCharge(ge, "op_exp", "run_cc_exp", 1, 1, 20, 10)
	if err := st.ReserveCatchup(ctx, ce); err != nil {
		t.Fatalf("ReserveCatchup short expiry: %v", err)
	}
	recordCatchupSuccess(t, st, ce)
	time.Sleep(450 * time.Millisecond)
	if err := withCatchupCommitTx(t, st, ce); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("expired commit err=%v, want %v", err, ErrCatchupDenied)
	}
}

func TestCatchupCommitAllowsLastBatchWhenQuotaFullyExhausted(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cx")
	g := testCatchupGrant("grant_cx", "sess_cx")
	g.Calls = 1
	g.TotalInput = 40
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	c := testCatchupCharge(g, "op_x", "run_cx_1", 1, 2, 40, 30)
	if err := st.ReserveCatchup(ctx, c); err != nil {
		t.Fatalf("ReserveCatchup: %v", err)
	}
	recordCatchupSuccess(t, st, c)
	calls, input, err := st.CatchupBalance(ctx, g)
	if err != nil || calls != 0 || input != 0 {
		t.Fatalf("exhausted balance=(%d,%d) err=%v, want (0,0) nil", calls, input, err)
	}
	if err := withCatchupCommitTx(t, st, c); err != nil {
		t.Fatalf("last batch commit after exhaustion: %v", err)
	}
}

func TestCatchupBalanceAndCommitSurviveRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catchup_restart.db")
	st := openCatchupQuotaAt(t, dbPath)
	createCatchupSession(t, ctx, st, "sess_cr")
	g := testCatchupGrant("grant_cr", "sess_cr")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	c1 := testCatchupCharge(g, "op_cr", "run_cr_1", 1, 1, 40, 10)
	if err := st.ReserveCatchup(ctx, c1); err != nil {
		t.Fatalf("ReserveCatchup c1: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close first: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, _, err := reopened.CatchupBalance(ctx, g); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("restart pending balance err=%v, want %v", err, ErrCatchupDenied)
	}
	if err := withCatchupCommitTx(t, reopened, c1); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("restart pending commit err=%v, want %v", err, ErrCatchupDenied)
	}
	recordCatchupSuccess(t, reopened, c1)
	if err := withCatchupCommitTx(t, reopened, c1); err != nil {
		t.Fatalf("restart succeeded commit: %v", err)
	}
	calls, input, err := reopened.CatchupBalance(ctx, g)
	if err != nil || calls != 1 || input != 60 {
		t.Fatalf("restart balance=(%d,%d) err=%v, want (1,60) nil", calls, input, err)
	}
	c2 := testCatchupCharge(g, "op_cr", "run_cr_2", 2, 2, 60, 30)
	if err := reopened.ReserveCatchup(ctx, c2); err != nil {
		t.Fatalf("ReserveCatchup c2: %v", err)
	}
	recordCatchupSuccess(t, reopened, c2)
	if calls, input, err := reopened.CatchupBalance(ctx, g); err != nil || calls != 0 || input != 0 {
		t.Fatalf("exhausted balance=(%d,%d) err=%v, want (0,0) nil", calls, input, err)
	}
	if err := withCatchupCommitTx(t, reopened, c2); err != nil {
		t.Fatalf("exhausted commit: %v", err)
	}
}
