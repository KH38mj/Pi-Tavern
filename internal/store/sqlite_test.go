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
