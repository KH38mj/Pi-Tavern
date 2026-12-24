package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func ramTestBinding(sessionID, actorID string) MessageBinding {
	return MessageBinding{
		SessionID:  sessionID,
		ActorID:    actorID,
		GrantID:    "g1",
		FrameEpoch: 1,
		GrantEpoch: 1,
		ExpiresAt:  time.Now().Add(time.Hour).UnixMilli(),
	}
}

func ramTestWrite(op, candidateID string, epoch, base int64, action, value string) MessageWrite {
	return MessageWrite{
		Version:        1,
		SessionID:      "s1",
		TurnID:         10,
		CandidateID:    candidateID,
		SelectionEpoch: epoch,
		OperationID:    op,
		BaseRevision:   base,
		Action:         action,
		Value:          json.RawMessage(value),
	}
}

func ramTestPages() *ramPages {
	return &ramPages{pages: map[int64][]MessagePage{
		10: {
			{SessionID: "s1", TurnID: 10, CandidateID: "cA", SelectionEpoch: 1, Selected: true, Revision: 1, Origin: "stored", Value: json.RawMessage(`{}`)},
			{SessionID: "s1", TurnID: 10, CandidateID: "cB", SelectionEpoch: 1, Selected: false, Revision: 1, Origin: "stored", Value: json.RawMessage(`{}`)},
		},
	}}
}

func TestRamPagesReadIsDetachedCopy(t *testing.T) {
	ram := ramTestPages()
	got, err := ram.read(10)
	if err != nil || len(got) != 2 || got[0].CandidateID != "cA" || !got[0].Selected {
		t.Fatalf("read initial = %+v err=%v", got, err)
	}
	got[0].Selected = false
	got[0].Value[0] = '['
	got[0].CandidateID = "mutated"
	again, err := ram.read(10)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Selected != true || again[0].CandidateID != "cA" || string(again[0].Value) != "{}" {
		t.Fatalf("read must deep copy, got %+v", again[0])
	}
	if _, err := ram.read(99); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("read missing err = %v, want sql.ErrNoRows", err)
	}
}

func TestRamPagesWriteReplayAndGuards(t *testing.T) {
	ram := ramTestPages()
	b := ramTestBinding("s1", "actor1")
	m := ramTestWrite("op1", "cA", 1, 1, "message.replace", `{"hp":3}`)
	rec, err := ram.write(m, b, b, true)
	if err != nil || rec != (MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}) {
		t.Fatalf("write = %+v err=%v", rec, err)
	}
	pages, _ := ram.read(10)
	if pages[0].Revision != 2 || string(pages[0].Value) != `{"hp":3}` || pages[0].Origin != "stored" {
		t.Fatalf("written page = %+v", pages[0])
	}
	if pages[1].Revision != 1 || string(pages[1].Value) != "{}" {
		t.Fatalf("other page changed: %+v", pages[1])
	}
	replay, err := ram.write(m, b, b, true)
	if err != nil || replay != rec {
		t.Fatalf("replay = %+v err=%v", replay, err)
	}
	if pages, _ = ram.read(10); pages[0].Revision != 2 || len(ram.receipts) != 1 {
		t.Fatalf("replay mutated page=%+v receipts=%d", pages[0], len(ram.receipts))
	}
	changed := m
	changed.Value = json.RawMessage(`{"hp":4}`)
	if _, err := ram.write(changed, b, b, true); !errors.Is(err, ErrMessageOperation) {
		t.Fatalf("same op different payload err=%v", err)
	}
	b2 := ramTestBinding("s1", "actor2")
	if _, err := ram.write(m, b2, b2, true); !errors.Is(err, ErrMessageOperation) {
		t.Fatalf("same op different actor err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op2", "cA", 1, 1, "message.replace", `{}`), b, b, true); !errors.Is(err, ErrMessageConflict) {
		t.Fatalf("stale base err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op3", "cA", 2, 2, "message.replace", `{}`), b, b, true); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("wrong epoch err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op4", "cB", 1, 1, "message.replace", `{}`), b, b, true); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("nonselected candidate err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op5", "missing", 1, 1, "message.replace", `{}`), b, b, true); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("missing candidate err=%v", err)
	}
	other := ramTestBinding("s2", "actor1")
	if _, err := ram.write(ramTestWrite("op6", "cA", 1, 2, "message.replace", `{}`), other, other, true); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("cross session err=%v", err)
	}
	expired := b
	expired.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
	if _, err := ram.write(ramTestWrite("op7", "cA", 1, 2, "message.replace", `{}`), expired, expired, true); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("expired binding err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op8", "cA", 1, 2, "message.replace", `{}`), b, b2, true); !errors.Is(err, ErrMessageDenied) {
		t.Fatalf("presented mismatch err=%v", err)
	}
	if _, err := ram.write(ramTestWrite("op9", "cA", 1, 2, "message.replace", `{}`), b, b, false); !errors.Is(err, ErrMessageFork) {
		t.Fatalf("non-tail err=%v", err)
	}
	bad := ramTestWrite("op10", "cA", 1, 2, "message.replace", `{}`)
	bad.Version = 2
	if _, err := ram.write(bad, b, b, true); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("bad shape err=%v", err)
	}
}

