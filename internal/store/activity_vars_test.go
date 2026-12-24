package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func newActivityVarsStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, ctx
}

func latestVarEventID(t *testing.T, st *Store, sid string) int64 {
	t.Helper()
	var id int64
	if err := st.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM session_var_events WHERE session_id=?`, sid).Scan(&id); err != nil {
		t.Fatalf("latest var event: %v", err)
	}
	return id
}

func TestRunActivityVarEventProjectsCommittedChangeOnly(t *testing.T) {
	st, ctx := newActivityVarsStore(t)
	createActivitySession(t, ctx, st, "s_vars")
	tx1, err := st.BeginTurnTransaction(ctx, "s_vars", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin tx1: %v", err)
	}
	saved1, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "合成回复", StateJSON: "{}", VarsJSON: `{"hp":1,"secret":"VAR_TEXT_SENTINEL"}`})
	if err != nil {
		t.Fatalf("Commit tx1: %v", err)
	}
	eventID := latestVarEventID(t, st, "s_vars")
	if eventID <= 0 {
		t.Fatal("commit with var change must insert an event")
	}
	items := mustListRunActivity(t, ctx, st, "s_vars")
	if len(items) != 1 || items[0].TurnID != saved1.ID || items[0].Story != "committed" {
		t.Fatalf("unexpected run: %+v", items)
	}
	if items[0].VarEventID != eventID {
		t.Fatalf("varEventId = %d, want %d", items[0].VarEventID, eventID)
	}
	blob := runActivityJSON(t, items)
	if !strings.Contains(blob, `"varEventId":`) {
		t.Fatalf("missing varEventId: %s", blob)
	}
	requireNoSentinels(t, blob, "VAR_TEXT_SENTINEL", "hp", "patch", "before", "after")

	tx2, err := st.BeginTurnTransaction(ctx, "s_vars", "send", nil)
	if err != nil {
		t.Fatalf("Begin tx2: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "无变更", StateJSON: "{}", VarsJSON: `{"hp":1,"secret":"VAR_TEXT_SENTINEL"}`}); err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}
	tx3, err := st.BeginTurnTransaction(ctx, "s_vars", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin tx3: %v", err)
	}
	if _, err := st.db.Exec(`UPDATE sessions SET state_revision=state_revision+1 WHERE id='s_vars'`); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx3, TurnCommitPayload{Content: "冲突", StateJSON: "{}", VarsJSON: `{"hp":999,"secret":"VAR_TEXT_SENTINEL"}`}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("want ErrTurnConflict, got %v", err)
	}
	if got := latestVarEventID(t, st, "s_vars"); got != eventID {
		t.Fatalf("rejected commit wrote var event %d", got)
	}
	var links int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity_vars WHERE session_id='s_vars'`).Scan(&links); err != nil {
		t.Fatalf("count links: %v", err)
	}
	if links != 1 {
		t.Fatalf("want exactly 1 link, got %d", links)
	}
	items = mustListRunActivity(t, ctx, st, "s_vars")
	if len(items) != 3 {
		t.Fatalf("want 3 runs, got %+v", items)
	}
	if items[0].RunID != tx3.RunID || items[0].VarEventID != 0 {
		t.Fatalf("rejected run leaked varEventId: %+v", items[0])
	}
	if items[1].RunID != tx2.RunID || items[1].VarEventID != 0 {
		t.Fatalf("unchanged run should omit varEventId: %+v", items[1])
	}
	if items[2].RunID != tx1.RunID || items[2].VarEventID != eventID {
		t.Fatalf("committed run lost varEventId: %+v", items[2])
	}
	unchangedJSON, err := json.Marshal(items[1])
	if err != nil {
		t.Fatalf("marshal unchanged run: %v", err)
	}
	if strings.Contains(string(unchangedJSON), "varEventId") {
		t.Fatalf("zero varEventId must be omitted: %s", unchangedJSON)
	}
}

