package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openCatchupQuotaStore(t *testing.T) (*Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "catchup.db")
	st := openCatchupQuotaAt(t, dbPath)
	return st, dbPath
}

func openCatchupQuotaAt(t *testing.T, dbPath string) *Store {
	t.Helper()
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, schema := range []string{usageSchema, catchupQuotaSchema} {
		if _, err := st.db.Exec(schema); err != nil {
			t.Fatalf("install schema: %v", err)
		}
	}
	return st
}

func createCatchupSession(t *testing.T, ctx context.Context, st *Store, id string) {
	t.Helper()
	if _, err := st.CreateSession(ctx, id, "card_catchup", "合成追赶会话", "", "{}"); err != nil {
		t.Fatalf("CreateSession %s: %v", id, err)
	}
}

func testCatchupGrant(id, sid string) CatchupGrant {
	return CatchupGrant{
		ID: id, SessionID: sid, Scope: "scope-v1", Epoch: 1,
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Calls:     2, TotalInput: 100, BatchInput: 60, BatchOutput: 30,
	}
}

func testCatchupCharge(g CatchupGrant, op, run string, batch, tier, in, out int) CatchupCharge {
	return CatchupCharge{
		GrantID: g.ID, SessionID: g.SessionID, Scope: g.Scope, OperationID: op,
		RunID: run, Protocol: "pi", Epoch: g.Epoch, BatchNo: batch, Tier: tier,
		Input: in, Output: out,
	}
}

func catchupScalar(t *testing.T, st *Store, query string, args ...any) int64 {
	t.Helper()
	var v int64
	if err := st.db.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return v
}

