package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// Review regression: swipe candidates own their own memories, switching back
// restores A, and deleting the assistant floor removes all candidates' facts.
func TestReviewSwipeMemoryIsolationAndRollback(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "review_swipe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "s_review_swipe", "card_review_swipe", "swipe", "", `{"score":0}`)
	if err != nil {
		t.Fatal(err)
	}
	commit := func(regenerate bool, content, mem string, score int) *Turn {
		t.Helper()
		tx, err := st.BeginTurnTransaction(ctx, sess.ID, map[bool]string{true: "regenerate", false: "send"}[regenerate], []string{"memory_store"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.StageTurnOperation(ctx, tx, "m_"+content, "memory_save", StagedMemoryPayload{
			Category: "story", Content: mem, SourceSessionID: sess.ID, Importance: 86, Confidence: 0.97,
		}); err != nil {
			t.Fatal(err)
		}
		vars := `{"score":` + string(rune('0'+score)) + `}`
		saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
			Content: content, StateJSON: `{"traces":[]}`, Regenerate: regenerate,
			PreVarsJSON: `{"score":0}`, PostVarsJSON: vars, VarsJSON: vars,
		})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	a := commit(false, "answer A", "story version 1", 1)
	commit(true, "answer B", "story version 2", 2)

	only := func(want string) {
		t.Helper()
		mems, err := st.SearchMemories(ctx, "card_review_swipe", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(mems) != 1 || mems[0].Content != want {
			t.Fatalf("expected only %q, got %+v", want, mems)
		}
		if mems[0].SourceTurnID != a.ID || mems[0].Importance != 86 || mems[0].Confidence != 0.97 {
			t.Fatalf("memory provenance/meta mismatch: %+v", mems[0])
		}
	}
	only("story version 2")
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, a.ID, 0); err != nil {
		t.Fatal(err)
	}
	only("story version 1")
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, a.ID, 1); err != nil {
		t.Fatal(err)
	}
	only("story version 2")
	if err := st.DeleteTurn(ctx, a.ID, false); err != nil {
		t.Fatal(err)
	}
	mems, _ := st.SearchMemories(ctx, "card_review_swipe", "", 10)
	if len(mems) != 0 {
		t.Fatalf("deleting assistant floor must remove all candidate memories: %+v", mems)
	}
}

// Review regression: forking from an earlier floor must inherit that floor's
// variables/events, not the source session's current future state.
func TestReviewForkInheritsPointInTimeState(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "review_fork.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, ephemeral := range []bool{false, true} {
		id := map[bool]string{true: EphemeralPrefix + "review_fork_tmp", false: "s_review_fork"}[ephemeral]
		var sess *Session
		if ephemeral {
			sess, err = st.CreateEphemeralSession(ctx, id, "card_review_fork", "Card", "fork", "", `{"score":0}`, "")
		} else {
			sess, err = st.CreateSession(ctx, id, "card_review_fork", "fork", "", `{"score":0}`)
		}
		if err != nil {
			t.Fatal(err)
		}
		tx1, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", nil)
		t1, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "one", StateJSON: `{"traces":[]}`, PostVarsJSON: `{"score":1}`, VarsJSON: `{"score":1}`})
		if err != nil {
			t.Fatal(err)
		}
		tx2, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", nil)
		if _, err := st.CommitTurnTransaction(ctx, tx2, TurnCommitPayload{Content: "two", StateJSON: `{"traces":[]}`, PostVarsJSON: `{"score":2}`, VarsJSON: `{"score":2}`}); err != nil {
			t.Fatal(err)
		}
		branchID := id + "_branch"
		br, err := st.ForkSession(ctx, branchID, sess.ID, t1.ID)
		if err != nil {
			t.Fatal(err)
		}
		if br.VarsJSON != `{"score":1}` {
			t.Fatalf("ephemeral=%v branch inherited future state %s", ephemeral, br.VarsJSON)
		}
		got, _ := st.GetSession(ctx, branchID)
		if got.VarsJSON != `{"score":1}` {
			t.Fatalf("ephemeral=%v branch state persisted as %s", ephemeral, got.VarsJSON)
		}
		turns, _ := st.ListTurns(ctx, branchID)
		if len(turns) != 1 {
			t.Fatalf("ephemeral=%v branch should keep 1 floor, got %d", ephemeral, len(turns))
		}
		evs, _ := st.ListVariableEvents(ctx, branchID, 20)
		for _, ev := range evs {
			if ev.AfterJSON == `{"score":2}` {
				t.Fatalf("ephemeral=%v branch copied future variable event: %+v", ephemeral, ev)
			}
		}
	}
}

// Review regression: editing the pending user floor bumps state revision so a
// stale streaming transaction cannot commit over the user's edit.
func TestReviewEditPendingUserInvalidatesTurnTransaction(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "review_edit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, _ := st.CreateSession(ctx, "s_review_edit", "card_review_edit", "edit", "", `{}`)
	u, _ := st.AppendTurn(ctx, sess.ID, "user", "original", `{}`)
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTurnContent(ctx, u.ID, "edited"); err != nil {
		t.Fatal(err)
	}
	_, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "stale reply", StateJSON: `{}`, PostVarsJSON: `{}`, VarsJSON: `{}`})
	if !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("expected ErrTurnConflict after pending user edit, got %v", err)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) != 1 || turns[0].Content != "edited" {
		t.Fatalf("stale reply leaked or edit lost: %+v", turns)
	}
}

// Review regression: a process restart revokes leftover staging transactions
// and deleting a session removes all transaction/tool argument/audit rows.
func TestReviewRestartRevokesStagingAndDeletePurgesTransactions(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "review_restart.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := st.CreateSession(ctx, "s_review_restart", "card_review_restart", "restart", "", `{}`)
	tx, _ := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars"})
	if _, err := st.AuthorizeTurnToolCall(ctx, tx, "call_crash", "update_vars", `{"patch":{"points":47}}`); err != nil {
		t.Fatal(err)
	}
	_ = st.StageTurnOperation(ctx, tx, "call_crash", "vars_patch", map[string]any{"patch": map[string]any{"points": 47}})
	_ = st.Close()

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	txs, _ := reopened.ListTurnTransactions(ctx, sess.ID, 10)
	if len(txs) != 1 || txs[0].Status != "revoked" {
		t.Fatalf("expected leftover staging revoked on open, got %+v", txs)
	}
	if err := reopened.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"turn_transactions", "turn_transaction_ops", "turn_tool_calls", "turn_audit"} {
		var n int
		if err := reopened.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("table %s still has %d rows (err=%v)", table, n, err)
		}
	}
}