func TestRamPagesInitializeOldSnapshotAndErrors(t *testing.T) {
	ram := &ramPages{pages: map[int64][]MessagePage{
		20: {{SessionID: "s1", TurnID: 20, CandidateID: "cOld", SelectionEpoch: 1, Selected: true, Revision: 0, Origin: "snapshot", Value: json.RawMessage(`{"legacy":1}`)}},
	}}
	b := ramTestBinding("s1", "actor1")
	base := ramTestWrite("rep1", "cOld", 1, 0, "message.replace", `{"fresh":2}`)
	base.TurnID = 20
	if _, err := ram.write(base, b, b, true); !errors.Is(err, ErrMessageInit) {
		t.Fatalf("replace on rev0 err=%v", err)
	}
	init := base
	init.OperationID = "init1"
	init.Action = "message.initialize"
	rec, err := ram.write(init, b, b, true)
	if err != nil || rec.Revision != 1 || rec.Origin != "stored" {
		t.Fatalf("initialize = %+v err=%v", rec, err)
	}
	pages, _ := ram.read(20)
	if string(pages[0].Value) != `{"fresh":2}` || pages[0].Revision != 1 {
		t.Fatalf("initialized page = %+v", pages[0])
	}
	again := init
	again.OperationID = "init2"
	if _, err := ram.write(again, b, b, true); !errors.Is(err, ErrMessageConflict) {
		t.Fatalf("second initialize rev0 err=%v", err)
	}
	again.BaseRevision = 1
	if _, err := ram.write(again, b, b, true); !errors.Is(err, ErrMessageConflict) {
		t.Fatalf("initialize on rev1 err=%v", err)
	}
	bad := init
	bad.OperationID = "init3"
	bad.Value = json.RawMessage(`[]`)
	if _, err := ram.write(bad, b, b, true); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("non-object initialize err=%v", err)
	}
	missing := base
	missing.TurnID = 99
	missing.OperationID = "init4"
	missing.Action = "message.initialize"
	if _, err := ram.write(missing, b, b, true); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("missing turn err=%v", err)
	}
}

func TestRamPagesReorderAtomicAndBumpsEpochs(t *testing.T) {
	ram := &ramPages{pages: map[int64][]MessagePage{
		10: {
			{SessionID: "s1", TurnID: 10, CandidateID: "cA", SelectionEpoch: 1, Selected: true, Revision: 1, Origin: "stored", Value: json.RawMessage(`{"a":1}`)},
			{SessionID: "s1", TurnID: 10, CandidateID: "cB", SelectionEpoch: 1, Selected: false, Revision: 1, Origin: "stored", Value: json.RawMessage(`{"b":2}`)},
			{SessionID: "s1", TurnID: 10, CandidateID: "cC", SelectionEpoch: 1, Selected: false, Revision: 1, Origin: "stored", Value: json.RawMessage(`{"c":3}`)},
		},
	}}
	b := ramTestBinding("s1", "actor1")
	m := ramTestWrite("op1", "cA", 1, 1, "message.replace", `{"a":9}`)
	if _, err := ram.write(m, b, b, true); err != nil {
		t.Fatal(err)
	}
	badIDs := [][]string{
		{"0", "1"}, {"0", "0", "1"}, {"0", "1", "3"},
		{"-1", "0", "1"}, {"01", "0", "2"}, {"cA", "cB", "cC"},
	}
	for _, ids := range badIDs {
		if _, _, err := ram.reorder(10, 1, ids); !errors.Is(err, ErrMessageShape) {
			t.Fatalf("reorder ids=%v err=%v, want invalid_shape", ids, err)
		}
	}
	if _, _, err := ram.reorder(10, 2, []string{"2", "0", "1"}); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("stale epoch reorder err=%v", err)
	}
	before, _ := ram.read(10)
	if len(before) != 3 || before[0].CandidateID != "cA" || before[0].SelectionEpoch != 1 || string(before[0].Value) != `{"a":9}` {
		t.Fatalf("failed reorder mutated pages: %+v", before)
	}
	selected, oldSlots, err := ram.reorder(10, 1, []string{"2", "0", "1"})
	if err != nil || selected != 1 || len(oldSlots) != 3 || oldSlots[0] != 2 || oldSlots[1] != 0 || oldSlots[2] != 1 {
		t.Fatalf("reorder selected=%d oldSlots=%v err=%v", selected, oldSlots, err)
	}
	pages, _ := ram.read(10)
	wantIDs := []string{"cC", "cA", "cB"}
	for i, wantID := range wantIDs {
		if pages[i].CandidateID != wantID || pages[i].SelectionEpoch != 2 || pages[i].Selected != (i == 1) {
			t.Fatalf("slot %d = %+v, want id=%s epoch=2 selected=%v", i, pages[i], wantID, i == 1)
		}
	}
	if string(pages[0].Value) != `{"c":3}` || string(pages[1].Value) != `{"a":9}` || string(pages[2].Value) != `{"b":2}` {
		t.Fatalf("reorder changed values: %+v", pages)
	}
	if _, err := ram.write(m, b, b, true); !errors.Is(err, ErrMessageStale) {
		t.Fatalf("replay after reorder err=%v, want stale_target", err)
	}
	if len(ram.receipts) != 1 {
		t.Fatalf("reorder receipts=%d, want 1", len(ram.receipts))
	}
}
