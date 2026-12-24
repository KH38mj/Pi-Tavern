package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/activity"
)

func mustListRunActivity(t *testing.T, ctx context.Context, st *Store, sid string) []RunActivity {
	t.Helper()
	items, err := st.ListRunActivity(ctx, sid)
	if err != nil {
		t.Fatalf("ListRunActivity(%s): %v", sid, err)
	}
	if items == nil {
		t.Fatal("ListRunActivity must return an empty slice, not nil")
	}
	return items
}

func runActivityJSON(t *testing.T, items []RunActivity) string {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal activity view: %v", err)
	}
	return string(raw)
}

func requireNoSentinels(t *testing.T, blob string, sentinels ...string) {
	t.Helper()
	for _, s := range sentinels {
		if strings.Contains(blob, s) {
			t.Fatalf("activity view leaked %q: %s", s, blob)
		}
	}
}

func TestRunActivityStoryLifecycleAndToolProjection(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_proj")
	tx1, err := st.BeginTurnTransaction(ctx, "s_proj", "send", []string{"update_vars", "memory_store"})
	if err != nil {
		t.Fatalf("Begin tx1: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx1, "call-upd-SECRET", "update_vars", `{"patch":{"k":"PRIVATE_ARGS"}}`); err != nil {
		t.Fatalf("Authorize update_vars: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx1, "call-upd-SECRET", "PRIVATE_RESULT", "completed"); err != nil {
		t.Fatalf("Complete update_vars: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx1, "call-mem-SECRET", "memory_store", `{"action":"search","query":"PRIVATE_Q"}`); err != nil {
		t.Fatalf("Authorize memory_store: %v", err)
	}
	if err := st.CompleteTurnToolCall(ctx, tx1, "call-mem-SECRET", "PRIVATE_RESULT", "completed"); err != nil {
		t.Fatalf("Complete memory_store: %v", err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "合成回复", StateJSON: "{}", VarsJSON: "{}"})
	if err != nil {
		t.Fatalf("Commit tx1: %v", err)
	}
	tx2, err := st.BeginTurnTransaction(ctx, "s_proj", "send", nil)
	if err != nil {
		t.Fatalf("Begin tx2: %v", err)
	}
	if _, err := st.db.Exec(`UPDATE sessions SET state_revision=state_revision+1 WHERE id='s_proj'`); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "冲突", StateJSON: "{}", VarsJSON: "{}"}); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("want ErrTurnConflict, got %v", err)
	}
	items := mustListRunActivity(t, ctx, st, "s_proj")
	if len(items) != 2 {
		t.Fatalf("want 2 runs, got %+v", items)
	}
	rej, com := items[0], items[1]
	if rej.RunID != tx2.RunID || rej.Story != "rejected" || rej.TurnID != 0 || rej.CandidateID != "" || rej.EndedAt <= 0 || rej.Truncated || len(rej.Tools) != 0 {
		t.Fatalf("unexpected rejected run: %+v", rej)
	}
	if com.RunID != tx1.RunID || com.Story != "committed" || com.TurnID != saved.ID || com.CandidateID == "" || com.StartedAt <= 0 || com.EndedAt <= 0 {
		t.Fatalf("unexpected committed run: %+v", com)
	}
	if len(com.Tools) != 2 {
		t.Fatalf("want 2 tools, got %+v", com.Tools)
	}
	upd, mem := com.Tools[0], com.Tools[1]
	if upd.Kind != "update_vars" || upd.Permission != "write" || upd.Status != "returned" || upd.Seq <= 0 || upd.StartedAt <= 0 || upd.EndedAt <= 0 {
		t.Fatalf("unexpected update_vars tool: %+v", upd)
	}
	if mem.Kind != "memory_store" || mem.Permission != "read" || mem.Status != "returned" || mem.Seq <= upd.Seq || mem.StartedAt <= 0 || mem.EndedAt <= 0 {
		t.Fatalf("unexpected memory_store tool: %+v", mem)
	}
	blob := runActivityJSON(t, items)
	requireNoSentinels(t, blob, "SECRET", "PRIVATE_")
	if strings.Contains(blob, `"tools":null`) {
		t.Fatalf("tools must be an array: %s", blob)
	}
}

