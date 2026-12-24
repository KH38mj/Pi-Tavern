package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func newExternalEffectStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.db.Exec(externalEffectSchema); err != nil {
		t.Fatalf("install externalEffectSchema: %v", err)
	}
	return st, context.Background()
}

func extStageRun(t *testing.T, ctx context.Context, st *Store, sid string) *TurnTransaction {
	t.Helper()
	tx, err := st.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatalf("BeginTurnTransaction: %v", err)
	}
	return tx
}

func extAppendTurn(t *testing.T, ctx context.Context, st *Store, sid, role string) {
	t.Helper()
	if _, err := st.AppendTurn(ctx, sid, role, "合成消息", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
}

func extCounts(t *testing.T, ctx context.Context, st *Store, sid, runID string) (int, int, int) {
	t.Helper()
	pending, confirmed, unknown, err := st.ExternalEffectCounts(ctx, sid, runID)
	if err != nil {
		t.Fatalf("ExternalEffectCounts: %v", err)
	}
	return pending, confirmed, unknown
}

func TestExternalEffectReplayLifecycleAndUserTurn(t *testing.T) {
	st, ctx := newExternalEffectStore(t)
	const sid = "s_ext_1"
	if _, err := st.CreateSession(ctx, sid, "card_ext", "合成外部操作局", "", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	extAppendTurn(t, ctx, st, sid, "user")
	run1 := extStageRun(t, ctx, st, sid)
	args := map[string]any{"z": "合成参数", "a": map[string]any{"k": []any{1, "x"}}}
	op1, err := st.BeginExternalEffect(ctx, sid, run1.RunID, "call1", "tool_alpha", args)
	if err != nil || !strings.HasPrefix(op1, "ext_") || len(op1) < 20 {
		t.Fatalf("BeginExternalEffect op=%q err=%v", op1, err)
	}
	if p, c, u := extCounts(t, ctx, st, sid, run1.RunID); p != 1 || c != 0 || u != 0 {
		t.Fatalf("pending counts = %d/%d/%d", p, c, u)
	}
	// Same run+call can never dispatch twice, even with identical arguments.
	if _, err := st.BeginExternalEffect(ctx, sid, run1.RunID, "call1", "tool_alpha", args); !errors.Is(err, ErrExternalEffectReplay) {
		t.Fatalf("duplicate run+call err=%v", err)
	}
	if err := st.FinishExternalEffect(ctx, sid, run1.RunID, "call1", true); err != nil {
		t.Fatalf("Finish confirmed: %v", err)
	}
	if err := st.FinishExternalEffect(ctx, sid, run1.RunID, "call1", false); !errors.Is(err, ErrExternalEffectTransition) {
		t.Fatalf("second finish err=%v", err)
	}
	if p, c, u := extCounts(t, ctx, st, sid, run1.RunID); p != 0 || c != 1 || u != 0 {
		t.Fatalf("confirmed counts = %d/%d/%d", p, c, u)
	}
	// Same user turn, another run, same intent with different key order is replayed.
	run2 := extStageRun(t, ctx, st, sid)
	reordered := map[string]any{"a": map[string]any{"k": []any{1, "x"}}, "z": "合成参数"}
	if _, err := st.BeginExternalEffect(ctx, sid, run2.RunID, "call2", "tool_alpha", reordered); !errors.Is(err, ErrExternalEffectReplay) {
		t.Fatalf("confirmed same-turn replay err=%v", err)
	}
	// A new user turn permits the same confirmed intent again.
	extAppendTurn(t, ctx, st, sid, "user")
	run3 := extStageRun(t, ctx, st, sid)
	op3, err := st.BeginExternalEffect(ctx, sid, run3.RunID, "call3", "tool_alpha", args)
	if err != nil || op3 == "" || op3 == op1 {
		t.Fatalf("new user turn op=%q err=%v", op3, err)
	}
	if err := st.FinishExternalEffect(ctx, sid, run3.RunID, "call3", false); err != nil {
		t.Fatalf("Finish unknown: %v", err)
	}
	if p, c, u := extCounts(t, ctx, st, sid, run3.RunID); p != 0 || c != 0 || u != 1 {
		t.Fatalf("unknown counts = %d/%d/%d", p, c, u)
	}
	// Pending/unknown intents cannot be bypassed by a new user turn.
	extAppendTurn(t, ctx, st, sid, "user")
	run4 := extStageRun(t, ctx, st, sid)
	if _, err := st.BeginExternalEffect(ctx, sid, run4.RunID, "call4", "tool_alpha", args); !errors.Is(err, ErrExternalEffectReplay) {
		t.Fatalf("unknown cross-turn replay err=%v", err)
	}
	// Pending blocks a different run even before any receipt.
	op5, err := st.BeginExternalEffect(ctx, sid, run4.RunID, "call5", "tool_beta", map[string]any{"n": 1})
	if err != nil {
		t.Fatalf("Begin pending beta: %v", err)
	}
	_ = op5
	run5 := extStageRun(t, ctx, st, sid)
	if _, err := st.BeginExternalEffect(ctx, sid, run5.RunID, "call6", "tool_beta", map[string]any{"n": 1}); !errors.Is(err, ErrExternalEffectReplay) {
		t.Fatalf("pending cross-run replay err=%v", err)
	}
}

func TestExternalEffectRecoveryEphemeralAndCleanup(t *testing.T) {
	st, ctx := newExternalEffectStore(t)
	const sid = "s_ext_2"
	if _, err := st.CreateSession(ctx, sid, "card_ext", "合成恢复局", "", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	extAppendTurn(t, ctx, st, sid, "user")
	run1 := extStageRun(t, ctx, st, sid)
	sentinel := "RAW-SENTINEL-秘密参数"
	if _, err := st.BeginExternalEffect(ctx, sid, run1.RunID, "call1", "tool_gamma", map[string]any{"token": sentinel}); err != nil {
		t.Fatalf("BeginExternalEffect: %v", err)
	}
	// Recovery only commits through the caller's restart transaction.
	rb, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx rollback: %v", err)
	}
	if err := recoverExternalEffects(ctx, rb); err != nil {
		t.Fatalf("recover rollback: %v", err)
	}
	_ = rb.Rollback()
	if p, c, u := extCounts(t, ctx, st, sid, run1.RunID); p != 1 || c != 0 || u != 0 {
		t.Fatalf("rollback changed counts = %d/%d/%d", p, c, u)
	}
	rc, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx recover: %v", err)
	}
	if err := recoverExternalEffects(ctx, rc); err != nil {
		t.Fatalf("recoverExternalEffects: %v", err)
	}
	if err := rc.Commit(); err != nil {
		t.Fatalf("commit recovery: %v", err)
	}
	if p, c, u := extCounts(t, ctx, st, sid, run1.RunID); p != 0 || c != 0 || u != 1 {
		t.Fatalf("recovered counts = %d/%d/%d", p, c, u)
	}
	if err := st.FinishExternalEffect(ctx, sid, run1.RunID, "call1", true); !errors.Is(err, ErrExternalEffectTransition) {
		t.Fatalf("late confirm after recovery err=%v", err)
	}
	// Unknown results stay blocked even after a new user turn.
	extAppendTurn(t, ctx, st, sid, "user")
	run2 := extStageRun(t, ctx, st, sid)
	if _, err := st.BeginExternalEffect(ctx, sid, run2.RunID, "call2", "tool_gamma", map[string]any{"token": sentinel}); !errors.Is(err, ErrExternalEffectReplay) {
		t.Fatalf("unknown cross-turn replay err=%v", err)
	}
	// The table stores no raw tool name or arguments.
	rows, err := st.db.Query(`PRAGMA table_info(external_effect)`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if strings.Contains(name, "args") || strings.Contains(name, "tool") {
			t.Fatalf("raw column leaked into schema: %s", name)
		}
	}
	_ = rows.Close()
	var stored string
	if err := st.db.QueryRow(`SELECT group_concat(external_op_id||intent_digest||run_id||call_id, '|') FROM external_effect WHERE session_id=?`, sid).Scan(&stored); err != nil {
		t.Fatalf("dump external_effect: %v", err)
	}
	if strings.Contains(stored, sentinel) || strings.Contains(stored, "tool_gamma") {
		t.Fatalf("raw tool/args leaked: %s", stored)
	}
	// Only a live staging run of an existing formal session may dispatch.
	if _, err := st.BeginExternalEffect(ctx, "s_ext_missing", "run_missing", "call", "tool_gamma", nil); err == nil {
		t.Fatal("missing session must reject")
	}
	run3 := extStageRun(t, ctx, st, sid)
	if err := st.RevokeTurnTransaction(ctx, run3.RunID, "synthetic revoke"); err != nil {
		t.Fatalf("RevokeTurnTransaction: %v", err)
	}
	if _, err := st.BeginExternalEffect(ctx, sid, run3.RunID, "call3", "tool_delta", nil); err == nil {
		t.Fatal("revoked run must reject external dispatch")
	}
	// Ephemeral sessions never reach SQLite and reject writes.
	if _, err := st.BeginExternalEffect(ctx, "tmp_ext_eph", "run_eph", "call_eph", "tool_eph", nil); !errors.Is(err, ErrExternalEffectEphemeral) {
		t.Fatalf("ephemeral begin err=%v", err)
	}
	if err := st.FinishExternalEffect(ctx, "tmp_ext_eph", "run_eph", "call_eph", true); !errors.Is(err, ErrExternalEffectEphemeral) {
		t.Fatalf("ephemeral finish err=%v", err)
	}
	if p, c, u, err := st.ExternalEffectCounts(ctx, "tmp_ext_eph", "run_eph"); err != nil || p != 0 || c != 0 || u != 0 {
		t.Fatalf("ephemeral counts = %d/%d/%d err=%v", p, c, u, err)
	}
	// Deleting the session clears its external effect rows.
	if err := st.DeleteSession(ctx, sid); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	var left, eph int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM external_effect WHERE session_id=?`, sid).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows after delete = %d err=%v", left, err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM external_effect WHERE session_id LIKE 'tmp_%'`).Scan(&eph); err != nil || eph != 0 {
		t.Fatalf("ephemeral rows persisted = %d err=%v", eph, err)
	}
	if _, err := st.db.Exec(externalEffectSchema); err != nil {
		t.Fatalf("schema must be idempotent: %v", err)
	}
}

