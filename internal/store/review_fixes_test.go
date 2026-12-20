package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestReviewBranchMemoryIsolationAndForkRemap(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "branch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardID := "card_branch_mem"
	a, err := st.CreateSession(ctx, "sess_branch_a", cardID, "A", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateSession(ctx, "sess_branch_b", cardID, "B", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	t1, _ := st.AppendTurn(ctx, a.ID, "assistant", "a1", "")
	mBefore, _ := st.AddMemoryWithMeta(ctx, cardID, "fact", "A-before", a.ID, t1.ID, 50, 0.8)
	t2, _ := st.AppendTurn(ctx, a.ID, "assistant", "a2", "")
	mAfter, _ := st.AddMemoryWithMeta(ctx, cardID, "fact", "A-after", a.ID, t2.ID, 50, 0.8)
	cardFact, _ := st.AddMemoryWithMeta(ctx, cardID, "fact", "card-shared", "legacy", 0, 50, 0.8)
	_, _ = st.AddMemoryWithMeta(ctx, cardID, "fact", "B-only", b.ID, 99, 50, 0.8)

	gotA, _ := st.SearchMemoriesVisible(ctx, cardID, a.ID, "", 50)
	gotB, _ := st.SearchMemoriesVisible(ctx, cardID, b.ID, "", 50)
	has := func(items []MemoryItem, id int64) bool {
		for _, m := range items {
			if m.ID == id {
				return true
			}
		}
		return false
	}
	if !has(gotA, mBefore.ID) || !has(gotA, mAfter.ID) || !has(gotA, cardFact.ID) {
		t.Fatalf("A visibility wrong: %+v", gotA)
	}
	if has(gotB, mBefore.ID) || has(gotB, mAfter.ID) || !has(gotB, cardFact.ID) {
		t.Fatalf("B leaked A memories or missed card fact: %+v", gotB)
	}
	// Regenerating t2 must not let t2's old candidate memory steer the new turn.
	ex, _ := st.SearchMemoriesVisibleExcludingTurn(ctx, cardID, a.ID, t2.ID, "", 50)
	if has(ex, mAfter.ID) || !has(ex, mBefore.ID) {
		t.Fatalf("regenerate exclusion wrong: %+v", ex)
	}

	if _, err := st.ForkSession(ctx, "sess_branch_a_fork", a.ID, t1.ID); err != nil {
		t.Fatal(err)
	}
	forkMemories, _ := st.SearchMemoriesVisible(ctx, cardID, "sess_branch_a_fork", "", 50)
	var copied *MemoryItem
	for i := range forkMemories {
		if forkMemories[i].Content == "A-before" {
			copied = &forkMemories[i]
		}
	}
	if copied == nil || copied.SourceSessionID != "sess_branch_a_fork" || copied.SourceTurnID == t1.ID {
		t.Fatalf("fork did not copy/remap memory provenance: %+v", forkMemories)
	}
	if has(forkMemories, mAfter.ID) {
		t.Fatalf("fork leaked post-branch memory: %+v", forkMemories)
	}
}

func TestReviewForkBranchPointSnapshotAndSharedForgetCopy(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forkpoint.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardID := "card_forkpoint"
	src, err := st.CreateSession(ctx, "sess_fork_src", cardID, "S", "", `{"hp":2}`)
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := st.AppendTurn(ctx, src.ID, "user", "Hello", "")
	a1State, _ := json.Marshal(map[string]string{"preVarsJson": `{"hp":0}`, "postVarsJson": `{"hp":1}`})
	a1, _ := st.AppendTurn(ctx, src.ID, "assistant", "a1", string(a1State))
	_, _ = st.AppendTurn(ctx, src.ID, "user", "u2", "")
	a2State, _ := json.Marshal(map[string]string{"preVarsJson": `{"hp":1}`, "postVarsJson": `{"hp":2}`})
	a2, _ := st.AppendTurn(ctx, src.ID, "assistant", "a2", string(a2State))
	memA1, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "floor1-mem", src.ID, a1.ID, 50, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "shared-forget-fact", "legacy", 0, 50, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO memory_forgets (card_id, memory_id, source_session_id, source_turn_id, source_swipe_index, active, created_at) VALUES (?, ?, ?, ?, 0, 1, 1)`, cardID, shared.ID, src.ID, a2.ID); err != nil {
		t.Fatal(err)
	}
	// Branching from the first user floor has no surviving snapshot; the fork must
	// use the first pruned floor's pre snapshot instead of the source current hp=2.
	forkUser, err := st.ForkSession(ctx, "sess_fork_user", src.ID, u1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if forkUser.VarsJSON != `{"hp":0}` {
		t.Fatalf("branch at user floor should restore pre snapshot hp=0, got %s", forkUser.VarsJSON)
	}
	forkA1, err := st.ForkSession(ctx, "sess_fork_a1", src.ID, a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if forkA1.VarsJSON != `{"hp":1}` {
		t.Fatalf("branch at a1 should inherit hp=1, got %s", forkA1.VarsJSON)
	}
	gotA1, err := st.SearchMemoriesVisible(ctx, cardID, forkA1.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var copied *MemoryItem
	for i := range gotA1 {
		if gotA1[i].Content == "floor1-mem" {
			copied = &gotA1[i]
		}
	}
	if copied == nil || copied.SourceSessionID != forkA1.ID || copied.SourceTurnID == memA1.SourceTurnID {
		t.Fatalf("fork should remap floor1 memory provenance: %+v", gotA1)
	}
	foundShared := false
	for _, m := range gotA1 {
		if m.ID == shared.ID {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatalf("fork at a1 should still see shared card fact (later tombstone excluded): %+v", gotA1)
	}
	forkA2, err := st.ForkSession(ctx, "sess_fork_a2", src.ID, a2.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotA2, err := st.SearchMemoriesVisible(ctx, cardID, forkA2.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range gotA2 {
		if m.ID == shared.ID || m.Content == "shared-forget-fact" {
			t.Fatalf("fork at a2 should inherit shared-fact tombstone: %+v", gotA2)
		}
	}
	// Deleting the source session must not delete the branch's copied memories.
	if err := st.DeleteSession(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	gotAfter, err := st.SearchMemoriesVisible(ctx, cardID, forkA1.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	stillCopied := false
	for _, m := range gotAfter {
		if m.Content == "floor1-mem" && m.SourceSessionID == forkA1.ID {
			stillCopied = true
		}
	}
	if !stillCopied {
		t.Fatalf("deleting source session removed branch memory: %+v", gotAfter)
	}
	// A different session on the same card still cannot see branch floor memories.
	other, _ := st.CreateSession(ctx, "sess_fork_other", cardID, "O", "", `{}`)
	gotOther, _ := st.SearchMemoriesVisible(ctx, cardID, other.ID, "", 50)
	for _, m := range gotOther {
		if m.SourceSessionID == forkA1.ID {
			t.Fatalf("other session leaked branch memory: %+v", gotOther)
		}
	}
}

func TestReviewCandidateMemoryForgetReversibleAcrossSwipes(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "swipe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardID := "card_swipe_mem"
	sess, _ := st.CreateSession(ctx, "sess_swipe", cardID, "S", "", `{"hp":100}`)
	// The target belongs to a real earlier floor, not a hardcoded id that could
	// collide with the candidate floor created below.
	priorTurn, err := st.AppendTurn(ctx, sess.ID, "assistant", "prior floor", "")
	if err != nil {
		t.Fatal(err)
	}
	target, _ := st.AddMemoryWithMeta(ctx, cardID, "fact", "target-fact", sess.ID, priorTurn.ID, 50, 0.8)
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "next question", ""); err != nil {
		t.Fatal(err)
	}

	// Candidate 0: no new memory. Candidate 1: save cand-fact and forget target.
	tx0, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx0, TurnCommitPayload{Content: "cand0", Regenerate: true}); err != nil {
		t.Fatal(err)
	}
	tx1, _ := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err := st.StageTurnOperation(ctx, tx1, "call_save", "memory_save", StagedMemoryPayload{Category: "fact", Content: "cand-fact", Importance: 70, Confidence: 0.9}); err != nil {
		t.Fatal(err)
	}
	if err := st.StageTurnOperation(ctx, tx1, "call_forget", "memory_forget", StagedMemoryPayload{MemoryID: target.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "cand1", Regenerate: true}); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.ListTurns(ctx, sess.ID)
	turnID := latest[len(latest)-1].ID
	if turnID == priorTurn.ID {
		t.Fatalf("test setup failed: candidate floor reused prior target turn id %d", turnID)
	}

	findContent := func(items []MemoryItem, c string) *MemoryItem {
		for i := range items {
			if items[i].Content == c {
				return &items[i]
			}
		}
		return nil
	}
	visible1, err := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	cand1 := findContent(visible1, "cand-fact")
	if cand1 == nil || cand1.SourceTurnID != turnID || cand1.SourceSwipeIdx != 1 || findContent(visible1, "target-fact") != nil {
		t.Fatalf("candidate1 memory/forget not applied or metadata wrong: %+v (floor %d)", visible1, turnID)
	}
	if got, err := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "cand", 50); err != nil || findContent(got, "cand-fact") == nil {
		t.Fatalf("keyword search missing candidate memory: %+v err=%v", got, err)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turnID, 0); err != nil {
		t.Fatal(err)
	}
	visible0, _ := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	if findContent(visible0, "cand-fact") != nil || findContent(visible0, "target-fact") == nil {
		t.Fatalf("switching to candidate0 did not reverse forget/add: %+v", visible0)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turnID, 1); err != nil {
		t.Fatal(err)
	}
	visibleBack, _ := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	if findContent(visibleBack, "cand-fact") == nil || findContent(visibleBack, "target-fact") != nil {
		t.Fatalf("switching back to candidate1 lost its memory/forget: %+v", visibleBack)
	}
}

func TestReviewSameFloorReplacementCandidatesMemoryIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "samefloor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardID := "card_samefloor"
	sess, _ := st.CreateSession(ctx, "sess_samefloor", cardID, "S", "", `{}`)
	tx0, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StageTurnOperation(ctx, tx0, "c0", "memory_save", StagedMemoryPayload{Category: "fact", Content: "shared-content", Importance: 40, Confidence: 0.8}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx0, TurnCommitPayload{Content: "cand0", Regenerate: true}); err != nil {
		t.Fatal(err)
	}
	tx1, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StageTurnOperation(ctx, tx1, "c1", "memory_save", StagedMemoryPayload{Category: "fact", Content: "shared-content", Importance: 90, Confidence: 0.9}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "cand1", Regenerate: true}); err != nil {
		t.Fatal(err)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	turnID := turns[len(turns)-1].ID
	visible, err := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var matches []MemoryItem
	for _, m := range visible {
		if m.Content == "shared-content" {
			matches = append(matches, m)
		}
	}
	if len(matches) != 1 || matches[0].SourceTurnID != turnID || matches[0].SourceSwipeIdx != 1 || matches[0].Importance != 90 {
		t.Fatalf("same-floor replacement should expose only active candidate memory: %+v", matches)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turnID, 0); err != nil {
		t.Fatal(err)
	}
	visible, _ = st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	matches = matches[:0]
	for _, m := range visible {
		if m.Content == "shared-content" {
			matches = append(matches, m)
		}
	}
	if len(matches) != 1 || matches[0].SourceSwipeIdx != 0 || matches[0].Importance != 40 {
		t.Fatalf("switching to candidate0 should restore its same-content memory: %+v", matches)
	}
	// Truncating candidate1 removes candidate1's memory row while candidate0 stays.
	if _, _, err := st.ReplaceTurnSwipes(ctx, turnID, []string{"cand0"}, 0); err != nil {
		t.Fatal(err)
	}
	visible, _ = st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 50)
	if len(visible) != 1 || visible[0].SourceSwipeIdx != 0 {
		t.Fatalf("replacing swipes should drop removed candidate memories: %+v", visible)
	}
}

func TestReviewDeleteWithoutSnapshotRejectsInFlightTurn(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "rev.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, _ := st.CreateSession(ctx, "sess_rev", "card_rev", "R", "", `{}`)
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "old", "")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteLastAssistantTurn(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "new", Regenerate: true}); !errors.Is(err, ErrTurnConflict) && !errors.Is(err, ErrTurnRevoked) {
		t.Fatalf("delete without snapshot must reject in-flight transaction, got %v", err)
	}
	if _, err := st.GetTurn(ctx, turn.ID); err == nil {
		t.Fatal("deleted turn resurrected after stale transaction rejection")
	}
}

func TestReviewCredentialScopeRequiresSameEndpointAndProtocol(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.SaveSettings(ctx, AppSettings{ProviderType: "openai", BaseURL: "https://a.example/v1", APIKey: "SYNTH-A", DefaultModel: "model-a"}); err != nil {
		t.Fatal(err)
	}
	// Same endpoint and protocol with blank key keeps the saved key.
	if _, err := st.SaveSettings(ctx, AppSettings{ProviderType: "openai", BaseURL: "https://a.example/v1/", APIKey: "", DefaultModel: "model-a"}); err != nil {
		t.Fatal(err)
	}
	same, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if same.APIKey != "SYNTH-A" {
		t.Fatalf("same scope should reuse key, got %q", same.APIKey)
	}
	// Same endpoint but different protocol must not reuse the credential.
	if _, err := st.SaveSettings(ctx, AppSettings{ProviderType: "gemini", BaseURL: "https://a.example/v1", APIKey: "", DefaultModel: "model-a"}); err != nil {
		t.Fatal(err)
	}
	protocolChanged, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if protocolChanged.APIKey != "" {
		t.Fatalf("protocol change leaked stored key: %q", protocolChanged.APIKey)
	}
}
