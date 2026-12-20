package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func matrixState(preVars, preWI, postVars, postWI string) string {
	b, _ := json.Marshal(TurnState{
		PreVarsJSON: preVars, PreWIStateJSON: preWI,
		PostVarsJSON: postVars, PostWIStateJSON: postWI,
	})
	return string(b)
}

func memoryContents(items []MemoryItem) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.Content)
	}
	return strings.Join(parts, "|")
}

func TestTurnHistoryMatrixSwipeBranchRollbackDeleteEditAndPromote(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "history_matrix.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1) Swipe A -> B -> A restores both variable and world-info snapshots and appends ledger entries.
	sSwipe, err := st.CreateSession(ctx, "s_matrix_swipe", "card_matrix", "Swipe矩阵", "", `{"v":0}`)
	if err != nil {
		t.Fatalf("CreateSession swipe: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sSwipe.ID, "user", "走 A", ""); err != nil {
		t.Fatalf("AppendTurn user: %v", err)
	}
	aSwipe, err := st.CommitAssistantTurnState(ctx, sSwipe.ID, "A 版本", matrixState(`{"v":0}`, `{"w":0}`, `{"v":1}`, `{"w":1}`), `{"v":1}`, `{"w":1}`)
	if err != nil {
		t.Fatalf("CommitAssistantTurnState: %v", err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, sSwipe.ID, "B 版本", nil, `{"v":0}`, `{"w":0}`, `{"v":3}`, `{"w":3}`); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	got, _ := st.GetSession(ctx, sSwipe.ID)
	if got.VarsJSON != `{"v":3}` || st.GetSessionWIState(ctx, sSwipe.ID) != `{"w":3}` {
		t.Fatalf("swipe B state mismatch: v=%s w=%s", got.VarsJSON, st.GetSessionWIState(ctx, sSwipe.ID))
	}
	if _, updated, err := st.SwitchTurnSwipeWithSession(ctx, aSwipe.ID, 0); err != nil || updated.VarsJSON != `{"v":1}` || st.GetSessionWIState(ctx, sSwipe.ID) != `{"w":1}` {
		t.Fatalf("swipe back to A failed: sess=%+v err=%v", updated, err)
	}
	if _, updated, err := st.SwitchTurnSwipeWithSession(ctx, aSwipe.ID, 1); err != nil || updated.VarsJSON != `{"v":3}` || st.GetSessionWIState(ctx, sSwipe.ID) != `{"w":3}` {
		t.Fatalf("swipe to B failed: sess=%+v err=%v", updated, err)
	}
	if _, updated, err := st.SwitchTurnSwipeWithSession(ctx, aSwipe.ID, 0); err != nil || updated.VarsJSON != `{"v":1}` || st.GetSessionWIState(ctx, sSwipe.ID) != `{"w":1}` {
		t.Fatalf("swipe A->B->A final state failed: sess=%+v err=%v", updated, err)
	}
	events, _ := st.ListVariableEvents(ctx, sSwipe.ID, 20)
	if len(events) < 3 {
		t.Fatalf("expected swipe ledger entries for B->A->B->A, got %+v", events)
	}

	// 2) Branch from a turn tip, mutate each branch independently; fork copies snapshot and ledger.
	sBranch, _ := st.CreateSession(ctx, "s_matrix_branch", "card_matrix", "分支源", "", `{"v":0}`)
	_, _ = st.AppendTurn(ctx, sBranch.ID, "user", "建立分支", "")
	aBranch, err := st.CommitAssistantTurnState(ctx, sBranch.ID, "源回答", matrixState(`{"v":0}`, `{"w":0}`, `{"v":1}`, `{"w":1}`), `{"v":1}`, `{"w":1}`)
	if err != nil {
		t.Fatalf("Commit branch source: %v", err)
	}
	if _, err := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID: sBranch.ID, Source: "agent_tool", Reason: "source change",
		BeforeJSON: `{"v":0}`, AfterJSON: `{"v":1}`,
	}); err != nil {
		t.Fatalf("RecordVariableEvent source: %v", err)
	}
	fork, err := st.ForkSession(ctx, "s_matrix_fork", sBranch.ID, aBranch.ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if fork.VarsJSON != `{"v":1}` {
		t.Fatalf("fork snapshot vars mismatch: %s", fork.VarsJSON)
	}
	if err := st.UpdateSessionVars(ctx, sBranch.ID, `{"v":9}`); err != nil {
		t.Fatalf("update source vars: %v", err)
	}
	if err := st.UpdateSessionVars(ctx, fork.ID, `{"v":7}`); err != nil {
		t.Fatalf("update fork vars: %v", err)
	}
	srcAfter, _ := st.GetSession(ctx, sBranch.ID)
	forkAfter, _ := st.GetSession(ctx, fork.ID)
	if srcAfter.VarsJSON != `{"v":9}` || forkAfter.VarsJSON != `{"v":7}` {
		t.Fatalf("branch isolation failed: source=%s fork=%s", srcAfter.VarsJSON, forkAfter.VarsJSON)
	}
	forkEvents, _ := st.ListVariableEvents(ctx, fork.ID, 20)
	if len(forkEvents) == 0 {
		t.Fatalf("fork did not copy variable ledger")
	}

	// 3) Editing an old floor text does not rewrite world-state snapshots.
	beforeEdit, _ := st.GetSession(ctx, sBranch.ID)
	beforeEditWI := st.GetSessionWIState(ctx, sBranch.ID)
	if _, err := st.UpdateTurnContent(ctx, aBranch.ID, "只改文字不改账本"); err != nil {
		t.Fatalf("UpdateTurnContent: %v", err)
	}
	afterEdit, _ := st.GetSession(ctx, sBranch.ID)
	if afterEdit.VarsJSON != beforeEdit.VarsJSON || st.GetSessionWIState(ctx, sBranch.ID) != beforeEditWI {
		t.Fatalf("old floor edit mutated state unexpectedly: before=%s/%s after=%s/%s", beforeEdit.VarsJSON, beforeEditWI, afterEdit.VarsJSON, st.GetSessionWIState(ctx, sBranch.ID))
	}

	// 4) Rollback a rollback keeps both ledger entries and restores the pre-rollback value.
	sRoll, _ := st.CreateSession(ctx, "s_matrix_rollback", "card_matrix", "回滚矩阵", "", `{"gold":1}`)
	ev, err := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID: sRoll.ID, Source: "agent_tool", Reason: "spend",
		BeforeJSON: `{"gold":1}`, AfterJSON: `{"gold":0}`,
	})
	if err != nil {
		t.Fatalf("RecordVariableEvent rollback: %v", err)
	}
	if err := st.UpdateSessionVars(ctx, sRoll.ID, `{"gold":0}`); err != nil {
		t.Fatalf("UpdateSessionVars gold0: %v", err)
	}
	undo1, vars1, err := st.RollbackVariableEvent(ctx, sRoll.ID, ev.ID, false)
	if err != nil || undo1 == nil || vars1 != `{"gold":1}` {
		t.Fatalf("first rollback failed: ev=%+v vars=%s err=%v", undo1, vars1, err)
	}
	undo2, vars2, err := st.RollbackVariableEvent(ctx, sRoll.ID, undo1.ID, false)
	if err != nil || undo2 == nil || vars2 != `{"gold":0}` {
		t.Fatalf("rollback of rollback failed: ev=%+v vars=%s err=%v", undo2, vars2, err)
	}
	rollEvents, _ := st.ListVariableEvents(ctx, sRoll.ID, 20)
	if len(rollEvents) < 3 || rollEvents[0].Source != "ledger_rollback" || rollEvents[1].Source != "ledger_rollback" {
		t.Fatalf("rollback chain not audited: %+v", rollEvents)
	}

	// 5) Delete last assistant turn restores pre-turn vars/WI and removes only memories sourced from that floor.
	sDel, _ := st.CreateSession(ctx, "s_matrix_delete", "card_matrix", "删楼矩阵", "", `{"hp":10}`)
	_, _ = st.AppendTurn(ctx, sDel.ID, "user", "第一句", "")
	aDel1, err := st.CommitAssistantTurnState(ctx, sDel.ID, "第一答", matrixState(`{"hp":10}`, `{"clock":1}`, `{"hp":8}`, `{"clock":2}`), `{"hp":8}`, `{"clock":2}`)
	if err != nil {
		t.Fatalf("Commit delete a1: %v", err)
	}
	_, _ = st.AppendTurn(ctx, sDel.ID, "user", "第二句", "")
	aDel2, err := st.CommitAssistantTurnState(ctx, sDel.ID, "第二答", matrixState(`{"hp":8}`, `{"clock":2}`, `{"hp":3}`, `{"clock":3}`), `{"hp":3}`, `{"clock":3}`)
	if err != nil {
		t.Fatalf("Commit delete a2: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, "card_matrix", "fact", "删楼保留记忆", sDel.ID, aDel1.ID); err != nil {
		t.Fatalf("AddMemory floor1: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, "card_matrix", "fact", "删楼删除记忆", sDel.ID, aDel2.ID); err != nil {
		t.Fatalf("AddMemory floor2: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, "card_matrix", "fact", "别的会话不删", "other_matrix_session", aDel2.ID); err != nil {
		t.Fatalf("AddMemory other session: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, "other_matrix_card", "fact", "别的卡不删", sDel.ID, aDel2.ID); err != nil {
		t.Fatalf("AddMemory other card: %v", err)
	}
	if err := st.DeleteTurn(ctx, aDel2.ID, false); err != nil {
		t.Fatalf("DeleteTurn a2: %v", err)
	}
	gotDel, _ := st.GetSession(ctx, sDel.ID)
	if gotDel.VarsJSON != `{"hp":8}` || st.GetSessionWIState(ctx, sDel.ID) != `{"clock":2}` {
		t.Fatalf("delete a2 did not restore pre-state: vars=%s wi=%s", gotDel.VarsJSON, st.GetSessionWIState(ctx, sDel.ID))
	}
	memAfterDelete, _ := st.SearchMemories(ctx, "card_matrix", "", 50)
	joined := memoryContents(memAfterDelete)
	if strings.Contains(joined, "删楼删除记忆") || !strings.Contains(joined, "删楼保留记忆") || !strings.Contains(joined, "别的会话不删") {
		t.Fatalf("delete memory provenance scoping mismatch: %s", joined)
	}
	otherCardMem, _ := st.SearchMemories(ctx, "other_matrix_card", "", 10)
	if !strings.Contains(memoryContents(otherCardMem), "别的卡不删") {
		t.Fatalf("other card memory was incorrectly deleted: %+v", otherCardMem)
	}
	delEvents, _ := st.ListVariableEvents(ctx, sDel.ID, 10)
	if len(delEvents) == 0 || delEvents[0].Source != "turn_delete" {
		t.Fatalf("delete did not record turn_delete ledger: %+v", delEvents)
	}

	// 6) Ephemeral session stays out of SQLite; promote moves turns and current vars once.
	eph, err := st.CreateEphemeralSession(ctx, "tmp_matrix_eph", ScratchCardID, ScratchActiveName, "无痕矩阵", "", `{"v":0}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, eph.ID, "user", "无痕一句", "")
	_, err = st.CommitAssistantTurnState(ctx, eph.ID, "无痕回答", matrixState(`{"v":0}`, `{}`, `{"v":3}`, `{}`), `{"v":3}`, `{}`)
	if err != nil {
		t.Fatalf("Commit ephemeral: %v", err)
	}
	var persistedRows int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE session_id = ?`, eph.ID).Scan(&persistedRows); err != nil {
		t.Fatalf("count ephemeral turn rows: %v", err)
	}
	if persistedRows != 0 {
		t.Fatalf("ephemeral turns leaked into SQLite: %d", persistedRows)
	}
	promoted, promotedTurns, err := st.PromoteSession(ctx, eph.ID, "s_matrix_promoted", "")
	if err != nil || promoted == nil || promoted.VarsJSON != `{"v":3}` || len(promotedTurns) != 2 {
		t.Fatalf("promote mismatch: sess=%+v turns=%d err=%v", promoted, len(promotedTurns), err)
	}
	if _, err := st.GetSession(ctx, eph.ID); err == nil {
		t.Fatalf("old ephemeral session still accessible after promote")
	}
}

func TestEphemeralHistoryMatrixSwipeRollbackTruncateKeepsDiskClean(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "eph_matrix.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	eph, err := st.CreateEphemeralSession(ctx, "tmp_eph_matrix", ScratchCardID, ScratchActiveName, "无痕矩阵", "", `{"v":0}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, eph.ID, "user", "无痕出招", "")
	a, err := st.CommitAssistantTurnState(ctx, eph.ID, "无痕 A", matrixState(`{"v":0}`, `{"w":0}`, `{"v":1}`, `{"w":1}`), `{"v":1}`, `{"w":1}`)
	if err != nil {
		t.Fatalf("Commit ephemeral A: %v", err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, eph.ID, "无痕 B", nil, `{"v":0}`, `{"w":0}`, `{"v":2}`, `{"w":2}`); err != nil {
		t.Fatalf("ephemeral swipe B: %v", err)
	}
	got, _ := st.GetSession(ctx, eph.ID)
	if got.VarsJSON != `{"v":2}` || st.GetSessionWIState(ctx, eph.ID) != `{"w":2}` {
		t.Fatalf("ephemeral swipe B state mismatch: %s/%s", got.VarsJSON, st.GetSessionWIState(ctx, eph.ID))
	}
	for _, target := range []int{0, 1, 0} {
		_, updated, err := st.SwitchTurnSwipeWithSession(ctx, a.ID, target)
		if err != nil {
			t.Fatalf("ephemeral switch %d: %v", target, err)
		}
		wantV, wantW := `{"v":1}`, `{"w":1}`
		if target == 1 {
			wantV, wantW = `{"v":2}`, `{"w":2}`
		}
		if updated.VarsJSON != wantV || st.GetSessionWIState(ctx, eph.ID) != wantW {
			t.Fatalf("ephemeral swipe %d mismatch: %s/%s", target, updated.VarsJSON, st.GetSessionWIState(ctx, eph.ID))
		}
	}
	ev, _ := st.RecordVariableEvent(ctx, VariableEvent{
		SessionID: eph.ID, Source: "agent_tool", Reason: "eph spend",
		BeforeJSON: `{"v":1}`, AfterJSON: `{"v":9}`,
	})
	_ = st.UpdateSessionVars(ctx, eph.ID, `{"v":9}`)
	undo, restored, err := st.RollbackVariableEvent(ctx, eph.ID, ev.ID, false)
	if err != nil || undo == nil || restored != `{"v":1}` {
		t.Fatalf("ephemeral rollback failed: ev=%+v vars=%s err=%v", undo, restored, err)
	}
	if _, restored2, err := st.RollbackVariableEvent(ctx, eph.ID, undo.ID, false); err != nil || restored2 != `{"v":9}` {
		t.Fatalf("ephemeral rollback of rollback failed: vars=%s err=%v", restored2, err)
	}
	if err := st.DeleteTurn(ctx, a.ID, true); err != nil {
		t.Fatalf("ephemeral truncate: %v", err)
	}
	got, _ = st.GetSession(ctx, eph.ID)
	if got.VarsJSON != `{"v":0}` || st.GetSessionWIState(ctx, eph.ID) != `{"w":0}` {
		t.Fatalf("ephemeral truncate did not restore pre-state: %s/%s", got.VarsJSON, st.GetSessionWIState(ctx, eph.ID))
	}
	turns, _ := st.ListTurns(ctx, eph.ID)
	if len(turns) != 1 || turns[0].Role != "user" {
		t.Fatalf("ephemeral truncate should keep only the preceding user turn: %+v", turns)
	}
	events, _ := st.ListVariableEvents(ctx, eph.ID, 30)
	if len(events) < 5 {
		t.Fatalf("ephemeral ledger missing swipe/rollback/delete events: %+v", events)
	}
	var turnRows, eventRows, memRows int
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE session_id = ?`, eph.ID).Scan(&turnRows)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_var_events WHERE session_id = ?`, eph.ID).Scan(&eventRows)
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories WHERE source_session_id = ?`, eph.ID).Scan(&memRows)
	if turnRows != 0 || eventRows != 0 || memRows != 0 {
		t.Fatalf("ephemeral history leaked to disk: turns=%d events=%d mems=%d", turnRows, eventRows, memRows)
	}
}