func TestExternalInterruptionAtStoryBoundary(t *testing.T) {
	for _, op := range []string{"cancel", "recover", "conflict"} {
		t.Run(op, func(t *testing.T) {
			st, ctx := newExternalEffectStore(t)
			const sid = "fx"
			if _, err := st.CreateSession(ctx, sid, "card", "test", "", "{}"); err != nil {
				t.Fatal(err)
			}
			tx := extStageRun(t, ctx, st, sid)
			if _, err := st.BeginExternalEffect(ctx, sid, tx.RunID, "secret-call", "example", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "unfinished"}); !errors.Is(err, ErrTurnTransaction) {
				t.Fatalf("pending commit: %v", err)
			}
			var err error
			switch op {
			case "cancel":
				err = st.RevokeTurnTransaction(ctx, tx.RunID, "cancel")
			case "recover":
				err = st.recoverStagedTurns(ctx)
			case "conflict":
				extAppendTurn(t, ctx, st, sid, "user")
				_, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "stale"})
				if !errors.Is(err, ErrTurnConflict) {
					t.Fatalf("conflict: %v", err)
				}
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			if p, c, u := extCounts(t, ctx, st, sid, tx.RunID); p != 0 || c != 0 || u != 1 {
				t.Fatalf("unresolved: %d/%d/%d", p, c, u)
			}
			if err := st.FinishExternalEffect(ctx, sid, tx.RunID, "secret-call", true); !errors.Is(err, ErrExternalEffectTransition) {
				t.Fatalf("late: %v", err)
			}
		})
	}
}
