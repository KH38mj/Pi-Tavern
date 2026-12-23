package store

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/meter"
)

func newUsageStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.db.Exec(usageSchema); err != nil {
		t.Fatalf("install usageSchema: %v", err)
	}
	return st, ctx
}

func createUsageSession(t *testing.T, ctx context.Context, st *Store, id string) {
	t.Helper()
	if _, err := st.CreateSession(ctx, id, "card_usage", "合成用量会话", "", "{}"); err != nil {
		t.Fatalf("CreateSession %s: %v", id, err)
	}
}

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }

func baseUsage(runID string) UsageAttempt {
	return UsageAttempt{
		RunID:     runID,
		Attempt:   1,
		Purpose:   "main",
		Protocol:  "pi",
		Status:    "success",
		CreatedAt: 1000,
	}
}

func TestUsageRecordListRoundTripAndJSONShape(t *testing.T) {
	st, ctx := newUsageStore(t)
	createUsageSession(t, ctx, st, "s_usage_roundtrip")

	a := UsageAttempt{
		RunID:        "run_roundtrip",
		Attempt:      1,
		Purpose:      "retry",
		Protocol:     "gemini",
		Status:       "success",
		Usage:        meter.Usage{Input: int64Ptr(0), Write: int64Ptr(12), Output: int64Ptr(34)},
		CostUSD:      float64Ptr(0),
		PriceVersion: "v-test-1",
		CreatedAt:    1700000000123,
		Window:       8192,
		Estimate:     1200,
		Reserve:      512,
		Recalls:      []RecallRef{{ID: 7, Reason: "phrase"}, {ID: 9, Reason: "term"}},
	}
	if err := st.RecordUsage(ctx, "s_usage_roundtrip", a); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	got, err := st.ListUsage(ctx, "s_usage_roundtrip", 10)
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len=%d, want 1", len(got))
	}
	item := got[0]
	if item.RunID != "run_roundtrip" || item.Attempt != 1 || item.Purpose != "retry" ||
		item.Protocol != "gemini" || item.Status != "success" || item.PriceVersion != "v-test-1" ||
		item.CreatedAt != 1700000000123 || item.Window != 8192 || item.Estimate != 1200 || item.Reserve != 512 {
		t.Fatalf("unexpected roundtrip fields: %+v", item)
	}
	if item.Input == nil || *item.Input != 0 {
		t.Fatalf("zero input must stay reported as 0, got %v", item.Input)
	}
	if item.Read != nil {
		t.Fatalf("unreported read must stay nil, got %d", *item.Read)
	}
	if item.Write == nil || *item.Write != 12 || item.Output == nil || *item.Output != 34 {
		t.Fatalf("unexpected write/output: %+v", item.Usage)
	}
	if item.CostUSD == nil || *item.CostUSD != 0 {
		t.Fatalf("zero cost must stay reported as 0, got %v", item.CostUSD)
	}
	if len(item.Recalls) != 2 || item.Recalls[0] != (RecallRef{ID: 7, Reason: "phrase"}) || item.Recalls[1] != (RecallRef{ID: 9, Reason: "term"}) {
		t.Fatalf("unexpected recalls: %+v", item.Recalls)
	}

	// Unknown fields stay null/empty, never zero-filled.
	unknown := baseUsage("run_unknown")
	unknown.CreatedAt = 2000000000000
	if err := st.RecordUsage(ctx, "s_usage_roundtrip", unknown); err != nil {
		t.Fatalf("RecordUsage unknown: %v", err)
	}
	got, err = st.ListUsage(ctx, "s_usage_roundtrip", 10)
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(got) != 2 || got[0].RunID != "run_unknown" {
		t.Fatalf("newest first ordering broken: %+v", got)
	}
	u := got[0]
	if u.Input != nil || u.Read != nil || u.Write != nil || u.Output != nil {
		t.Fatalf("unknown counters must stay nil: %+v", u.Usage)
	}
	if u.CostUSD != nil || u.PriceVersion != "" {
		t.Fatalf("unknown price must stay nil/empty: %+v", u)
	}
	if u.Recalls == nil || len(u.Recalls) != 0 {
		t.Fatalf("recalls must be empty array, got %#v", u.Recalls)
	}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"runId", "attempt", "purpose", "protocol", "status", "costUsd", "priceVersion", "createdAt", "window", "estimate", "reserve", "recalls"} {
		if _, ok := obj[key]; !ok {
			t.Fatalf("json missing %q: %s", key, raw)
		}
	}
	for _, key := range []string{"input", "read", "write", "output", "costUsd"} {
		if obj[key] != nil {
			t.Fatalf("json %q must be null, got %v (%s)", key, obj[key], raw)
		}
	}
	if _, ok := obj["content"]; ok {
		t.Fatalf("usage ledger must not store content: %s", raw)
	}

	// Raw storage distinguishes reported zero from unknown NULL.
	var inputNull, outputNull bool
	if err := st.db.QueryRow(`SELECT input_tokens IS NULL, output_tokens IS NULL FROM usage_attempts WHERE session_id=? AND run_id=?`, "s_usage_roundtrip", "run_unknown").Scan(&inputNull, &outputNull); err != nil {
		t.Fatalf("raw query: %v", err)
	}
	if !inputNull || !outputNull {
		t.Fatalf("unknown counters stored as non-NULL: inputNull=%v outputNull=%v", inputNull, outputNull)
	}
}

