package store

import (
	"context"
	"errors"
	"testing"
)

func TestLegacyFreezeSelectedPagesUsesSelectedSnapshot(t *testing.T) {
	ctx := context.Background()
	st, err := Open(legacyMessageDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	turns, err := st.ListTurns(ctx, "legacy")
	if err != nil || len(turns) != 20 {
		t.Fatalf("turns=%d err=%v", len(turns), err)
	}
	frozen, err := st.FreezeSelectedPages(ctx, "legacy", turns)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range frozen {
		if p.Revision != 0 || !p.Selected {
			t.Fatalf("frozen[%d] = %+v", i, p)
		}
	}
	if frozen[0].Origin != "missing" || string(frozen[0].Value) != "{}" {
		t.Fatalf("no-snapshot floor = %+v", frozen[0])
	}
	if frozen[17].Origin != "snapshot" || string(frozen[17].Value) != legacyCoins100 || frozen[19].Origin != "snapshot" || string(frozen[19].Value) != legacyCoins118 {
		t.Fatalf("values %+v / %+v", frozen[17], frozen[19])
	}
	pages, err := st.MessagePages(ctx, "legacy", legacyTurn20ID)
	if err != nil || len(pages) != 2 {
		t.Fatalf("pages=%d err=%v", len(pages), err)
	}
	if pages[0].Origin != frozen[19].Origin || string(pages[0].Value) != string(frozen[19].Value) || pages[0].CandidateID != frozen[19].CandidateID {
		t.Fatalf("selected mismatch pages=%+v frozen=%+v", pages[0], frozen[19])
	}
	prevCandidate := frozen[19].CandidateID
	if _, _, err = st.SwitchTurnSwipeWithSession(ctx, legacyTurn20ID, 1); err != nil {
		t.Fatal(err)
	}
	turns, err = st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	frozen, err = st.FreezeSelectedPages(ctx, "legacy", turns)
	if err != nil {
		t.Fatal(err)
	}
	if string(frozen[19].Value) != legacyCoins125 || frozen[19].CandidateID == prevCandidate {
		t.Fatalf("switched page=%+v", frozen[19])
	}
	var stored int
	if err = st.db.QueryRow(`SELECT count(*) FROM message_state WHERE session_id='legacy'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("read persisted %d rows: %v", stored, err)
	}
}

func TestLegacyFreezeSelectedPagesMissingStoredEmptyAndWriteGate(t *testing.T) {
	ctx := context.Background()
	st, err := Open(legacyMessageDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	other, err := st.ListTurns(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := st.FreezeSelectedPages(ctx, "other", other)
	if err != nil {
		t.Fatal(err)
	}
	if frozen[0].Origin != "missing" || string(frozen[0].Value) != "{}" || frozen[0].Revision != 0 {
		t.Fatalf("missing frozen=%+v", frozen[0])
	}
	otherPages, err := st.MessagePages(ctx, "other", other[0].ID)
	if err != nil || otherPages[0].Origin != "missing" || string(otherPages[0].Value) != "{}" {
		t.Fatalf("missing pages=%+v err=%v", otherPages, err)
	}
	b := msgBindingFor("legacy")
	turns20, err := st.MessagePages(ctx, "legacy", legacyTurn20ID)
	if err != nil {
		t.Fatal(err)
	}
	selected := turns20[0]
	replace := msgRequest(t, "legacy", selected.CandidateID, legacyTurn20ID, selected.SelectionEpoch, 0, "legacy-replace", "message.replace", legacyCoins125)
	if _, err = st.WriteMessage(ctx, replace, b, b); !errors.Is(err, ErrMessageInit) {
		t.Fatalf("legacy replace err=%v", err)
	}
	init := msgRequest(t, "legacy", selected.CandidateID, legacyTurn20ID, selected.SelectionEpoch, 0, "legacy-init", "message.initialize", `{}`)
	if _, err = st.WriteMessage(ctx, init, b, b); err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	frozen, err = st.FreezeSelectedPages(ctx, "legacy", turns)
	if err != nil {
		t.Fatal(err)
	}
	if frozen[19].Origin != "stored" || string(frozen[19].Value) != "{}" || frozen[19].Revision != 1 {
		t.Fatalf("stored empty fell back: %+v", frozen[19])
	}
	if frozen[17].Origin != "snapshot" || string(frozen[17].Value) != legacyCoins100 {
		t.Fatalf("untouched legacy page changed: %+v", frozen[17])
	}
}

func TestLegacySnapshotShapeRejectedOnExplicitRead(t *testing.T) {
	ctx := context.Background()
	st, err := Open(legacyMessageDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.db.Exec(`UPDATE turns SET state_json=? WHERE session_id='legacy' AND id=18`, `{"postVarsJson":"[]"}`); err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.FreezeSelectedPages(ctx, "legacy", turns); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("freeze err=%v", err)
	}
	if _, err = st.MessagePages(ctx, "legacy", 18); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("pages err=%v", err)
	}
}