func TestCatchupQuotaReserveChargesAndTracksPendingUsage(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cq_ok")
	g := testCatchupGrant("grant_cq_ok", "sess_cq_ok")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	c1 := testCatchupCharge(g, "op_1", "run_cq_1", 1, 1, 50, 20)
	if err := st.ReserveCatchup(ctx, c1); err != nil {
		t.Fatalf("ReserveCatchup batch1: %v", err)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("calls_used=%d, want 1", got)
	}
	if got := catchupScalar(t, st, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 50 {
		t.Fatalf("input_used=%d, want 50", got)
	}
	var purpose, protocol, status string
	var input int64
	if err := st.db.QueryRow(`SELECT purpose, protocol, status, input_tokens FROM usage_attempts WHERE session_id=? AND run_id=? AND attempt=1`,
		g.SessionID, c1.RunID).Scan(&purpose, &protocol, &status, &input); err != nil {
		t.Fatalf("usage attempt lookup: %v", err)
	}
	if purpose != "rollup" || protocol != "pi" || status != "pending" || input != 50 {
		t.Fatalf("usage attempt = %s/%s/%s/%d", purpose, protocol, status, input)
	}
	// An unresolved pending batch under the same grant blocks further sends.
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_1", "run_cq_2", 2, 1, 10, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("pending block err=%v, want %v", err, ErrCatchupDenied)
	}
	if err := st.RecordUsage(ctx, g.SessionID, UsageAttempt{
		RunID: c1.RunID, Attempt: 1, Purpose: "rollup", Protocol: "pi", Status: "success",
		Input: int64Ptr(50), Output: int64Ptr(10), CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("RecordUsage terminal: %v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_1", "run_cq_2", 2, 2, 40, 25)); err != nil {
		t.Fatalf("ReserveCatchup batch2: %v", err)
	}
	// Total input would exceed the grant; nothing may be half-written.
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_1", "run_cq_3", 3, 1, 20, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("over total input err=%v, want %v", err, ErrCatchupDenied)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 2 {
		t.Fatalf("calls_used=%d, want 2", got)
	}
	if got := catchupScalar(t, st, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 90 {
		t.Fatalf("input_used=%d, want 90", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 2 {
		t.Fatalf("charges=%d, want 2", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM usage_attempts WHERE session_id=?`, g.SessionID); got != 2 {
		t.Fatalf("usage attempts=%d, want 2", got)
	}
}

func TestCatchupQuotaRejectsReplayExpiredRevokedScopeEpochAndCrossSession(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cq_a")
	createCatchupSession(t, ctx, st, "sess_cq_b")
	g := testCatchupGrant("grant_cq_a", "sess_cq_a")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	base := testCatchupCharge(g, "op_r", "run_r1", 1, 1, 10, 10)
	if err := st.ReserveCatchup(ctx, base); err != nil {
		t.Fatalf("ReserveCatchup base: %v", err)
	}
	// Exact replay and same-batch different params are both rejected.
	if err := st.ReserveCatchup(ctx, base); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("replay err=%v", err)
	}
	replay := base
	replay.RunID = "run_r2"
	replay.Input = 11
	if err := st.ReserveCatchup(ctx, replay); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("same batch replay err=%v", err)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 1 {
		t.Fatalf("charges after replay=%d, want 1", got)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("calls_used after replay=%d, want 1", got)
	}
	cases := []struct {
		name string
		mut  func(*CatchupCharge)
	}{
		{"scope changed", func(c *CatchupCharge) { c.OperationID = "op_scope"; c.BatchNo = 2; c.Scope = "scope-v2" }},
		{"epoch changed", func(c *CatchupCharge) { c.OperationID = "op_epoch"; c.BatchNo = 2; c.Epoch = 2 }},
		{"batch input over", func(c *CatchupCharge) { c.OperationID = "op_bin"; c.BatchNo = 2; c.Input = 61 }},
		{"batch output over", func(c *CatchupCharge) { c.OperationID = "op_bout"; c.BatchNo = 2; c.Output = 31 }},
		{"cross session", func(c *CatchupCharge) { c.OperationID = "op_cross"; c.BatchNo = 2; c.SessionID = "sess_cq_b" }},
	}
	for _, tc := range cases {
		c := base
		c.OperationID = "op_other"
		c.RunID = "run_other_" + tc.name
		tc.mut(&c)
		if err := st.ReserveCatchup(ctx, c); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("%s: err=%v, want %v", tc.name, err, ErrCatchupDenied)
		}
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 1 {
		t.Fatalf("rejected reservations wrote charges: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("rejected reservations changed calls_used: %d", got)
	}

	expired := g
	expired.ID = "grant_cq_expired"
	expired.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
	if err := st.PutCatchupGrant(ctx, expired); err != nil {
		t.Fatalf("PutCatchupGrant expired row: %v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(expired, "op_exp", "run_exp", 1, 1, 10, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("expired grant err=%v", err)
	}

	revoked := g
	revoked.ID = "grant_cq_revoked"
	if err := st.PutCatchupGrant(ctx, revoked); err != nil {
		t.Fatalf("PutCatchupGrant revoked row: %v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, revoked.SessionID, revoked.ID); err != nil {
		t.Fatalf("RevokeCatchupGrant: %v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(revoked, "op_rev", "run_rev", 1, 1, 10, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("revoked grant err=%v", err)
	}
}

func TestCatchupQuotaPutNeverOverwritesUsedOrRevokedGrant(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cq_put")
	g := testCatchupGrant("grant_cq_put", "sess_cq_put")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("identical unused replay: %v", err)
	}
	changed := g
	changed.Calls = 9
	if err := st.PutCatchupGrant(ctx, changed); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("changed unused put err=%v", err)
	}
	if got := catchupScalar(t, st, `SELECT calls FROM catchup_grants WHERE id=?`, g.ID); got != 2 {
		t.Fatalf("calls mutated to %d", got)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_p", "run_p1", 1, 1, 10, 10)); err != nil {
		t.Fatalf("ReserveCatchup: %v", err)
	}
	if err := st.PutCatchupGrant(ctx, g); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("used put err=%v", err)
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("used grant overwritten: calls_used=%d", got)
	}
	// SQL-level guard rejects quota resets or widening after use.
	if _, err := st.db.Exec(`UPDATE catchup_grants SET calls_used=0 WHERE id=?`, g.ID); err == nil {
		t.Fatal("direct quota reset was accepted")
	}
	if _, err := st.db.Exec(`UPDATE catchup_grants SET calls=99 WHERE id=?`, g.ID); err == nil {
		t.Fatal("direct quota widening was accepted")
	}
	if err := st.RevokeCatchupGrant(ctx, g.SessionID, g.ID); err != nil {
		t.Fatalf("RevokeCatchupGrant: %v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, g.SessionID, g.ID); err != nil {
		t.Fatalf("idempotent revoke: %v", err)
	}
	if err := st.PutCatchupGrant(ctx, g); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("revoked put err=%v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, "other_sess", g.ID); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("cross-session revoke err=%v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, g.SessionID, "missing_grant"); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("missing revoke err=%v", err)
	}
}

func TestCatchupQuotaRefusesEphemeralSessions(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	g := testCatchupGrant("grant_cq_eph", "ephemeral_sess_cq")
	if err := st.PutCatchupGrant(ctx, g); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("PutCatchupGrant ephemeral err=%v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_e", "run_e", 1, 1, 10, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("ReserveCatchup ephemeral err=%v", err)
	}
	if err := st.RevokeCatchupGrant(ctx, g.SessionID, g.ID); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("RevokeCatchupGrant ephemeral err=%v", err)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_grants WHERE session_id=?`, g.SessionID); got != 0 {
		t.Fatalf("ephemeral grant rows=%d, want 0", got)
	}
}

func TestCatchupQuotaPendingSurvivesReopenWithoutResettingMeter(t *testing.T) {
	ctx := context.Background()
	st1, dbPath := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st1, "sess_cq_reopen")
	g := testCatchupGrant("grant_cq_reopen", "sess_cq_reopen")
	if err := st1.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	if err := st1.ReserveCatchup(ctx, testCatchupCharge(g, "op_ro", "run_ro1", 1, 1, 40, 10)); err != nil {
		t.Fatalf("ReserveCatchup: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openCatchupQuotaAt(t, dbPath)
	if got := catchupScalar(t, st2, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("calls_used after reopen=%d, want 1", got)
	}
	if got := catchupScalar(t, st2, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 40 {
		t.Fatalf("input_used after reopen=%d, want 40", got)
	}
	if got := catchupScalar(t, st2, `SELECT COUNT(1) FROM usage_attempts WHERE run_id='run_ro1' AND status='pending'`); got != 1 {
		t.Fatalf("pending attempts after reopen=%d, want 1", got)
	}
	// Unknown pending stays occupied and blocks retry under the same grant.
	if err := st2.ReserveCatchup(ctx, testCatchupCharge(g, "op_ro", "run_ro2", 2, 1, 10, 10)); !errors.Is(err, ErrCatchupDenied) {
		t.Fatalf("post-reopen retry err=%v", err)
	}
	if got := catchupScalar(t, st2, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("calls_used after blocked retry=%d, want 1", got)
	}
	// A fresh explicit grant for the session may reserve independently.
	fresh := testCatchupGrant("grant_cq_fresh", "sess_cq_reopen")
	if err := st2.PutCatchupGrant(ctx, fresh); err != nil {
		t.Fatalf("PutCatchupGrant fresh: %v", err)
	}
	if err := st2.ReserveCatchup(ctx, testCatchupCharge(fresh, "op_ro_fresh", "run_ro3", 1, 1, 10, 10)); err != nil {
		t.Fatalf("fresh grant reserve: %v", err)
	}
}

func TestCatchupQuotaTwoConnectionsRaceForLastSlot(t *testing.T) {
	ctx := context.Background()
	st1, dbPath := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st1, "sess_cq_race")
	g := testCatchupGrant("grant_cq_race", "sess_cq_race")
	g.Calls = 1
	g.TotalInput = 40
	if err := st1.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	st2 := openCatchupQuotaAt(t, dbPath)
	charges := []CatchupCharge{
		testCatchupCharge(g, "op_a", "run_race_a", 1, 1, 30, 10),
		testCatchupCharge(g, "op_b", "run_race_b", 1, 1, 30, 10),
	}
	stores := []*Store{st1, st2}
	results := make([]error, len(charges))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range charges {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = stores[i].ReserveCatchup(ctx, charges[i])
		}(i)
	}
	close(start)
	wg.Wait()
	success, denied := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrCatchupDenied):
			denied++
		default:
			t.Fatalf("unexpected race error: %v", err)
		}
	}
	if success != 1 || denied != 1 {
		t.Fatalf("race success=%d denied=%d, want 1/1", success, denied)
	}
	if got := catchupScalar(t, st1, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("calls_used=%d, want 1", got)
	}
	if got := catchupScalar(t, st1, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 1 {
		t.Fatalf("charges=%d, want 1", got)
	}
	if got := catchupScalar(t, st1, `SELECT COUNT(1) FROM usage_attempts WHERE session_id=?`, g.SessionID); got != 1 {
		t.Fatalf("usage attempts=%d, want 1", got)
	}
}

func TestCatchupQuotaTwoConnectionsRaceForInputQuota(t *testing.T) {
	ctx := context.Background()
	st1, dbPath := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st1, "sess_cq_input_race")
	g := testCatchupGrant("grant_cq_input_race", "sess_cq_input_race")
	g.TotalInput = 40
	if err := st1.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	st2 := openCatchupQuotaAt(t, dbPath)
	charges := []CatchupCharge{
		testCatchupCharge(g, "op_ia", "run_ia", 1, 1, 30, 10),
		testCatchupCharge(g, "op_ib", "run_ib", 2, 1, 30, 10),
	}
	stores := []*Store{st1, st2}
	results := make([]error, len(charges))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range charges {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = stores[i].ReserveCatchup(ctx, charges[i])
		}(i)
	}
	close(start)
	wg.Wait()
	success, denied := 0, 0
	for _, err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, ErrCatchupDenied) {
			denied++
		} else {
			t.Fatalf("unexpected race error: %v", err)
		}
	}
	if success != 1 || denied != 1 {
		t.Fatalf("input race success=%d denied=%d, want 1/1", success, denied)
	}
	if got := catchupScalar(t, st1, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 30 {
		t.Fatalf("input_used=%d, want 30", got)
	}
	if got := catchupScalar(t, st1, `SELECT COUNT(1) FROM usage_attempts WHERE session_id=?`, g.SessionID); got != 1 {
		t.Fatalf("usage attempts=%d, want 1", got)
	}
}

