package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestVariableEventLedgerPersistsAndCascades(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_events.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateSession(ctx, "s_ledger", ScratchCardID, "变量账本测试", "", `{"credits":100,"stat_data":{"hp":10,"mp":3}}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	before := sess.VarsJSON
	after := `{"credits":80,"stat_data":{"hp":7,"mp":3}}`
	ev, err := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID:  sess.ID,
		Source:     "agent_tool",
		Reason:     "扣款并受伤",
		BeforeJSON: before,
		AfterJSON:  after,
	})
	if err != nil || ev == nil {
		t.Fatalf("RecordVariableEvent: %v %+v", err, ev)
	}
	if !strings.Contains(ev.PatchJSON, `"credits":80`) || !strings.Contains(ev.PatchJSON, `"stat_data"`) {
		t.Fatalf("unexpected compact patch: %s", ev.PatchJSON)
	}
	if again, err := st.RecordVariableEvent(ctx, VariableEvent{SessionID: sess.ID, BeforeJSON: after, AfterJSON: after}); err != nil || again != nil {
		t.Fatalf("equal snapshots should be no-op, got %+v %v", again, err)
	}
	events, err := st.ListVariableEvents(ctx, sess.ID, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("ListVariableEvents: %v %+v", err, events)
	}
	if events[0].Source != "agent_tool" || events[0].Reason != "扣款并受伤" {
		t.Fatalf("unexpected event metadata: %+v", events[0])
	}
	if err := st.UpdateSessionVars(ctx, sess.ID, after); err != nil {
		t.Fatalf("UpdateSessionVars: %v", err)
	}
	if err := st.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id = ?`, sess.ID).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 0 {
		t.Fatalf("DeleteSession left %d variable events", count)
	}
}

func TestVariableEventLedgerKeepsEphemeralSessionsInMemory(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_events_eph.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_ledger", ScratchCardID, ScratchActiveName, "无痕账本", "", `{"mood":"calm"}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	ev, err := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID:  sess.ID,
		Source:     "manual",
		BeforeJSON: sess.VarsJSON,
		AfterJSON:  `{"mood":"tense"}`,
	})
	if err != nil || ev == nil {
		t.Fatalf("RecordVariableEvent ephemeral: %v %+v", err, ev)
	}
	events, err := st.ListVariableEvents(ctx, sess.ID, 10)
	if err != nil || len(events) != 1 || events[0].AfterJSON != `{"mood":"tense"}` {
		t.Fatalf("ListVariableEvents ephemeral: %v %+v", err, events)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id = ?`, sess.ID).Scan(&count); err != nil {
		t.Fatalf("count ephemeral events: %v", err)
	}
	if count != 0 {
		t.Fatalf("ephemeral variable event leaked into SQLite (%d rows)", count)
	}
	if err := st.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession ephemeral: %v", err)
	}
	events, _ = st.ListVariableEvents(ctx, sess.ID, 10)
	if len(events) != 0 {
		t.Fatalf("expected ephemeral ledger cleared on delete, got %+v", events)
	}
}

func TestVariableLedgerRecordsSwipeSwitchAndForkCopy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_swipe.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateSession(ctx, "s_swipe", ScratchCardID, "Swipe 账本", "", `{"scene":"a"}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	stateBytes, _ := json.Marshal(TurnState{
		SwipeIndex:   0,
		PostVarsJSON: `{"scene":"a"}`,
		Swipes: []SwipeCandidate{
			{Content: "版本 A", PreVarsJSON: `{"scene":"a"}`, PostVarsJSON: `{"scene":"a"}`},
			{Content: "版本 B", PreVarsJSON: `{"scene":"a"}`, PostVarsJSON: `{"scene":"b"}`},
		},
	})
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "版本 A", string(stateBytes))
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	switched, updated, err := st.SwitchTurnSwipeWithSession(ctx, turn.ID, 1)
	if err != nil || switched.Content != "版本 B" || updated.VarsJSON != `{"scene":"b"}` {
		t.Fatalf("SwitchTurnSwipeWithSession: turn=%+v sess=%+v err=%v", switched, updated, err)
	}
	events, err := st.ListVariableEvents(ctx, sess.ID, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one swipe ledger event, got %+v err=%v", events, err)
	}
	ev := events[0]
	if ev.Source != "swipe_switch" || ev.TurnID != turn.ID || !strings.Contains(ev.BeforeJSON, `"a"`) || !strings.Contains(ev.AfterJSON, `"b"`) || !strings.Contains(ev.PatchJSON, `"b"`) {
		t.Fatalf("unexpected swipe ledger event: %+v", ev)
	}
	fork, err := st.ForkSession(ctx, "s_swipe_fork", sess.ID, turn.ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	forkEvents, err := st.ListVariableEvents(ctx, fork.ID, 10)
	if err != nil || len(forkEvents) != 1 || forkEvents[0].Source != "swipe_switch" || forkEvents[0].SessionID != fork.ID {
		t.Fatalf("fork did not copy variable ledger: %+v err=%v", forkEvents, err)
	}
}

