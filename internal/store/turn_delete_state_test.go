package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func mustTurnState(t *testing.T, preVars, preWI, postVars, postWI string) string {
	t.Helper()
	b, err := json.Marshal(TurnState{
		PreVarsJSON: preVars, PreWIStateJSON: preWI,
		PostVarsJSON: postVars, PostWIStateJSON: postWI,
	})
	if err != nil {
		t.Fatalf("marshal TurnState: %v", err)
	}
	return string(b)
}

func TestDeleteTurnRestoresVariableAndWISnapshotAndRecordsLedger(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "delete.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "sess_delete", ScratchCardID, "删除回滚", "", `{"hp":10}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	u1, _ := st.AppendTurn(ctx, sess.ID, "user", "第一句", "")
	a1State := mustTurnState(t, `{"hp":10,"wi":0}`, `{"clock":1}`, `{"hp":8,"wi":1}`, `{"clock":2}`)
	a1, err := st.CommitAssistantTurnState(ctx, sess.ID, "第一答", a1State, `{"hp":8,"wi":1}`, `{"clock":2}`)
	if err != nil || a1.ID == 0 {
		t.Fatalf("Commit a1: %v", err)
	}
	u2, _ := st.AppendTurn(ctx, sess.ID, "user", "第二句", "")
	a2State := mustTurnState(t, `{"hp":8,"wi":1}`, `{"clock":2}`, `{"hp":3,"wi":2}`, `{"clock":3}`)
	a2, err := st.CommitAssistantTurnState(ctx, sess.ID, "第二答", a2State, `{"hp":3,"wi":2}`, `{"clock":3}`)
	if err != nil {
		t.Fatalf("Commit a2: %v", err)
	}

	if err := st.DeleteTurn(ctx, a2.ID, false); err != nil {
		t.Fatalf("DeleteTurn a2: %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	var vars map[string]any
	_ = json.Unmarshal([]byte(got.VarsJSON), &vars)
	if vars["hp"] != float64(8) || st.GetSessionWIState(ctx, sess.ID) != `{"clock":2}` {
		t.Fatalf("deleting last assistant did not restore pre-turn vars/WI: vars=%s wi=%s", got.VarsJSON, st.GetSessionWIState(ctx, sess.ID))
	}
	events, _ := st.ListVariableEvents(ctx, sess.ID, 10)
	if len(events) == 0 || events[0].Source != "turn_delete" {
		t.Fatalf("missing turn_delete ledger event: %+v", events)
	}
	if events[0].BeforeJSON != `{"hp":3,"wi":2}` || events[0].AfterJSON != `{"hp":8,"wi":1}` {
		t.Fatalf("ledger event snapshots wrong: %+v", events[0])
	}

	// Truncation from the first user turn removes u1+a1 and must roll back to the pre-state of a1.
	if err := st.DeleteTurn(ctx, u1.ID, true); err != nil {
		t.Fatalf("DeleteTurn truncate: %v", err)
	}
	got, _ = st.GetSession(ctx, sess.ID)
	_ = json.Unmarshal([]byte(got.VarsJSON), &vars)
	if vars["hp"] != float64(10) || st.GetSessionWIState(ctx, sess.ID) != `{"clock":1}` {
		t.Fatalf("truncate did not restore pre-turn snapshot: vars=%s wi=%s", got.VarsJSON, st.GetSessionWIState(ctx, sess.ID))
	}
	rem, _ := st.ListTurns(ctx, sess.ID)
	if len(rem) != 0 {
		t.Fatalf("expected all turns deleted, got %d (u2 should also be removed? u1 truncate only removes id>=u1): %+v", len(rem), rem)
	}
	_ = u2
}

func TestDeleteEphemeralTurnRestoresVariablesAndRecordsLedger(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "ephemeral-delete.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateEphemeralSession(ctx, "eph_delete", ScratchCardID, "临时卡", "临时会话", "开场", `{"hp":10}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "出招", "")
	state := mustTurnState(t, `{"hp":10}`, `{"clock":1}`, `{"hp":4}`, `{"clock":2}`)
	aTurn, err := st.CommitAssistantTurnState(ctx, sess.ID, "受伤", state, `{"hp":4}`, `{"clock":2}`)
	if err != nil {
		t.Fatalf("CommitAssistantTurnState ephemeral: %v", err)
	}
	if err := st.DeleteTurn(ctx, aTurn.ID, false); err != nil {
		t.Fatalf("DeleteTurn ephemeral: %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	var vars map[string]any
	_ = json.Unmarshal([]byte(got.VarsJSON), &vars)
	if vars["hp"] != float64(10) {
		t.Fatalf("ephemeral delete did not restore pre-turn vars: %s", got.VarsJSON)
	}
	events, _ := st.ListVariableEvents(ctx, sess.ID, 10)
	if len(events) == 0 || events[0].Source != "turn_delete" || events[0].AfterJSON != `{"hp":10}` {
		t.Fatalf("ephemeral ledger missing turn_delete rollback event: %+v", events)
	}
}

func TestDeleteTurnRemovesMemoriesSourcedFromDeletedFloorOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "delete-memories.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, _ := st.CreateSession(ctx, "sess_mem_del", ScratchCardID, "记忆回滚", "", `{}`)
	u1, _ := st.AppendTurn(ctx, sess.ID, "user", "这一层会留下记忆", "")
	a1, _ := st.AppendTurn(ctx, sess.ID, "assistant", "一层被删", "")
	u2, _ := st.AppendTurn(ctx, sess.ID, "user", "保留层", "")
	a2, _ := st.AppendTurn(ctx, sess.ID, "assistant", "保留回答", "")
	if _, err := st.AddMemoryWithSource(ctx, ScratchCardID, "fact", "会话内层记忆", sess.ID, a1.ID); err != nil {
		t.Fatalf("AddMemoryWithSource session: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, ScratchCardID, "fact", "另一会话同卡记忆", "other_session", a1.ID); err != nil {
		t.Fatalf("AddMemoryWithSource other: %v", err)
	}
	if err := st.DeleteTurn(ctx, a1.ID, false); err != nil {
		t.Fatalf("DeleteTurn a1: %v", err)
	}
	mems, _ := st.SearchMemories(ctx, ScratchCardID, "", 50)
	joined := ""
	for _, m := range mems {
		joined += m.Content + "|"
	}
	if strings.Contains(joined, "会话内层记忆") {
		t.Fatalf("memory sourced from deleted turn survived: %s", joined)
	}
	if !strings.Contains(joined, "另一会话同卡记忆") {
		t.Fatalf("other session memory was incorrectly deleted: %s", joined)
	}
	_ = u1
	_ = u2
	_ = a2
}
