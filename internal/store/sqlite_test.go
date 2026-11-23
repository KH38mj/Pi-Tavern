package store

import (
	"context"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestStoreUpsertAndList(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory sqlite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	items := []card.CardSummary{
		{ID: "c1", FilePath: "/cards/b.png", FileSize: 100, ModTimeUnixNano: 1, Kind: card.KindCharacterCard, Spec: "chara_card_v3:3.0", Name: "Beta"},
		{ID: "c2", FilePath: "/cards/a.png", FileSize: 200, ModTimeUnixNano: 2, Kind: card.KindCharacterCard, Spec: "chara_card_v1", Name: "Alpha"},
	}
	if err := st.UpsertCardSummaries(ctx, items); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	got, err := st.ListCards(ctx)
	if err != nil {
		t.Fatalf("ListCards: %v", err)
	}
	if len(got) != 2 || got[0].Name != "Alpha" || got[1].Name != "Beta" {
		t.Fatalf("unexpected sorted cards: %+v", got)
	}
}

func TestStoreAtomicTurnCommitAndSwipeSnapshotRollback(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open memory sqlite: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, "c1", "TestCard", "T1", `{"hp":100}`, "hi")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "attack", ""); err != nil {
		t.Fatalf("AppendTurn user: %v", err)
	}
	st1 := `{"preVarsJson":"{\"hp\":100}","preWiStateJson":"{\"round\":1}","postVarsJson":"{\"hp\":80}","postWiStateJson":"{\"round\":2}"}`
	t1, err := st.CommitAssistantTurnState(ctx, sess.ID, "reply1", st1, `{"hp":80}`, `{"round":2}`)
	if err != nil || t1 == nil {
		t.Fatalf("CommitAssistantTurnState: %v", err)
	}
	// Swipe candidate 2 changes hp to 50
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "reply2", nil, `{"hp":100}`, `{"round":1}`, `{"hp":50}`, `{"round":3}`); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	// Switch back to swipe 0 -> must restore hp=80 and round=2
	_, updatedSess, err := st.SwitchTurnSwipeWithSession(ctx, t1.ID, 0)
	if err != nil || updatedSess == nil {
		t.Fatalf("SwitchTurnSwipeWithSession: %v", err)
	}
	if updatedSess.VarsJSON != `{"hp":80}` || st.GetSessionWIState(ctx, sess.ID) != `{"round":2}` {
		t.Fatalf("expected snapshot rollback to hp=80/round=2, got vars=%s wi=%s", updatedSess.VarsJSON, st.GetSessionWIState(ctx, sess.ID))
	}
}