func TestRunActivityInterruptedToolProjectsCancelled(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_int")
	tx, err := st.BeginTurnTransaction(ctx, "s_int", "send", []string{"recall_history"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "call-run-SECRET", "recall_history", `{"query":"PRIVATE_QUERY"}`); err != nil {
		t.Fatalf("Authorize recall_history: %v", err)
	}
	if err := st.recoverStagedTurns(ctx); err != nil {
		t.Fatalf("recoverStagedTurns: %v", err)
	}
	items := mustListRunActivity(t, ctx, st, "s_int")
	if len(items) != 1 {
		t.Fatalf("want 1 interrupted run, got %+v", items)
	}
	run := items[0]
	if run.RunID != tx.RunID || run.Story != "revoked" || run.TurnID != 0 || run.CandidateID != "" || run.EndedAt <= 0 || len(run.Tools) != 1 {
		t.Fatalf("unexpected interrupted run: %+v", run)
	}
	tool := run.Tools[0]
	if tool.Kind != "recall_history" || tool.Permission != "read" || tool.Status != "cancelled" || tool.Seq <= 0 || tool.StartedAt <= 0 || tool.EndedAt <= 0 {
		t.Fatalf("unexpected interrupted tool: %+v", tool)
	}
	requireNoSentinels(t, runActivityJSON(t, items), "SECRET", "PRIVATE_")
}

func TestRunActivityDeniedUsesDenyCursorWithoutLeakingPayload(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_deny")
	tx, err := st.BeginTurnTransaction(ctx, "s_deny", "send", []string{"memory_store"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	raw := "call-deny-PRIVATE-ID"
	now := time.Now().UnixMilli()
	if _, err := st.db.Exec(`INSERT INTO turn_tool_calls(run_id,call_id,tool_name,args_hash,args_json,status,result_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		tx.RunID, raw, "memory_store", "sha256:aa", `{"action":"save","content":"PRIVATE_ARGS"}`, "running", "PRIVATE_RESULT", now, now); err != nil {
		t.Fatalf("seed turn_tool_calls: %v", err)
	}
	appendActivity(t, ctx, st, activity.Event{
		SessionID:       "s_deny",
		RunID:           tx.RunID,
		OperationID:     toolActivityOperationID(tx.RunID, raw),
		CallID:          toolActivityCallID(raw),
		ArgsDigest:      "sha256:" + strings.Repeat("a", 64),
		SourceKind:      activity.SourceTool,
		SourceVersion:   toolActivitySourceVersion,
		PermissionClass: activity.PermissionWrite,
		Action:          activity.ActionDeny,
		ResultClass:     activity.ResultDenied,
		StartedAt:       now,
		EndedAt:         now,
	})
	items := mustListRunActivity(t, ctx, st, "s_deny")
	if len(items) != 1 || len(items[0].Tools) != 1 {
		t.Fatalf("want one denied tool, got %+v", items)
	}
	tool := items[0].Tools[0]
	if tool.Seq != 2 || tool.Kind != "memory_store" || tool.Permission != "write" || tool.Status != "denied" || tool.StartedAt != now || tool.EndedAt != now {
		t.Fatalf("unexpected denied tool: %+v", tool)
	}
	requireNoSentinels(t, runActivityJSON(t, items), raw, "PRIVATE_", "call-deny")
}

func TestRunActivitySameToolNamesAndWhitelistPollution(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_pollute")
	tx, err := st.BeginTurnTransaction(ctx, "s_pollute", "send", []string{"*"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	calls := []struct{ raw, tool, args, result, status string }{
		{"raw-a-PRIVATE", "update_vars", `{"patch":{"secret":"ARGS_SENTINEL"}}`, "RESULT_SENTINEL", "completed"},
		{"raw-b-PRIVATE", "update_vars", `{"patch":{"secret":"ARGS_SENTINEL2"}}`, "RESULT_SENTINEL2", "failed"},
		{"raw-c-PRIVATE", "preset_tool", `{"name":"PRIVATE_PRESET"}`, "RESULT_SENTINEL3", "completed"},
		{"raw-mcp-PRIVATE", "mcp__hidden_sentinel", `{"token":"ARGS_SENTINEL4"}`, "RESULT_SENTINEL4", "completed"},
		{"raw-unknown", "secret_sentinel_tool", `{}`, "RESULT_SENTINEL5", "completed"},
	}
	for _, c := range calls {
		if _, err := st.AuthorizeTurnToolCall(ctx, tx, c.raw, c.tool, c.args); err != nil {
			t.Fatalf("Authorize %s: %v", c.tool, err)
		}
		if err := st.CompleteTurnToolCall(ctx, tx, c.raw, c.result, c.status); err != nil {
			t.Fatalf("Complete %s: %v", c.tool, err)
		}
	}
	items := mustListRunActivity(t, ctx, st, "s_pollute")
	if len(items) != 1 || len(items[0].Tools) != 3 {
		t.Fatalf("want 3 whitelisted local tools, got %+v", items)
	}
	tools := items[0].Tools
	if tools[0].Kind != "update_vars" || tools[0].Status != "returned" || tools[0].Permission != "write" {
		t.Fatalf("unexpected first tool: %+v", tools[0])
	}
	if tools[1].Kind != "update_vars" || tools[1].Status != "failed" || tools[1].Seq <= tools[0].Seq {
		t.Fatalf("unexpected second tool: %+v", tools[1])
	}
	if tools[2].Kind != "other" || tools[2].Status != "returned" || tools[2].Seq <= tools[1].Seq {
		t.Fatalf("unexpected preset tool: %+v", tools[2])
	}
	requireNoSentinels(t, runActivityJSON(t, items), "PRIVATE", "SENTINEL", "mcp__", "secret_sentinel_tool", "raw-")
}

func TestRunActivityIsolationEphemeralAndScratch(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_iso_a")
	createActivitySession(t, ctx, st, "s_iso_b")
	txA, err := st.BeginTurnTransaction(ctx, "s_iso_a", "send", []string{"card_lore"})
	if err != nil {
		t.Fatalf("Begin A: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, txA, "call-a-PRIVATE", "card_lore", `{"query":"q"}`); err != nil {
		t.Fatalf("Authorize A: %v", err)
	}
	txB, err := st.BeginTurnTransaction(ctx, "s_iso_b", "send", []string{"card_lore"})
	if err != nil {
		t.Fatalf("Begin B: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, txB, "call-b-PRIVATE", "card_lore", `{"query":"q"}`); err != nil {
		t.Fatalf("Authorize B: %v", err)
	}
	a := mustListRunActivity(t, ctx, st, "s_iso_a")
	if len(a) != 1 || a[0].RunID != txA.RunID || len(a[0].Tools) != 1 {
		t.Fatalf("unexpected session A view: %+v", a)
	}
	b := mustListRunActivity(t, ctx, st, "s_iso_b")
	if len(b) != 1 || b[0].RunID != txB.RunID || len(b[0].Tools) != 1 {
		t.Fatalf("unexpected session B view: %+v", b)
	}
	requireNoSentinels(t, runActivityJSON(t, a), txB.RunID, "call-b-PRIVATE")
	if _, err := st.CreateEphemeralSession(ctx, "tmp_view", "card_eph", "无痕", "标题", "", "{}", ""); err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	if _, err := st.BeginTurnTransaction(ctx, "tmp_view", "send", []string{"card_lore"}); err != nil {
		t.Fatalf("Begin ephemeral: %v", err)
	}
	if eph := mustListRunActivity(t, ctx, st, "tmp_view"); len(eph) != 0 {
		t.Fatalf("ephemeral view must be empty, got %+v", eph)
	}
	if _, err := st.CreateSession(ctx, "s_scratch_view", ScratchCardID, "灵感", "", "{}"); err != nil {
		t.Fatalf("CreateSession scratch: %v", err)
	}
	txS, err := st.BeginTurnTransaction(ctx, "s_scratch_view", "send", []string{"memory_store"})
	if err != nil {
		t.Fatalf("Begin scratch: %v", err)
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, txS, "call-scratch", "memory_store", `{"action":"search"}`); err != nil {
		t.Fatalf("Authorize scratch: %v", err)
	}
	if scratch := mustListRunActivity(t, ctx, st, "s_scratch_view"); len(scratch) != 0 {
		t.Fatalf("scratch view must be empty, got %+v", scratch)
	}
	if unknown := mustListRunActivity(t, ctx, st, "s_missing_view"); len(unknown) != 0 {
		t.Fatalf("missing session view must be empty, got %+v", unknown)
	}
}

func TestRunActivityOrdersRecentStageRunsAndLimitsPerRunTools(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "s_order")
	runs := make([]string, 0, 101)
	var lastTx *TurnTransaction
	for i := 0; i < 101; i++ {
		tx, err := st.BeginTurnTransaction(ctx, "s_order", "send", []string{"update_vars"})
		if err != nil {
			t.Fatalf("Begin %d: %v", i, err)
		}
		runs = append(runs, tx.RunID)
		lastTx = tx
	}
	items := mustListRunActivity(t, ctx, st, "s_order")
	if len(items) != 100 {
		t.Fatalf("want 100 recent stage runs, got %d", len(items))
	}
	if items[0].RunID != runs[100] || items[99].RunID != runs[1] {
		t.Fatalf("runs not ordered newest first: first=%s last=%s", items[0].RunID, items[99].RunID)
	}
	first := items[0]
	if first.Story != "staging" || first.TurnID != 0 || first.CandidateID != "" || first.EndedAt != 0 || first.StartedAt <= 0 || first.Truncated || len(first.Tools) != 0 {
		t.Fatalf("unexpected staging defaults: %+v", first)
	}
	for i := 0; i < 101; i++ {
		raw := fmt.Sprintf("bulk-call-%03d", i)
		if _, err := st.AuthorizeTurnToolCall(ctx, lastTx, raw, "update_vars", `{"patch":{"n":1}}`); err != nil {
			t.Fatalf("Authorize bulk %d: %v", i, err)
		}
		if err := st.CompleteTurnToolCall(ctx, lastTx, raw, "ok", "completed"); err != nil {
			t.Fatalf("Complete bulk %d: %v", i, err)
		}
	}
	items = mustListRunActivity(t, ctx, st, "s_order")
	if len(items) != 100 {
		t.Fatalf("want 100 runs after tools, got %d", len(items))
	}
	if len(items[0].Tools) != 100 || !items[0].Truncated {
		t.Fatalf("want 100 tools truncated, got len=%d truncated=%v", len(items[0].Tools), items[0].Truncated)
	}
	for i, tool := range items[0].Tools {
		if tool.Kind != "update_vars" || tool.Status != "returned" || tool.Seq <= 0 {
			t.Fatalf("unexpected bulk tool %d: %+v", i, tool)
		}
		if i > 0 && tool.Seq <= items[0].Tools[i-1].Seq {
			t.Fatalf("tool seq not ascending at %d: %+v", i, items[0].Tools)
		}
	}
}

func TestRunActivityDeniedLocalCallIsTerminal(t *testing.T) {
	st, ctx := newActivityStore(t)
	createActivitySession(t, ctx, st, "deny_local")
	tx, err := st.BeginTurnTransaction(ctx, "deny_local", "send", []string{"card_lore"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.AuthorizeTurnToolCall(ctx, tx, "secret-call", "memory_store", `{"action":"search","query":"secret-query"}`); !errors.Is(err, ErrToolNotAllowed) {
			t.Fatalf("not rejected: %v", err)
		}
	}
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "secret-call", "card_lore", `{}`); !errors.Is(err, ErrCallIDConflict) {
		t.Fatalf("denied ID reused: %v", err)
	}
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "test"); err != nil {
		t.Fatal(err)
	}
	items := mustListRunActivity(t, ctx, st, "deny_local")
	if len(items) != 1 || len(items[0].Tools) != 1 || items[0].Tools[0].Status != "denied" || items[0].Tools[0].Permission != "read" {
		t.Fatalf("bad denial %+v", items)
	}
	requireNoSentinels(t, runActivityJSON(t, items), "secret-")
	var body string
	if err := st.db.QueryRow(`SELECT args_json FROM turn_tool_calls WHERE run_id=?`, tx.RunID).Scan(&body); err != nil || body != "" {
		t.Fatal("denied payload retained or missing")
	}
	mustReplay(t, toolEvents(t, ctx, st, tx.SessionID, tx.RunID))
}
