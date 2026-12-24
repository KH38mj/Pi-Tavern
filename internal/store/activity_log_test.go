package store

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func newActivityStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, ctx
}

func createActivitySession(t *testing.T, ctx context.Context, st *Store, id string) {
	t.Helper()
	if _, err := st.CreateSession(ctx, id, "card_activity", "合成活动会话", "", "{}"); err != nil {
		t.Fatalf("CreateSession %s: %v", id, err)
	}
}

func actAuthorize(sid, runID, op, call string) activity.Event {
	return activity.Event{
		SessionID: sid, RunID: runID, OperationID: op,
		Attempt: 1, CallID: call, TurnID: 42, CandidateID: "candA",
		SourceKind: activity.SourceTool, SourceVersion: "v1",
		PermissionClass: activity.PermissionWrite,
		Action:          activity.ActionAuthorize, ResultClass: activity.ResultAuthorized,
		ArgsDigest: "sha256:aa", StartedAt: 100,
	}
}

func actReturned(sid, runID, op, call string, seq int64) activity.Event {
	ev := actAuthorize(sid, runID, op, call)
	ev.Seq = seq
	ev.Action, ev.ResultClass = activity.ActionReturn, activity.ResultReturned
	ev.EndedAt = 150
	return ev
}

func actUsage(sid, runID, op string, seq int64) activity.Event {
	in, out := int64(12), int64(0)
	return activity.Event{
		SessionID: sid, RunID: runID, Seq: seq, OperationID: op,
		Attempt: 1, TurnID: 42, CandidateID: "candA",
		SourceKind: activity.SourceModel, SourceVersion: "v1",
		PermissionClass: activity.PermissionRead,
		Action:          activity.ActionUsageRecord, ResultClass: activity.ResultRecorded,
		Usage:     &activity.Usage{Class: activity.UsageExact, InputTokens: &in, OutputTokens: &out},
		StartedAt: 200, EndedAt: 210,
	}
}

