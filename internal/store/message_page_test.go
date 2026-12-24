package store

import (
	"errors"
	"testing"
)

func TestMessageReceiptBeforeCASButAfterAuthorization(t *testing.T) {
	m, e := DecodeMessageWrite([]byte(validMessageWriteJSON))
	if e != nil {
		t.Fatal(e)
	}
	b := binding()
	p := MessagePage{SessionID: m.SessionID, TurnID: m.TurnID, CandidateID: m.CandidateID, SelectionEpoch: m.SelectionEpoch, Revision: 7, Selected: true, Origin: "stored"}
	r, e := planPageWrite(p, m, b, b, 1500, true, nil)
	if e != nil || r.Revision != 8 {
		t.Fatal(r, e)
	}
	p.Revision = 9
	if replay, e := planPageWrite(p, m, b, b, 1500, true, &r); e != nil || replay != r {
		t.Fatal(replay, e)
	}
	if _, e := planPageWrite(p, m, b, b, 2000, true, &r); !errors.Is(e, ErrMessageDenied) {
		t.Fatal(e)
	}
	m.Value = []byte(`{"changed":1}`)
	if _, e := planPageWrite(p, m, b, b, 1500, true, &r); !errors.Is(e, ErrMessageOperation) {
		t.Fatal(e)
	}
	p.SelectionEpoch += 2
	if _, e := planPageWrite(p, m, b, b, 1500, true, &r); !errors.Is(e, ErrMessageStale) {
		t.Fatal(e)
	}
}
func TestMessageLegacyMapping(t *testing.T) {
	st, e := Open(legacyMessageDB(t))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	var n int
	if e := st.db.QueryRow(`SELECT count(distinct candidate_id) FROM message_candidates WHERE session_id='legacy' AND turn_id=20`).Scan(&n); e != nil || n != 2 {
		t.Fatalf("want two independent IDs, got %d: %v", n, e)
	}
}
