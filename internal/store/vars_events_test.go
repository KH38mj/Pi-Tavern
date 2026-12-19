package store

import (
	"context"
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