func TestUsagePendingToTerminalAndTerminalImmutable(t *testing.T) {
	st, ctx := newUsageStore(t)
	createUsageSession(t, ctx, st, "s_usage_term")

	pending := UsageAttempt{
		RunID:     "run_term",
		Attempt:   1,
		Purpose:   "main",
		Protocol:  "pi",
		Status:    "pending",
		CreatedAt: 1111,
		Window:    8192,
		Estimate:  100,
		Reserve:   200,
		Recalls:   []RecallRef{{ID: 3, Reason: "phrase"}},
	}
	if err := st.RecordUsage(ctx, "s_usage_term", pending); err != nil {
		t.Fatalf("RecordUsage pending: %v", err)
	}

	// Pending refresh updates the snapshot while keeping the original creation time.
	refresh := pending
	refresh.CreatedAt = 1500
	refresh.Estimate = 120
	if err := st.RecordUsage(ctx, "s_usage_term", refresh); err != nil {
		t.Fatalf("RecordUsage pending refresh: %v", err)
	}

	if err := st.RecordUsage(ctx, "s_usage_term", UsageAttempt{
		RunID: "run_term", Attempt: 1, Purpose: "tool", Protocol: "pi", Status: "pending", CreatedAt: 1600,
	}); err == nil {
		t.Fatal("pending attempt changing purpose must be rejected")
	}
	if err := st.RecordUsage(ctx, "s_usage_term", UsageAttempt{
		RunID: "run_term", Attempt: 1, Purpose: "main", Protocol: "chat", Status: "pending", CreatedAt: 1600,
	}); err == nil {
		t.Fatal("pending attempt changing protocol must be rejected")
	}

	success := UsageAttempt{
		RunID:        "run_term",
		Attempt:      1,
		Purpose:      "main",
		Protocol:     "pi",
		Status:       "success",
		Usage:        meter.Usage{Read: int64Ptr(10), Output: int64Ptr(20)},
		CostUSD:      float64Ptr(0.5),
		PriceVersion: "p1",
		CreatedAt:    2222,
	}
	if err := st.RecordUsage(ctx, "s_usage_term", success); err != nil {
		t.Fatalf("RecordUsage success: %v", err)
	}
	got, err := st.ListUsage(ctx, "s_usage_term", 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("ListUsage: %v len=%d", err, len(got))
	}
	item := got[0]
	if item.Status != "success" || item.CreatedAt != 1111 || item.Estimate != 120 || item.Window != 8192 ||
		item.Reserve != 200 || len(item.Recalls) != 1 || item.Recalls[0].ID != 3 {
		t.Fatalf("pending fields must carry into terminal: %+v", item)
	}
	if item.Read == nil || *item.Read != 10 || item.Output == nil || *item.Output != 20 || item.Input != nil {
		t.Fatalf("unexpected usage after transition: %+v", item.Usage)
	}
	if item.CostUSD == nil || *item.CostUSD != 0.5 || item.PriceVersion != "p1" {
		t.Fatalf("unexpected cost after transition: %+v", item)
	}

	// Replaying the identical terminal record is idempotent.
	if err := st.RecordUsage(ctx, "s_usage_term", success); err != nil {
		t.Fatalf("idempotent terminal replay rejected: %v", err)
	}
	// A terminal record must not be rewritten by another status or changed fields.
	asError := success
	asError.Status = "error"
	if err := st.RecordUsage(ctx, "s_usage_term", asError); err == nil {
		t.Fatal("terminal status rewrite must be rejected")
	}
	changed := success
	changed.Output = int64Ptr(21)
	if err := st.RecordUsage(ctx, "s_usage_term", changed); err == nil {
		t.Fatal("terminal counter rewrite must be rejected")
	}
	repending := success
	repending.Status = "pending"
	if err := st.RecordUsage(ctx, "s_usage_term", repending); err == nil {
		t.Fatal("terminal to pending must be rejected")
	}

	after, err := st.ListUsage(ctx, "s_usage_term", 10)
	if err != nil || len(after) != 1 {
		t.Fatalf("ListUsage after rejects: %v len=%d", err, len(after))
	}
	if after[0].Status != "success" || after[0].Output == nil || *after[0].Output != 20 {
		t.Fatalf("terminal row mutated after rejected writes: %+v", after[0])
	}

	// SQLite guards the same invariants for direct writers.
	if _, err := st.db.Exec(`UPDATE usage_attempts SET status='error' WHERE session_id=? AND run_id=?`, "s_usage_term", "run_term"); err == nil {
		t.Fatal("trigger must block direct terminal update")
	}
	if _, err := st.db.Exec(`INSERT OR REPLACE INTO usage_attempts (session_id, run_id, attempt, purpose, protocol, status, created_at) VALUES (?,?,?,?,?,?,?)`,
		"s_usage_term", "run_term", 1, "main", "pi", "error", 3000); err == nil {
		t.Fatal("trigger must block replacing a terminal row")
	}
}