func TestCatchupQuotaFaultInjectionRollsBackWholeReservation(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cq_fault")
	g := testCatchupGrant("grant_cq_fault", "sess_cq_fault")
	if err := st.PutCatchupGrant(ctx, g); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_cq_usage BEFORE INSERT ON usage_attempts WHEN NEW.run_id='run_fault' BEGIN SELECT RAISE(ABORT,'injected usage failure'); END`); err != nil {
		t.Fatalf("install usage fault: %v", err)
	}
	first := testCatchupCharge(g, "op_fault", "run_fault", 1, 1, 20, 10)
	if err := st.ReserveCatchup(ctx, first); err == nil {
		t.Fatal("usage insert fault was swallowed")
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 0 {
		t.Fatalf("rollback missed calls_used: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 0 {
		t.Fatalf("rollback missed input_used: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM catchup_charges WHERE grant_id=?`, g.ID); got != 0 {
		t.Fatalf("rollback missed charge row: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM usage_attempts WHERE run_id='run_fault'`); got != 0 {
		t.Fatalf("rollback missed usage row: %d", got)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_cq_usage`); err != nil {
		t.Fatalf("drop usage fault: %v", err)
	}
	if err := st.ReserveCatchup(ctx, first); err != nil {
		t.Fatalf("retry after fault cleared: %v", err)
	}
	if err := st.RecordUsage(ctx, g.SessionID, UsageAttempt{
		RunID: first.RunID, Attempt: 1, Purpose: "rollup", Protocol: "pi", Status: "success",
		Input: int64Ptr(20), Output: int64Ptr(10), CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("RecordUsage terminal: %v", err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_cq_charge BEFORE INSERT ON catchup_charges WHEN NEW.operation_id='op_fault2' BEGIN SELECT RAISE(ABORT,'injected charge failure'); END`); err != nil {
		t.Fatalf("install charge fault: %v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(g, "op_fault2", "run_fault2", 2, 1, 15, 10)); err == nil {
		t.Fatal("charge insert fault was swallowed")
	}
	if got := catchupScalar(t, st, `SELECT calls_used FROM catchup_grants WHERE id=?`, g.ID); got != 1 {
		t.Fatalf("charge fault changed calls_used: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT input_used FROM catchup_grants WHERE id=?`, g.ID); got != 20 {
		t.Fatalf("charge fault changed input_used: %d", got)
	}
	if got := catchupScalar(t, st, `SELECT COUNT(1) FROM usage_attempts WHERE run_id='run_fault2'`); got != 0 {
		t.Fatalf("charge fault leaked usage row: %d", got)
	}
}

func TestCatchupQuotaDeleteSessionCleansGrantsChargesAndUsage(t *testing.T) {
	ctx := context.Background()
	st, _ := openCatchupQuotaStore(t)
	createCatchupSession(t, ctx, st, "sess_cq_del_a")
	createCatchupSession(t, ctx, st, "sess_cq_del_b")
	ga := testCatchupGrant("grant_del_a", "sess_cq_del_a")
	gb := testCatchupGrant("grant_del_b", "sess_cq_del_b")
	for _, g := range []CatchupGrant{ga, gb} {
		if err := st.PutCatchupGrant(ctx, g); err != nil {
			t.Fatalf("PutCatchupGrant %s: %v", g.ID, err)
		}
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(ga, "op_del", "run_del_a", 1, 1, 10, 10)); err != nil {
		t.Fatalf("ReserveCatchup a: %v", err)
	}
	if err := st.ReserveCatchup(ctx, testCatchupCharge(gb, "op_del", "run_del_b", 1, 1, 10, 10)); err != nil {
		t.Fatalf("ReserveCatchup b: %v", err)
	}
	if err := st.DeleteSession(ctx, "sess_cq_del_a"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	for _, q := range []string{
		`SELECT COUNT(1) FROM catchup_grants WHERE session_id='sess_cq_del_a'`,
		`SELECT COUNT(1) FROM catchup_charges WHERE session_id='sess_cq_del_a'`,
		`SELECT COUNT(1) FROM usage_attempts WHERE session_id='sess_cq_del_a'`,
	} {
		if got := catchupScalar(t, st, q); got != 0 {
			t.Fatalf("deleted session rows remain (%s): %d", q, got)
		}
	}
	for _, q := range []string{
		`SELECT COUNT(1) FROM catchup_grants WHERE session_id='sess_cq_del_b'`,
		`SELECT COUNT(1) FROM catchup_charges WHERE session_id='sess_cq_del_b'`,
		`SELECT COUNT(1) FROM usage_attempts WHERE session_id='sess_cq_del_b'`,
	} {
		if got := catchupScalar(t, st, q); got != 1 {
			t.Fatalf("unrelated session rows changed (%s): %d", q, got)
		}
	}
}