func TestEphemeralSwipeRecordsLedgerInMemoryOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_swipe_eph.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateEphemeralSession(ctx, "tmp_swipe", ScratchCardID, ScratchActiveName, "无痕 Swipe", "", `{"scene":"a"}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	stateBytes, _ := json.Marshal(TurnState{
		SwipeIndex:   0,
		PostVarsJSON: `{"scene":"a"}`,
		Swipes: []SwipeCandidate{
			{Content: "版本 A", PreVarsJSON: `{"scene":"a"}`, PostVarsJSON: `{"scene":"a"}`},
			{Content: "版本 B", PreVarsJSON: `{"scene":"a"}`, PostVarsJSON: `{"scene":"b"}`},
		},
	})
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "版本 A", string(stateBytes))
	if err != nil {
		t.Fatalf("AppendTurn ephemeral: %v", err)
	}
	_, updated, err := st.SwitchTurnSwipeWithSession(ctx, turn.ID, 1)
	if err != nil || updated.VarsJSON != `{"scene":"b"}` {
		t.Fatalf("SwitchTurnSwipeWithSession ephemeral: sess=%+v err=%v", updated, err)
	}
	events, _ := st.ListVariableEvents(ctx, sess.ID, 10)
	if len(events) != 1 || events[0].Source != "swipe_switch" || !strings.Contains(events[0].PatchJSON, `"b"`) {
		t.Fatalf("ephemeral swipe ledger missing: %+v", events)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id = ?`, sess.ID).Scan(&count); err != nil {
		t.Fatalf("count ephemeral swipe events: %v", err)
	}
	if count != 0 {
		t.Fatalf("ephemeral swipe event leaked into SQLite (%d rows)", count)
	}
}

func TestRollbackVariableEventRestoresSnapshotAndAudits(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_rollback.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "s_rollback", ScratchCardID, "回滚测试", "", `{"gold":1,"items":["key"]}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	ev, err := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID:  sess.ID,
		Source:     "agent_tool",
		Reason:     "spend gold",
		BeforeJSON: `{"gold":1,"items":["key"]}`,
		AfterJSON:  `{"gold":0,"items":["key","map"]}`,
	})
	if err != nil || ev == nil {
		t.Fatalf("RecordVariableEvent: %v %+v", err, ev)
	}
	if err := st.UpdateSessionVars(ctx, sess.ID, `{"gold":0,"items":["key","map"]}`); err != nil {
		t.Fatalf("UpdateSessionVars: %v", err)
	}
	undo, vars, err := st.RollbackVariableEvent(ctx, sess.ID, ev.ID, false)
	if err != nil || undo == nil || undo.Source != "ledger_rollback" || !strings.Contains(vars, `"gold":1`) || strings.Contains(vars, `"map"`) {
		t.Fatalf("rollback before failed: vars=%s ev=%+v err=%v", vars, undo, err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	if !strings.Contains(got.VarsJSON, `"gold":1`) || strings.Contains(got.VarsJSON, `"map"`) {
		t.Fatalf("session state not restored: %s", got.VarsJSON)
	}
	events, _ := st.ListVariableEvents(ctx, sess.ID, 10)
	if len(events) != 2 || events[0].Source != "ledger_rollback" || events[0].Reason == "" {
		t.Fatalf("rollback event not audited: %+v", events)
	}
}

func TestRollbackEphemeralVariableEventStaysInMemory(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "vars_rollback_eph.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "tmp_rollback", ScratchCardID, ScratchActiveName, "无痕回滚", "", `{"hp":10}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	ev, err := st.RecordVariableEvent(ctx, VariableEvent{SessionID: sess.ID, Source: "bridge", BeforeJSON: `{"hp":10}`, AfterJSON: `{"hp":5}`})
	if err != nil || ev == nil {
		t.Fatalf("Record ephemeral: %v %+v", err, ev)
	}
	_ = st.UpdateSessionVars(ctx, sess.ID, `{"hp":5}`)
	undo, vars, err := st.RollbackVariableEvent(ctx, sess.ID, ev.ID, false)
	if err != nil || undo == nil || vars != `{"hp":10}` {
		t.Fatalf("ephemeral rollback failed: vars=%s ev=%+v err=%v", vars, undo, err)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id = ?`, sess.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ephemeral rollback leaked rows: count=%d err=%v", count, err)
	}
}