func TestRunActivityVarEventSameFloorRegenerateDistinct(t *testing.T) {
	st, ctx := newActivityVarsStore(t)
	createActivitySession(t, ctx, st, "s_regen")
	tx1, err := st.BeginTurnTransaction(ctx, "s_regen", "send", nil)
	if err != nil {
		t.Fatalf("Begin tx1: %v", err)
	}
	saved1, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "第一版", StateJSON: "{}", VarsJSON: `{"hp":10}`})
	if err != nil {
		t.Fatalf("Commit tx1: %v", err)
	}
	event1 := latestVarEventID(t, st, "s_regen")
	tx2, err := st.BeginTurnTransaction(ctx, "s_regen", "regenerate", nil)
	if err != nil {
		t.Fatalf("Begin tx2: %v", err)
	}
	saved2, err := st.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "第二版", StateJSON: "{}", Regenerate: true, VarsJSON: `{"hp":20}`})
	if err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}
	if saved2.ID != saved1.ID {
		t.Fatalf("regenerate should reuse floor %d, got %d", saved1.ID, saved2.ID)
	}
	event2 := latestVarEventID(t, st, "s_regen")
	if event1 <= 0 || event2 <= 0 || event1 == event2 {
		t.Fatalf("regenerate must write a distinct var event: %d vs %d", event1, event2)
	}
	items := mustListRunActivity(t, ctx, st, "s_regen")
	if len(items) != 2 {
		t.Fatalf("want 2 runs, got %+v", items)
	}
	run2, run1 := items[0], items[1]
	if run1.RunID != tx1.RunID || run1.TurnID != saved1.ID || run1.VarEventID != event1 {
		t.Fatalf("first commit mapping wrong: %+v", run1)
	}
	if run2.RunID != tx2.RunID || run2.TurnID != saved2.ID || run2.VarEventID != event2 {
		t.Fatalf("second commit mapping wrong: %+v", run2)
	}
}

func TestRunActivityVarEventScopedAndInvalidatedLinks(t *testing.T) {
	st, ctx := newActivityVarsStore(t)
	createActivitySession(t, ctx, st, "s_var_a")
	createActivitySession(t, ctx, st, "s_var_b")
	txA, err := st.BeginTurnTransaction(ctx, "s_var_a", "send", nil)
	if err != nil {
		t.Fatalf("Begin A: %v", err)
	}
	savedA, err := st.CommitTurnTransaction(ctx, txA, TurnCommitPayload{Content: "A", StateJSON: "{}", VarsJSON: `{"a":1}`})
	if err != nil {
		t.Fatalf("Commit A: %v", err)
	}
	eventA := latestVarEventID(t, st, "s_var_a")
	txB, err := st.BeginTurnTransaction(ctx, "s_var_b", "send", nil)
	if err != nil {
		t.Fatalf("Begin B: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, txB, TurnCommitPayload{Content: "B", StateJSON: "{}", VarsJSON: `{"b":2}`}); err != nil {
		t.Fatalf("Commit B: %v", err)
	}
	eventB := latestVarEventID(t, st, "s_var_b")
	if eventA <= 0 || eventB <= 0 || eventA == eventB {
		t.Fatalf("invalid var event identities: %d vs %d", eventA, eventB)
	}
	itemsA := mustListRunActivity(t, ctx, st, "s_var_a")
	itemsB := mustListRunActivity(t, ctx, st, "s_var_b")
	if len(itemsA) != 1 || itemsA[0].VarEventID != eventA {
		t.Fatalf("session A mapping wrong: %+v", itemsA)
	}
	if len(itemsB) != 1 || itemsB[0].VarEventID != eventB {
		t.Fatalf("session B mapping wrong: %+v", itemsB)
	}

	if _, err := st.db.Exec(`DELETE FROM session_var_events WHERE id=?`, eventB); err != nil {
		t.Fatalf("delete event B: %v", err)
	}
	itemsB = mustListRunActivity(t, ctx, st, "s_var_b")
	if len(itemsB) != 1 || itemsB[0].VarEventID != 0 {
		t.Fatalf("deleted var event still projected: %+v", itemsB)
	}
	var orphan int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity_vars WHERE var_event_id=?`, eventB).Scan(&orphan); err != nil {
		t.Fatalf("count orphan link: %v", err)
	}
	if orphan != 0 {
		t.Fatalf("event delete left %d links", orphan)
	}

	if _, err := st.db.Exec(`UPDATE session_var_events SET session_id='s_var_b' WHERE id=?`, eventA); err != nil {
		t.Fatalf("move event A: %v", err)
	}
	itemsA = mustListRunActivity(t, ctx, st, "s_var_a")
	if len(itemsA) != 1 || itemsA[0].VarEventID != 0 {
		t.Fatalf("cross-session event projected: %+v", itemsA)
	}
	if _, err := st.db.Exec(`UPDATE session_var_events SET session_id='s_var_a', turn_id=? WHERE id=?`, savedA.ID+1000, eventA); err != nil {
		t.Fatalf("move event turn: %v", err)
	}
	itemsA = mustListRunActivity(t, ctx, st, "s_var_a")
	if len(itemsA) != 1 || itemsA[0].VarEventID != 0 {
		t.Fatalf("event from another floor projected: %+v", itemsA)
	}

	if _, err := st.db.Exec(`UPDATE session_var_events SET turn_id=? WHERE id=?`, savedA.ID, eventA); err != nil {
		t.Fatalf("restore event turn: %v", err)
	}
	txStaged, err := st.BeginTurnTransaction(ctx, "s_var_a", "send", nil)
	if err != nil {
		t.Fatalf("Begin staged: %v", err)
	}
	if _, err := st.db.Exec(`DELETE FROM activity_vars WHERE var_event_id=?`, eventA); err != nil {
		t.Fatalf("drop real link: %v", err)
	}
	if _, err := st.db.Exec(`INSERT INTO activity_vars(var_event_id,session_id,run_id,turn_id,created_at) VALUES(?,?,?,?,?)`,
		eventA, "s_var_a", txStaged.RunID, savedA.ID, 1); err != nil {
		t.Fatalf("forged link: %v", err)
	}
	itemsA = mustListRunActivity(t, ctx, st, "s_var_a")
	if len(itemsA) != 2 || itemsA[0].RunID != txStaged.RunID || itemsA[0].VarEventID != 0 || itemsA[1].RunID != txA.RunID || itemsA[1].VarEventID != 0 {
		t.Fatalf("forged run mapping projected: %+v", itemsA)
	}

	if err := st.DeleteSession(ctx, "s_var_a"); err != nil {
		t.Fatalf("DeleteSession A: %v", err)
	}
	var remaining int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity_vars WHERE session_id='s_var_a'`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining links: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("DeleteSession left %d links", remaining)
	}
}