func appendActivity(t *testing.T, ctx context.Context, st *Store, ev activity.Event) {
	t.Helper()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := appendActivityTx(ctx, tx, ev); err != nil {
		_ = tx.Rollback()
		t.Fatalf("appendActivityTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestActivityAppendAutoCursorRoundTripAndBoundedRead(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_act_a")
	createActivitySession(t, ctx, st, "s_act_b")

	appendActivity(t, ctx, st, actAuthorize("s_act_a", "run1", "op1", "c1")) // seq 0 -> 1
	started := actAuthorize("s_act_a", "run1", "op1", "c1")
	started.Seq, started.EndedAt = 2, 0
	started.Action, started.ResultClass = activity.ActionStart, activity.ResultRunning
	appendActivity(t, ctx, st, started)
	appendActivity(t, ctx, st, actReturned("s_act_a", "run1", "op1", "c1", 3))
	usage := actUsage("s_act_a", "run1", "op2", 0) // auto seq -> 4
	appendActivity(t, ctx, st, usage)
	appendActivity(t, ctx, st, actAuthorize("s_act_b", "run2", "op1", "c1"))

	got, err := st.ListActivity(ctx, "s_act_a", "run1", 0, 10)
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(got) != 4 || got[0].Seq != 1 || got[1].Seq != 2 || got[2].Seq != 3 || got[3].Seq != 4 {
		t.Fatalf("unexpected stream: %+v", got)
	}
	u := got[3]
	if u.Usage == nil || u.Usage.Class != activity.UsageExact || *u.Usage.InputTokens != 12 || *u.Usage.OutputTokens != 0 {
		t.Fatalf("usage pointers must round-trip explicitly: %+v", u.Usage)
	}
	if got[0].Usage != nil || got[0].ArgsDigest != "sha256:aa" || got[0].CandidateID != "candA" || got[0].TurnID != 42 {
		t.Fatalf("identity fields not preserved: %+v", got[0])
	}
	if _, err := activity.Replay(got); err != nil {
		t.Fatalf("stored stream must replay: %v", err)
	}
	page, err := st.ListActivity(ctx, "s_act_a", "run1", 1, 1)
	if err != nil || len(page) != 1 || page[0].Seq != 2 {
		t.Fatalf("cursor page = %+v err=%v", page, err)
	}
	other, err := st.ListActivity(ctx, "s_act_b", "run2", 0, 10)
	if err != nil || len(other) != 1 || other[0].SessionID != "s_act_b" {
		t.Fatalf("run/session scoping broken: %+v err=%v", other, err)
	}
	if _, err := st.ListActivity(ctx, "s_act_a", "run2", 0, 10); err != nil {
		t.Fatalf("unrelated run read: %v", err)
	}
	if _, err := st.ListActivity(ctx, "", "run1", 0, 10); !errors.Is(err, activity.ErrInvalidShape) {
		t.Fatalf("empty session must be rejected, got %v", err)
	}
	if _, err := st.ListActivity(ctx, "s_act_a", "run1", -1, 10); !errors.Is(err, activity.ErrInvalidShape) {
		t.Fatalf("negative cursor must be rejected, got %v", err)
	}
}

func TestActivityCursorDuplicateConflictAndGap(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_act_cur")
	first := actAuthorize("s_act_cur", "run_cur", "op1", "c1")
	first.Seq = 1
	appendActivity(t, ctx, st, first)

	// Identical replay at an existing cursor is idempotent.
	appendActivity(t, ctx, st, first)
	got, _ := st.ListActivity(ctx, "s_act_cur", "run_cur", 0, 10)
	if len(got) != 1 {
		t.Fatalf("duplicate replay grew log: %+v", got)
	}

	changed := first
	changed.ArgsDigest = "sha256:bb"
	tx, _ := st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, changed); !errors.Is(err, activity.ErrDuplicateConflict) {
		t.Fatalf("conflicting duplicate must reject, got %v", err)
	}
	_ = tx.Rollback()

	gap := actReturned("s_act_cur", "run_cur", "op1", "c1", 3)
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, gap); !errors.Is(err, activity.ErrCursorGap) {
		t.Fatalf("cursor gap must reject, got %v", err)
	}
	_ = tx.Rollback()

	newRunLate := actAuthorize("s_act_cur", "run_cur2", "op9", "c9")
	newRunLate.Seq = 2
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, newRunLate); !errors.Is(err, activity.ErrCursorGap) {
		t.Fatalf("new run must start at seq 1, got %v", err)
	}
	_ = tx.Rollback()

	badRef := actReturned("s_act_cur", "run_cur", "op1", "c1", 2)
	badRef.RelatedSeqs = []int64{1}
	badRef2 := actUsage("s_act_cur", "run_cur", "op2", 3)
	badRef2.RelatedSeqs = []int64{1, 2}
	appendActivity(t, ctx, st, badRef)
	appendActivity(t, ctx, st, badRef2)
	got, _ = st.ListActivity(ctx, "s_act_cur", "run_cur", 0, 10)
	if len(got) != 3 || len(got[2].RelatedSeqs) != 2 || got[2].RelatedSeqs[1] != 2 {
		t.Fatalf("related seqs not preserved: %+v", got)
	}
}