func TestUsageRejectsInvalidAndCrossSession(t *testing.T) {
	st, ctx := newUsageStore(t)
	createUsageSession(t, ctx, st, "s_usage_valid")
	createUsageSession(t, ctx, st, "s_usage_other")

	bad := []struct {
		name      string
		sessionID string
		mutate    func(*UsageAttempt)
	}{
		{"empty-session", "", func(*UsageAttempt) {}},
		{"empty-run", "s_usage_valid", func(a *UsageAttempt) { a.RunID = "  " }},
		{"attempt-zero", "s_usage_valid", func(a *UsageAttempt) { a.Attempt = 0 }},
		{"attempt-negative", "s_usage_valid", func(a *UsageAttempt) { a.Attempt = -1 }},
		{"purpose-unknown", "s_usage_valid", func(a *UsageAttempt) { a.Purpose = "summary" }},
		{"protocol-unknown", "s_usage_valid", func(a *UsageAttempt) { a.Protocol = "anthropic" }},
		{"status-unknown", "s_usage_valid", func(a *UsageAttempt) { a.Status = "done" }},
		{"input-negative", "s_usage_valid", func(a *UsageAttempt) { a.Input = int64Ptr(-1) }},
		{"read-negative", "s_usage_valid", func(a *UsageAttempt) { a.Read = int64Ptr(-2) }},
		{"write-negative", "s_usage_valid", func(a *UsageAttempt) { a.Write = int64Ptr(-3) }},
		{"output-negative", "s_usage_valid", func(a *UsageAttempt) { a.Output = int64Ptr(-4) }},
		{"cost-negative", "s_usage_valid", func(a *UsageAttempt) { a.CostUSD = float64Ptr(-0.1) }},
		{"cost-nan", "s_usage_valid", func(a *UsageAttempt) { a.CostUSD = float64Ptr(math.NaN()) }},
		{"cost-inf", "s_usage_valid", func(a *UsageAttempt) { a.CostUSD = float64Ptr(math.Inf(1)) }},
		{"created-negative", "s_usage_valid", func(a *UsageAttempt) { a.CreatedAt = -1 }},
		{"window-negative", "s_usage_valid", func(a *UsageAttempt) { a.Window = -1 }},
		{"estimate-negative", "s_usage_valid", func(a *UsageAttempt) { a.Estimate = -1 }},
		{"reserve-negative", "s_usage_valid", func(a *UsageAttempt) { a.Reserve = -1 }},
		{"recall-negative", "s_usage_valid", func(a *UsageAttempt) { a.Recalls = []RecallRef{{ID: -1, Reason: "x"}} }},
	}
	for i, tc := range bad {
		a := baseUsage("bad_run")
		a.CreatedAt = 1000 + int64(i)
		tc.mutate(&a)
		if err := st.RecordUsage(ctx, tc.sessionID, a); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
	rows, err := st.ListUsage(ctx, "s_usage_valid", 50)
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("invalid writes leaked %d rows", len(rows))
	}

	if err := st.RecordUsage(ctx, "s_usage_valid", baseUsage("run_shared")); err != nil {
		t.Fatalf("RecordUsage valid: %v", err)
	}
	if err := st.RecordUsage(ctx, "s_usage_other", baseUsage("run_shared")); err == nil {
		t.Fatal("same runId in another session must be rejected")
	}
	nextAttempt := baseUsage("run_shared")
	nextAttempt.Attempt = 2
	if err := st.RecordUsage(ctx, "s_usage_other", nextAttempt); err == nil {
		t.Fatal("another attempt of a cross-session runId must be rejected")
	}
	if err := st.RecordUsage(ctx, "s_usage_valid", nextAttempt); err != nil {
		t.Fatalf("same-session next attempt: %v", err)
	}
	other, err := st.ListUsage(ctx, "s_usage_other", 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("cross-session rows leaked: %v len=%d", err, len(other))
	}
}

