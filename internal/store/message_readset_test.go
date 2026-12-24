package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func readsetPages() map[int64][]MessagePage {
	return map[int64][]MessagePage{
		20: {{
			SessionID: "s1", TurnID: 20, CandidateID: "cA", SelectionEpoch: 4, Revision: 2, Selected: false,
			Origin: "stored", Value: json.RawMessage(legacyCoins118),
		}, {
			SessionID: "s1", TurnID: 20, CandidateID: "cB", SelectionEpoch: 5, Revision: 7, Selected: true,
			Origin: "stored", Value: json.RawMessage(legacyCoins125),
		}},
		21: {{
			SessionID: "s1", TurnID: 21, CandidateID: "u1", SelectionEpoch: 1, Revision: 0, Selected: true,
			Origin: "missing", Value: json.RawMessage(`{}`),
		}},
	}
}

func TestMessageCommitValidateRAMAcceptsCurrentReads(t *testing.T) {
	pages := readsetPages()
	if err := (MessageCommit{}).validateRAM(pages); err != nil {
		t.Fatalf("empty read set with nil initial: %v", err)
	}
	if err := (MessageCommit{}).validateRAM(nil); err != nil {
		t.Fatalf("empty read set with nil pages: %v", err)
	}
	m := MessageCommit{Reads: []MessageRead{
		{TurnID: 20, CandidateID: "cB", SelectionEpoch: 5, Revision: 7},
		{TurnID: 20, CandidateID: "cA", SelectionEpoch: 4, Revision: 2},
		{TurnID: 21, CandidateID: "u1", SelectionEpoch: 1, Revision: 0},
	}, Initial: json.RawMessage(`{"stat_data":{"coins":125}}`)}
	if err := m.validateRAM(pages); err != nil {
		t.Fatalf("current reads rejected: %v", err)
	}
}

func TestMessageCommitValidateRAMRejectsStaleReads(t *testing.T) {
	pages := readsetPages()
	cases := []struct {
		name  string
		reads []MessageRead
		pages map[int64][]MessagePage
	}{
		{"revision advanced", []MessageRead{{TurnID: 20, CandidateID: "cB", SelectionEpoch: 5, Revision: 6}}, pages},
		{"selection epoch moved", []MessageRead{{TurnID: 20, CandidateID: "cB", SelectionEpoch: 4, Revision: 7}}, pages},
		{"candidate deleted", []MessageRead{{TurnID: 20, CandidateID: "cGone", SelectionEpoch: 5, Revision: 7}}, pages},
		{"turn missing", []MessageRead{{TurnID: 99, CandidateID: "cB", SelectionEpoch: 5, Revision: 7}}, pages},
		{"nil pages", []MessageRead{{TurnID: 20, CandidateID: "cB", SelectionEpoch: 5, Revision: 7}}, nil},
		{"legacy rev0 read now stored rev1", []MessageRead{{TurnID: 21, CandidateID: "u1", SelectionEpoch: 1, Revision: 0}}, map[int64][]MessagePage{
			21: {{SessionID: "s1", TurnID: 21, CandidateID: "u1", SelectionEpoch: 1, Revision: 1, Selected: true, Origin: "stored", Value: json.RawMessage(`{}`)}},
		}},
		{"stale read inside otherwise valid set", []MessageRead{
			{TurnID: 20, CandidateID: "cB", SelectionEpoch: 5, Revision: 7},
			{TurnID: 20, CandidateID: "cA", SelectionEpoch: 3, Revision: 2},
		}, pages},
	}
	for _, tc := range cases {
		err := (MessageCommit{Reads: tc.reads}).validateRAM(tc.pages)
		if !errors.Is(err, ErrTurnConflict) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, ErrTurnConflict)
		}
	}
	withInitial := MessageCommit{
		Reads:   []MessageRead{{TurnID: 20, CandidateID: "cB", SelectionEpoch: 6, Revision: 7}},
		Initial: json.RawMessage(`{"stat_data":{"coins":125}}`),
	}
	if err := withInitial.validateRAM(pages); !errors.Is(err, ErrTurnConflict) {
		t.Fatalf("stale read with valid initial: err = %v, want %v", err, ErrTurnConflict)
	}
}

func TestMessageCommitValidateRAMChecksInitialShape(t *testing.T) {
	pages := readsetPages()
	ok := []json.RawMessage{
		json.RawMessage(`{}`),
		json.RawMessage(`{"stat_data":{"coins":1}}`),
		json.RawMessage(`{"name":"新助手页","nested":[1,true,null]}`),
	}
	for _, raw := range ok {
		if err := (MessageCommit{Initial: raw}).validateRAM(pages); err != nil {
			t.Fatalf("valid initial %q rejected: %v", raw, err)
		}
	}
	deep := strings.Repeat(`{"a":`, 33) + `{}` + strings.Repeat(`}`, 33)
	bad := []json.RawMessage{
		json.RawMessage(``),
		json.RawMessage(`null`),
		json.RawMessage(`[]`),
		json.RawMessage(`"text"`),
		json.RawMessage(`{`),
		json.RawMessage(`{"a":1,"a":2}`),
		json.RawMessage(`{"__proto__":{"x":1}}`),
		json.RawMessage(deep),
		json.RawMessage(`{"a":"` + strings.Repeat("x", messageValueLimit) + `"}`),
	}
	for _, raw := range bad {
		err := (MessageCommit{Initial: raw}).validateRAM(pages)
		if !errors.Is(err, ErrMessageShape) {
			t.Fatalf("malformed initial %.40q: err = %v, want %v", raw, err, ErrMessageShape)
		}
	}
	shapeFirst := MessageCommit{
		Reads:   []MessageRead{{TurnID: 99, CandidateID: "cGone", SelectionEpoch: 1, Revision: 0}},
		Initial: json.RawMessage(`[]`),
	}
	if err := shapeFirst.validateRAM(pages); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("malformed initial with stale read: err = %v, want %v", err, ErrMessageShape)
	}
}