func TestRunActivityVarEventNoLegacyBackfill(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	createActivitySession(t, ctx, st, "s_legacy_vars")
	tx, err := st.BeginTurnTransaction(ctx, "s_legacy_vars", "send", nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "旧库", StateJSON: "{}", VarsJSON: `{"legacy":true}`})
	if err != nil {
		t.Fatalf("legacy commit: %v", err)
	}
	if latestVarEventID(t, st, "s_legacy_vars") <= 0 {
		t.Fatal("legacy commit must still write the var event")
	}
	// Simulate a run from before the migration: event and turn, but no link.
	if _, err := st.db.Exec(`DELETE FROM activity_vars`); err != nil {
		t.Fatal(err)
	}
	items := mustListRunActivity(t, ctx, st, "s_legacy_vars")
	if len(items) != 1 || items[0].TurnID != saved.ID || items[0].VarEventID != 0 {
		t.Fatalf("legacy run without table mapped: %+v", items)
	}
	if _, err := st.db.Exec(activityVarsSchema); err != nil {
		t.Fatalf("install activityVarsSchema: %v", err)
	}
	items = mustListRunActivity(t, ctx, st, "s_legacy_vars")
	if len(items) != 1 || items[0].VarEventID != 0 {
		t.Fatalf("legacy run guessed a mapping after install: %+v", items)
	}
}

func TestPlayerChangesBoundToRun(t *testing.T) {
	st, ctx := newActivityVarsStore(t)
	createActivitySession(t, ctx, st, "s_diff")
	var run string
	for _, v := range []string{`{"a/b":{"hp":1,"untouched":"SENTINEL"},"gone":null}`, `{"a/b":{"hp":9007199254740993,"untouched":"SENTINEL"},"new":null}`} {
		tx, err := st.BeginTurnTransaction(ctx, "s_diff", "send", nil)
		if err != nil {
			t.Fatal(err)
		}
		run = tx.RunID
		if _, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "fixture", StateJSON: "{}", VarsJSON: v}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.CommittedVariableChanges(ctx, "s_diff", run)
	if err != nil || len(rows) != 1 || len(rows[0].Changes) != 3 {
		t.Fatal(rows, err)
	}
	c := rows[0].Changes
	if c[0].Path != "/a~1b/hp" || c[0].Before != "1" || c[0].After != "9007199254740993" || c[1].Before != "null" || c[1].After != "" || c[2].After != "null" {
		t.Fatal(c)
	}
	if _, err := st.db.Exec(`UPDATE session_var_events SET before_json='[]',after_json='{"hp":2}' WHERE session_id='s_diff'`); err != nil {
		t.Fatal(err)
	}
	rows, err = st.CommittedVariableChanges(ctx, "s_diff", run)
	if err != nil || len(rows) != 1 || len(rows[0].Changes) != 1 || rows[0].Changes[0] != (VariableChange{Path: "", Before: "[]", After: `{"hp":2}`}) {
		t.Fatal(rows, err)
	}
	other, err := st.CommittedVariableChanges(ctx, "other", run)
	if err != nil || len(other) != 0 {
		t.Fatal(other, err)
	}
}