func TestUsageEphemeralNotPersistedAndDeleteCleanup(t *testing.T) {
	st, ctx := newUsageStore(t)
	if _, err := st.CreateEphemeralSession(ctx, "tmp_usage", "card_usage", "合成卡", "无痕", "", "{}", ""); err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	if err := st.RecordUsage(ctx, "tmp_usage", baseUsage("run_eph")); err != nil {
		t.Fatalf("ephemeral RecordUsage must be no-op nil: %v", err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM usage_attempts`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("ephemeral usage persisted %d rows", count)
	}
	eph, err := st.ListUsage(ctx, "tmp_usage", 10)
	if err != nil || len(eph) != 0 {
		t.Fatalf("ephemeral ListUsage: %v len=%d", err, len(eph))
	}

	createUsageSession(t, ctx, st, "s_usage_del")
	createUsageSession(t, ctx, st, "s_usage_keep")
	if err := st.RecordUsage(ctx, "s_usage_del", baseUsage("run_del_1")); err != nil {
		t.Fatalf("record del 1: %v", err)
	}
	second := baseUsage("run_del_1")
	second.Attempt = 2
	if err := st.RecordUsage(ctx, "s_usage_del", second); err != nil {
		t.Fatalf("record del 2: %v", err)
	}
	if err := st.RecordUsage(ctx, "s_usage_keep", baseUsage("run_keep")); err != nil {
		t.Fatalf("record keep: %v", err)
	}
	if err := st.DeleteSession(ctx, "s_usage_del"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM usage_attempts WHERE session_id='s_usage_del'`).Scan(&count); err != nil {
		t.Fatalf("count deleted: %v", err)
	}
	if count != 0 {
		t.Fatalf("deleted session left %d usage rows", count)
	}
	kept, err := st.ListUsage(ctx, "s_usage_keep", 10)
	if err != nil || len(kept) != 1 || kept[0].RunID != "run_keep" {
		t.Fatalf("other session usage affected: %v %+v", err, kept)
	}
}

func TestUsageOrderingLimitAndReopenPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.db")
	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.db.Exec(usageSchema); err != nil {
		t.Fatalf("install usageSchema: %v", err)
	}
	createUsageSession(t, ctx, st, "s_usage_persist")

	for i, run := range []struct {
		id        string
		createdAt int64
	}{
		{"run_old", 1000},
		{"run_tie_a", 2000},
		{"run_tie_b", 2000},
		{"run_new", 3000},
	} {
		a := baseUsage(run.id)
		a.CreatedAt = run.createdAt
		a.Output = int64Ptr(int64(i + 1))
		if err := st.RecordUsage(ctx, "s_usage_persist", a); err != nil {
			t.Fatalf("RecordUsage %s: %v", run.id, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if _, err := st2.db.Exec(usageSchema); err != nil {
		t.Fatalf("reinstall usageSchema must be idempotent: %v", err)
	}
	got, err := st2.ListUsage(ctx, "s_usage_persist", 10)
	if err != nil {
		t.Fatalf("ListUsage after reopen: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len=%d, want 4", len(got))
	}
	wantOrder := []string{"run_new", "run_tie_b", "run_tie_a", "run_old"}
	for i, want := range wantOrder {
		if got[i].RunID != want {
			t.Fatalf("order[%d]=%q, want %q (all=%+v)", i, got[i].RunID, want, got)
		}
	}
	if got[3].Output == nil || *got[3].Output != 1 || got[3].CreatedAt != 1000 {
		t.Fatalf("persisted row mismatch: %+v", got[3])
	}
	limited, err := st2.ListUsage(ctx, "s_usage_persist", 2)
	if err != nil || len(limited) != 2 || limited[0].RunID != "run_new" || limited[1].RunID != "run_tie_b" {
		t.Fatalf("limit ordering: %v %+v", err, limited)
	}
	// Terminal immutability survives reopen as well.
	if err := st2.RecordUsage(ctx, "s_usage_persist", got[0]); err != nil {
		t.Fatalf("terminal replay after reopen must be idempotent: %v", err)
	}
	changed := got[0]
	changed.Output = int64Ptr(999)
	if err := st2.RecordUsage(ctx, "s_usage_persist", changed); err == nil {
		t.Fatal("terminal rewrite after reopen must be rejected")
	}
}

func TestUsageSchemaHasNoBodyColumns(t *testing.T) {
	st, _ := newUsageStore(t)
	rows, err := st.db.Query(`PRAGMA table_info(usage_attempts)`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer rows.Close()
	allowed := map[string]bool{
		"session_id": true, "run_id": true, "attempt": true, "purpose": true, "protocol": true,
		"status": true, "input_tokens": true, "read_tokens": true, "write_tokens": true,
		"output_tokens": true, "cost_usd": true, "price_version": true, "created_at": true,
		"window_tokens": true, "estimate_tokens": true, "reserve_tokens": true, "recalls_json": true,
	}
	seen := 0
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if !allowed[name] {
			t.Fatalf("unexpected usage column %q", name)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info rows: %v", err)
	}
	if seen != len(allowed) {
		t.Fatalf("column count=%d, want %d", seen, len(allowed))
	}
}
