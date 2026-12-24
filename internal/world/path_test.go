package world

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func pathSel(turn int64, selected string, candidates ...string) Selection {
	return Selection{TurnID: turn, CandidateID: selected, Candidates: candidates}
}

func pathEv(session, id, parent string, turn int64, candidate string) Event {
	return Event{Edge: Edge{SessionID: session, ID: id, Parent: parent}, Command: Command{TurnID: turn, CandidateID: candidate}}
}

func TestResolveHeadEmptyAndEventlessPath(t *testing.T) {
	if head, err := ResolveHead("s1", nil, nil); err != nil || head != "" {
		t.Fatalf("empty: %q %v", head, err)
	}
	path := []Selection{pathSel(1, "a", "a", "b"), pathSel(2, "b", "b", "c")}
	if head, err := ResolveHead("s1", path, nil); err != nil || head != "" {
		t.Fatalf("eventless path: %q %v", head, err)
	}
}

func TestResolveHeadSwitchInterleaveReorderAndGap(t *testing.T) {
	base := []Selection{pathSel(1, "b", "a", "b"), pathSel(2, "x", "x", "y"), pathSel(3, "q", "p", "q")}
	events := []Event{
		pathEv("s1", "e1", "", 1, "a"),
		pathEv("s1", "e2", "", 1, "b"),
		pathEv("s1", "e3", "e2", 2, "x"),
		pathEv("s1", "e4", "e2", 2, "y"),
		pathEv("s1", "e5", "e3", 2, "x"),
	}
	// Turn 3 has no events and inherits the selected head of turn 2.
	for _, tc := range []struct{ selected2, want string }{
		{"x", "e5"}, {"y", "e4"}, {"x", "e5"},
	} {
		path := slices.Clone(base)
		path[1].CandidateID = tc.selected2
		got, err := ResolveHead("s1", path, events)
		if err != nil || got != tc.want {
			t.Fatalf("select %s: got %q err %v want %s", tc.selected2, got, err, tc.want)
		}
	}
	// Candidate order is by stable ID, never by slot position.
	reordered := []Selection{pathSel(1, "b", "b", "a"), pathSel(2, "y", "y", "x"), pathSel(3, "q", "q", "p")}
	if got, err := ResolveHead("s1", reordered, events); err != nil || got != "e4" {
		t.Fatalf("reordered: got %q err %v", got, err)
	}
	// Selecting a different head on turn 1 changes the base for turn 2.
	switched := []Selection{pathSel(1, "a", "a", "b"), pathSel(2, "c", "c")}
	if got, err := ResolveHead("s1", switched, []Event{
		pathEv("s1", "e1", "", 1, "a"),
		pathEv("s1", "e2", "", 1, "b"),
		pathEv("s1", "e6", "e1", 2, "c"),
	}); err != nil || got != "e6" {
		t.Fatalf("switch turn1 to a: got %q err %v", got, err)
	}
}

func TestResolveHeadSameTextCandidatesStayDistinctByID(t *testing.T) {
	path := []Selection{pathSel(1, "sameB", "sameA", "sameB")}
	events := []Event{pathEv("s1", "eA", "", 1, "sameA"), pathEv("s1", "eB", "", 1, "sameB")}
	path[0].CandidateID = "sameA"
	if got, err := ResolveHead("s1", path, events); err != nil || got != "eA" {
		t.Fatalf("sameA: got %q err %v", got, err)
	}
	path[0].CandidateID = "sameB"
	if got, err := ResolveHead("s1", path, events); err != nil || got != "eB" {
		t.Fatalf("sameB: got %q err %v", got, err)
	}
}

func TestResolveHeadRejectsInvalidPath(t *testing.T) {
	cases := []struct {
		name string
		path []Selection
	}{
		{"zero turn", []Selection{pathSel(0, "a", "a")}},
		{"negative turn", []Selection{pathSel(-1, "a", "a")}},
		{"duplicate turn", []Selection{pathSel(1, "a", "a"), pathSel(1, "b", "b")}},
		{"descending turns", []Selection{pathSel(2, "a", "a"), pathSel(1, "b", "b")}},
		{"empty candidates", []Selection{{TurnID: 1, CandidateID: "a"}}},
		{"empty selection", []Selection{{TurnID: 1, Candidates: []string{"a"}}}},
		{"missing mapping", []Selection{pathSel(1, "ghost", "a", "b")}},
		{"empty candidate id", []Selection{pathSel(1, "a", "a", "")}},
		{"duplicate candidate id", []Selection{pathSel(1, "a", "a", "a")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveHead("s1", tc.path, nil)
			if !errors.Is(err, ErrInvalidPath) || err.Error() != ErrInvalidPath.Error() || got != "" {
				t.Fatalf("got %q err %v, want %v", got, err, ErrInvalidPath)
			}
		})
	}
}

func TestResolveHeadRejectsBadEvents(t *testing.T) {
	path := []Selection{pathSel(1, "a", "a", "b"), pathSel(2, "c", "c")}
	cases := []struct {
		name    string
		path    []Selection
		events  []Event
		wantErr error
	}{
		{"empty event id", path, []Event{pathEv("s1", "", "", 1, "a")}, ErrEmptyEventID},
		{"duplicate event id", path, []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e1", "", 1, "b")}, ErrDuplicateEventID},
		{"cross session", path, []Event{pathEv("s2", "e1", "", 1, "a")}, ErrCrossSession},
		{"missing turn evidence", path, []Event{pathEv("s1", "e1", "", 9, "a")}, ErrMissingEvidence},
		{"missing candidate evidence", path, []Event{pathEv("s1", "e1", "", 1, "z")}, ErrMissingEvidence},
		{"event with empty path", nil, []Event{pathEv("s1", "e1", "", 1, "a")}, ErrMissingEvidence},
		{"dangling parent", path, []Event{pathEv("s1", "e1", "ghost", 1, "a")}, ErrWrongParentHead},
		{"wrong sibling parent", path, []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e2", "e1", 1, "b")}, ErrWrongParentHead},
		{"wrong follow-up parent", path, []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e2", "ghost", 1, "a")}, ErrWrongParentHead},
		{"next turn inherits unselected head", path, []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e2", "", 1, "b"), pathEv("s1", "e3", "e2", 2, "c")}, ErrWrongParentHead},
		{"descending evidence turns", path, []Event{pathEv("s1", "e1", "", 2, "c"), pathEv("s1", "e2", "", 1, "a")}, ErrEventOrder},
		{"wrong turn 2 parent", path, []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e2", "ghost", 2, "c")}, ErrWrongParentHead},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveHead("s1", tc.path, tc.events)
			if !errors.Is(err, tc.wantErr) || err.Error() != tc.wantErr.Error() || got != "" {
				t.Fatalf("got %q err %v, want %v", got, err, tc.wantErr)
			}
		})
	}
}

func TestResolveHeadDoesNotMutateInputs(t *testing.T) {
	path := []Selection{pathSel(1, "b", "a", "b"), pathSel(2, "x", "x", "y")}
	events := []Event{pathEv("s1", "e1", "", 1, "a"), pathEv("s1", "e2", "", 1, "b"), pathEv("s1", "e3", "e2", 2, "x")}
	wantPath, wantEvents := slices.Clone(path), slices.Clone(events)
	got, err := ResolveHead("s1", path, events)
	if err != nil || got != "e3" {
		t.Fatalf("got %q err %v", got, err)
	}
	if !reflect.DeepEqual(path, wantPath) || !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("inputs mutated: %+v %+v", path, events)
	}
}
