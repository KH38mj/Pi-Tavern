package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func toolEvents(t *testing.T, ctx context.Context, st *Store, sid, runID string) []activity.Event {
	t.Helper()
	evs, err := st.ListActivity(ctx, sid, runID, 0, 100)
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	return evs
}

func mustReplay(t *testing.T, evs []activity.Event) {
	t.Helper()
	if _, err := activity.Replay(evs); err != nil {
		t.Fatalf("activity.Replay: %v", err)
	}
}

func activityJSON(t *testing.T, evs []activity.Event) string {
	t.Helper()
	raw, err := json.Marshal(evs)
	if err != nil {
		t.Fatalf("marshal events: %v", err)
	}
	return string(raw)
}

func TestToolActivityAuthorizeStartReturnReplayAndRedaction(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_tool")
	tx, err := st.BeginTurnTransaction(ctx, "s_tool", "send", []string{"update_vars", "memory_store", "card_lore"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	rawCall := "call/模型 PRIVATE_CALL_SENTINEL"
	args := `{"patch":{"secret":"PRIVATE_ARGS_SENTINEL"}}`
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, rawCall, "update_vars", args); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	evs := toolEvents(t, ctx, st, "s_tool", tx.RunID)
	if len(evs) != 3 || evs[0].Action != activity.ActionStage {
		t.Fatalf("want stage+authorize+start, got %+v", evs)
	}
	auth, start := evs[1], evs[2]
	if auth.Action != activity.ActionAuthorize || auth.ResultClass != activity.ResultAuthorized || start.Action != activity.ActionStart || start.ResultClass != activity.ResultRunning {
		t.Fatalf("bad authorize/start: %+v %+v", auth, start)
	}
	if auth.CallID == "" || auth.CallID == rawCall || len(auth.CallID) > 128 || auth.CallID != start.CallID {
		t.Fatalf("call id must be opaque, stable hash: %q vs %q", auth.CallID, start.CallID)
	}
	if auth.OperationID == "update_vars" || auth.OperationID == "" || auth.OperationID != start.OperationID {
		t.Fatalf("operation id must be per-call, not tool name: %q", auth.OperationID)
	}
	if auth.ArgsDigest != turnArgsHash(args) || auth.ArgsDigest != start.ArgsDigest {
		t.Fatalf("args digest must reuse existing hash: %q want %q", auth.ArgsDigest, turnArgsHash(args))
	}
	if auth.PermissionClass != activity.PermissionWrite || auth.SourceKind != activity.SourceTool {
		t.Fatalf("update_vars must be tool/write: %+v", auth)
	}
	if auth.StartedAt <= 0 || auth.EndedAt != 0 || auth.ArgsDigest == args {
		t.Fatalf("bad timing or raw args stored: %+v", auth)
	}
	mustReplay(t, evs)

	// Same call+args replay returns without appending activity; different args conflict.
	rep, err := st.AuthorizeTurnToolCall(ctx, tx, rawCall, "update_vars", args)
	if err != nil || !rep.Replayed {
		t.Fatalf("replay: %+v %v", rep, err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, rawCall, "update_vars", `{"patch":{"x":1}}`); !errors.Is(err, ErrCallIDConflict) {
		t.Fatalf("want ErrCallIDConflict, got %v", err)
	}
	if evs = toolEvents(t, ctx, st, "s_tool", tx.RunID); len(evs) != 3 {
		t.Fatalf("replay/conflict must not append events: %+v", evs)
	}

	result := "PRIVATE_RESULT_SENTINEL 工具完成"
	if err := st.CompleteTurnToolCall(ctx, tx, rawCall, result, "completed"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	evs = toolEvents(t, ctx, st, "s_tool", tx.RunID)
	if len(evs) != 4 {
		t.Fatalf("want return event: %+v", evs)
	}
	ret := evs[3]
	if ret.Action != activity.ActionReturn || ret.ResultClass != activity.ResultReturned || ret.CallID != auth.CallID || ret.OperationID != auth.OperationID || ret.ArgsDigest != auth.ArgsDigest || ret.PermissionClass != activity.PermissionWrite {
		t.Fatalf("return event mismatch: %+v", ret)
	}
	if ret.EndedAt < ret.StartedAt || ret.EndedAt <= 0 {
		t.Fatalf("return timing bad: %+v", ret)
	}
	mustReplay(t, evs)

	// Completed replay must not duplicate events and still returns stored result.
	rep, err = st.AuthorizeTurnToolCall(ctx, tx, rawCall, "update_vars", args)
	if err != nil || !rep.Replayed || rep.Result != result {
		t.Fatalf("completed replay: %+v %v", rep, err)
	}
	if evs = toolEvents(t, ctx, st, "s_tool", tx.RunID); len(evs) != 4 {
		t.Fatalf("completed replay appended events: %+v", evs)
	}
	blob := activityJSON(t, evs)
	for _, sentinel := range []string{"PRIVATE_ARGS_SENTINEL", "PRIVATE_RESULT_SENTINEL", "PRIVATE_CALL_SENTINEL", "update_vars"} {
		if strings.Contains(blob, sentinel) {
			t.Fatalf("activity leaked %q: %s", sentinel, blob)
		}
	}
}

func TestToolActivityPermissionClassificationIsAccurate(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_perm")
	tools := []string{"card_lore", "recall_history", "update_vars", "memory_store", "custom_preset_tool"}
	tx, err := st.BeginTurnTransaction(ctx, "s_perm", "send", tools)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cases := []struct {
		call, tool, args string
		want             activity.PermissionClass
	}{
		{"c_lore", "card_lore", `{"query":"q"}`, activity.PermissionRead},
		{"c_hist", "recall_history", `{"start_floor":1}`, activity.PermissionRead},
		{"c_search", "memory_store", `{"action":"search","query":"q"}`, activity.PermissionRead},
		{"c_save", "memory_store", `{"action":"save","content":"x"}`, activity.PermissionWrite},
		{"c_forget", "memory_store", `{"action":"forget","id":1}`, activity.PermissionWrite},
		{"c_vars", "update_vars", `{"patch":{}}`, activity.PermissionWrite},
		{"c_custom", "custom_preset_tool", `{"x":1}`, activity.PermissionWrite},
	}
	for _, tc := range cases {
		if _, err := st.AuthorizeTurnToolCall(ctx, tx, tc.call, tc.tool, tc.args); err != nil {
			t.Fatalf("Authorize %s: %v", tc.call, err)
		}
		if err := st.CompleteTurnToolCall(ctx, tx, tc.call, "ok", "completed"); err != nil {
			t.Fatalf("Complete %s: %v", tc.call, err)
		}
	}
	evs := toolEvents(t, ctx, st, "s_perm", tx.RunID)
	if len(evs) != 1+len(cases)*3 {
		t.Fatalf("want %d events, got %d", 1+len(cases)*3, len(evs))
	}
	idx := 1
	seenOps := map[string]bool{}
	for _, tc := range cases {
		auth, start, ret := evs[idx], evs[idx+1], evs[idx+2]
		idx += 3
		if auth.PermissionClass != tc.want || start.PermissionClass != tc.want || ret.PermissionClass != tc.want {
			t.Fatalf("%s permission = %q/%q/%q, want %q", tc.tool, auth.PermissionClass, start.PermissionClass, ret.PermissionClass, tc.want)
		}
		if auth.OperationID == tc.tool || seenOps[auth.OperationID] {
			t.Fatalf("operation id must be unique per call, not tool name: %q", auth.OperationID)
		}
		seenOps[auth.OperationID] = true
		if auth.CallID != start.CallID || auth.CallID != ret.CallID || auth.OperationID != start.OperationID || auth.OperationID != ret.OperationID {
			t.Fatalf("identity drifted for %s: %+v %+v %+v", tc.call, auth, start, ret)
		}
	}
	mustReplay(t, evs)
}

func TestToolActivityCompleteLateRejectedAndMismatchedRun(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_late")
	createActivitySession(t, ctx, st, "s_other")
	tx, err := st.BeginTurnTransaction(ctx, "s_late", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	args := `{"patch":{"a":1}}`
	// Forged session for an existing run is refused at authorize and complete.
	forged := &TurnTransaction{RunID: tx.RunID, SessionID: "s_other", AllowedTools: []string{"update_vars"}}
	if _, err := st.AuthorizeTurnToolCall(ctx, forged, "c_forged", "update_vars", args); !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("forged authorize: want ErrTurnRevoked, got %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "c1", "update_vars", args); err != nil {
		t.Fatalf("Authorize c1: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, forged, "c1", "bad", "completed"); !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("forged complete: want ErrTurnRevoked, got %v", err)
	}
	var status string
	if err := st.db.QueryRowContext(ctx, `SELECT status FROM turn_tool_calls WHERE run_id=? AND call_id='c1'`, tx.RunID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("forged complete changed status: %q err=%v", status, err)
	}
	if evs := toolEvents(t, ctx, st, "s_late", tx.RunID); len(evs) != 3 {
		t.Fatalf("forged calls appended activity: %+v", evs)
	}
	if err := st.CompleteTurnToolCall(ctx, tx, "c1", "ok", "completed"); err != nil {
		t.Fatalf("Complete c1: %v", err)
	}
	// Only running -> terminal once; late duplicate completes are rejected.
	if err := st.CompleteTurnToolCall(ctx, tx, "c1", "late", "failed"); !errors.Is(err, ErrTurnTransaction) {
		t.Fatalf("late complete: want ErrTurnTransaction, got %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx, "c_missing", "x", "completed"); !errors.Is(err, ErrTurnTransaction) {
		t.Fatalf("missing call complete: want ErrTurnTransaction, got %v", err)
	}
	evs := toolEvents(t, ctx, st, "s_late", tx.RunID)
	if len(evs) != 4 || evs[3].Action != activity.ActionReturn {
		t.Fatalf("late rejection must not append: %+v", evs)
	}
	// A revoked transaction rejects late completion and never marks returned.
	tx2, err := st.BeginTurnTransaction(ctx, "s_late", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin tx2: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx2, "c2", "update_vars", args); err != nil {
		t.Fatalf("Authorize c2: %v", err)
	}
	if err := st.RevokeTurnTransaction(ctx, tx2.RunID, "合成取消"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx2, "c2", "late", "completed"); !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("complete after revoke: want ErrTurnRevoked, got %v", err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT status FROM turn_tool_calls WHERE run_id=? AND call_id='c2'`, tx2.RunID).Scan(&status); err != nil || status != "interrupted" {
		t.Fatalf("revoked complete changed status: %q err=%v", status, err)
	}
	if evs2 := toolEvents(t, ctx, st, "s_late", tx2.RunID); len(evs2) != 5 || evs2[3].Action != activity.ActionCancel || evs2[4].Action != activity.ActionRevoke {
		t.Fatalf("late completion after revoke appended: %+v", evs2)
	}
}

func TestToolActivityAtomicFailureInjection(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_atomic")
	tx, err := st.BeginTurnTransaction(ctx, "s_atomic", "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	args := `{"patch":{"hp":5}}`
	// Authorize must roll back tool_calls.running together with authorize+start.
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER inject_fail_start BEFORE INSERT ON activity WHEN NEW.action='execute.start' BEGIN SELECT RAISE(ABORT,'injected start'); END`); err != nil {
		t.Fatalf("trigger start: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "c_fail", "update_vars", args); err == nil {
		t.Fatal("Authorize must fail when activity.start insert fails")
	}
	var calls, count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turn_tool_calls WHERE run_id=? AND call_id='c_fail'`, tx.RunID).Scan(&calls); err != nil || calls != 0 {
		t.Fatalf("failed authorize leaked tool call row: %d err=%v", calls, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM activity WHERE session_id='s_atomic' AND action='execute.authorize'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed authorize leaked authorize event: %d err=%v", count, err)
	}
	if evs := toolEvents(t, ctx, st, "s_atomic", tx.RunID); len(evs) != 1 {
		t.Fatalf("failed authorize leaked activity: %+v", evs)
	}
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER inject_fail_start`); err != nil {
		t.Fatalf("drop trigger start: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "c_fail", "update_vars", args); err != nil {
		t.Fatalf("Authorize retry: %v", err)
	}
	// Complete must roll back result update together with the fail event.
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER inject_fail_terminal BEFORE INSERT ON activity WHEN NEW.action='execute.fail' BEGIN SELECT RAISE(ABORT,'injected fail'); END`); err != nil {
		t.Fatalf("trigger terminal: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx, "c_fail", "PRIVATE_FAIL_RESULT", "failed"); err == nil {
		t.Fatal("Complete must fail when activity.fail insert fails")
	}
	var status, result string
	if err := st.db.QueryRowContext(ctx, `SELECT status,result_json FROM turn_tool_calls WHERE run_id=? AND call_id='c_fail'`, tx.RunID).Scan(&status, &result); err != nil || status != "running" || result != "" {
		t.Fatalf("failed complete partially updated tool call: status=%q result=%q err=%v", status, result, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turn_audit WHERE run_id=? AND action='tool_complete'`, tx.RunID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed complete leaked audit: %d err=%v", count, err)
	}
	if evs := toolEvents(t, ctx, st, "s_atomic", tx.RunID); len(evs) != 3 {
		t.Fatalf("failed complete leaked activity: %+v", evs)
	}
	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER inject_fail_terminal`); err != nil {
		t.Fatalf("drop trigger terminal: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx, "c_fail", "失败结果", "failed"); err != nil {
		t.Fatalf("Complete retry: %v", err)
	}
	evs := toolEvents(t, ctx, st, "s_atomic", tx.RunID)
	if len(evs) != 4 || evs[3].Action != activity.ActionFail || evs[3].ResultClass != activity.ResultFailed {
		t.Fatalf("retry complete mismatch: %+v", evs)
	}
	if blob := activityJSON(t, evs); strings.Contains(blob, "PRIVATE_FAIL_RESULT") || strings.Contains(blob, "update_vars") {
		t.Fatalf("fail event leaked raw data: %s", blob)
	}
	mustReplay(t, evs)
}