func TestActivityIdentityEphemeralCleanupAndNoRawPayload(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_act_id")
	createActivitySession(t, ctx, st, "s_act_other")
	appendActivity(t, ctx, st, actAuthorize("s_act_id", "run_id", "op1", "c1"))

	// Same run ID under another session is refused before any row is written.
	cross := actAuthorize("s_act_other", "run_id", "op2", "c1")
	tx, _ := st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, cross); !errors.Is(err, activity.ErrIdentityMismatch) {
		t.Fatalf("cross-session run must reject, got %v", err)
	}
	_ = tx.Rollback()

	// Operation IDs and turn/candidate identity are stable within a session.
	opConflict := actAuthorize("s_act_id", "run_other", "op1", "c1")
	opConflict.Seq = 1
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, opConflict); !errors.Is(err, activity.ErrIdentityMismatch) {
		t.Fatalf("operation owned by another run must reject, got %v", err)
	}
	_ = tx.Rollback()
	candConflict := actReturned("s_act_id", "run_id", "op1", "c1", 2)
	candConflict.CandidateID = "candB"
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, candConflict); !errors.Is(err, activity.ErrIdentityMismatch) {
		t.Fatalf("candidate identity change must reject, got %v", err)
	}
	_ = tx.Rollback()

	// Invalid/raw payload sentinels are rejected by event validation.
	raw := actAuthorize("s_act_id", "run_id", "op3", "raw body PRIVATE_BODY_SENTINEL")
	raw.Seq = 2
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, raw); !errors.Is(err, activity.ErrInvalidShape) {
		t.Fatalf("raw sentinel token must reject, got %v", err)
	}
	_ = tx.Rollback()

	// Ephemeral sessions are rejected and never persisted.
	if _, err := st.CreateEphemeralSession(ctx, "tmp_act", "card_activity", "合成卡", "无痕", "", "{}", ""); err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	eph := actAuthorize("tmp_act", "run_eph", "op1", "c1")
	tx, _ = st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, eph); !errors.Is(err, ErrActivityEphemeral) {
		t.Fatalf("ephemeral persist must reject, got %v", err)
	}
	_ = tx.Rollback()
	if list, err := st.ListActivity(ctx, "tmp_act", "run_eph", 0, 10); err != nil || len(list) != 0 {
		t.Fatalf("ephemeral list must be empty: %+v err=%v", list, err)
	}

	// Schema whitelist excludes raw args, result and chat body columns.
	rows, err := st.db.Query(`PRAGMA table_info(activity)`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	allowed := map[string]bool{"session_id": true, "run_id": true, "seq": true, "operation_id": true, "attempt": true, "call_id": true, "turn_id": true, "candidate_id": true, "grant_id": true, "source_kind": true, "source_version": true, "permission_class": true, "action": true, "result_class": true, "args_digest": true, "external_op_id": true, "usage_class": true, "input_tokens": true, "output_tokens": true, "cost_micros": true, "related_seqs_json": true, "started_at": true, "ended_at": true}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if !allowed[name] {
			t.Fatalf("unexpected activity column %q", name)
		}
	}
	_ = rows.Close()

	// Deleting the session removes its activity rows.
	if err := st.DeleteSession(ctx, "s_act_id"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity WHERE session_id IN ('s_act_id','tmp_act')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("activity rows survived delete: count=%d err=%v", count, err)
	}
}

func TestActivityBoundedReadRollbackAndTriggers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.db")
	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.db.Exec(activitySchema); err != nil {
		t.Fatalf("install schema: %v", err)
	}
	createActivitySession(t, ctx, st, "s_act_cap")
	createActivitySession(t, ctx, st, "s_act_other")

	// Rolled-back transaction leaves no row and no cursor consumption.
	tx, _ := st.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, actAuthorize("s_act_cap", "run_cap", "op0", "c0")); err != nil {
		t.Fatalf("append in tx: %v", err)
	}
	_ = tx.Rollback()
	if got, err := st.ListActivity(ctx, "s_act_cap", "run_cap", 0, 10); err != nil || len(got) != 0 {
		t.Fatalf("rollback leaked rows: %+v err=%v", got, err)
	}

	// Bulk auto-cursor append, then verify the read bound clamps large limits.
	tx, _ = st.db.BeginTx(ctx, nil)
	for i := 0; i < activityListMax+5; i++ {
		if err := appendActivityTx(ctx, tx, actAuthorize("s_act_cap", "run_cap", "op_bulk", "c"+itoaActivity(i))); err != nil {
			_ = tx.Rollback()
			t.Fatalf("bulk append %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit bulk: %v", err)
	}
	page, err := st.ListActivity(ctx, "s_act_cap", "run_cap", 0, 100000)
	if err != nil {
		t.Fatalf("bounded list: %v", err)
	}
	if len(page) != activityListMax || page[0].Seq != 1 || page[len(page)-1].Seq != int64(activityListMax) {
		t.Fatalf("bounded page len=%d first=%d last=%d", len(page), page[0].Seq, page[len(page)-1].Seq)
	}
	tail, err := st.ListActivity(ctx, "s_act_cap", "run_cap", int64(activityListMax), 0)
	if err != nil || len(tail) != 5 || tail[0].Seq != int64(activityListMax+1) {
		t.Fatalf("tail after cursor = %+v err=%v", tail, err)
	}

	// Database backstops: cross-session run and update/overwrite attempts abort.
	if _, err := st.db.Exec(`INSERT INTO activity (session_id, run_id, seq, operation_id, source_kind, source_version, permission_class, action, result_class, started_at) VALUES ('s_act_other','run_cap',1,'opx','tool','v1','write','execute.authorize','authorized',100)`); err == nil {
		t.Fatal("trigger must block cross-session run insert")
	}
	if _, err := st.db.Exec(`UPDATE activity SET result_class='failed' WHERE session_id='s_act_cap' AND run_id='run_cap' AND seq=1`); err == nil {
		t.Fatal("trigger must block mutating activity rows")
	}
	if _, err := st.db.Exec(`INSERT INTO activity (session_id, run_id, seq, operation_id, source_kind, source_version, permission_class, action, result_class, started_at) VALUES ('s_act_cap','run_cap',1,'opx','tool','v1','write','execute.authorize','authorized',100)`); err == nil {
		t.Fatal("primary key must block same-cursor overwrite")
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening (schema idempotent) keeps the committed stream readable.
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	if _, err := st2.db.Exec(activitySchema); err != nil {
		t.Fatalf("reinstall schema: %v", err)
	}
	after, err := st2.ListActivity(ctx, "s_act_cap", "run_cap", int64(activityListMax), 0)
	if err != nil || len(after) != 5 {
		t.Fatalf("reopen tail = %+v err=%v", after, err)
	}
	// Unknown session is rejected on write rather than creating dangling rows.
	tx, _ = st2.db.BeginTx(ctx, nil)
	if err := appendActivityTx(ctx, tx, actAuthorize("s_missing", "run_missing", "op1", "c1")); !errors.Is(err, activity.ErrIdentityMismatch) {
		t.Fatalf("missing session must reject, got %v", err)
	}
	_ = tx.Rollback()
}

func itoaActivity(i int) string { return strconv.Itoa(i) }

func TestActivityOpaqueLegacySessionKeys(t *testing.T) {
	st, ctx := newActivityStore(t)
	refs := map[string]bool{}
	for i, sid := range []string{"s_合成/旧档", "s_合成/旧档2", "sidref:legacy"} {
		createActivitySession(t, ctx, st, sid)
		ev := actAuthorize(sid, "run_legacy_"+strconv.Itoa(i), "legacy_op", "call")
		ev.Seq = 1
		appendActivity(t, ctx, st, ev)
		appendActivity(t, ctx, st, ev)
		out, err := st.ListActivity(ctx, sid, ev.RunID, 0, 10)
		if err != nil || len(out) != 1 || out[0].SessionID == sid || refs[out[0].SessionID] || out[0].Validate() != nil {
			t.Fatalf("legacy event projection %d: %v", i, err)
		}
		refs[out[0].SessionID] = true
		if other, err := st.ListActivity(ctx, out[0].SessionID, ev.RunID, 0, 1); err != nil || len(other) != 0 {
			t.Fatal("a projection is not the database key")
		}
	}
}
