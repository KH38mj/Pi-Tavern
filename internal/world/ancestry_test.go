package world

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func edge(id, parent string, causes ...string) Edge {
	return Edge{SessionID: "s1", ID: id, Parent: parent, Causes: causes}
}

func TestAncestorsEmptyHeadReturnsEmptySlice(t *testing.T) {
	edges := []Edge{edge("e1", "")}
	got, err := Ancestors("s1", "", edges)
	if err != nil {
		t.Fatalf("empty head: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty head got %#v, want empty non-nil slice", got)
	}
	empty, err := Ancestors("s1", "", nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("nil edges empty head: got %#v, %v", empty, err)
	}
}

func TestAncestorsOutOfOrderChainRootToHead(t *testing.T) {
	edges := []Edge{
		edge("e3", "e2", "e1"),
		edge("e1", ""),
		edge("e2", "e1", "e1"),
	}
	got, err := Ancestors("s1", "e3", edges)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []int{1, 2, 0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	wantEdges := []Edge{
		edge("e3", "e2", "e1"),
		edge("e1", ""),
		edge("e2", "e1", "e1"),
	}
	if !reflect.DeepEqual(edges, wantEdges) {
		t.Fatalf("input mutated: %#v", edges)
	}
	got[0] = 99
	again, err := Ancestors("s1", "e3", edges)
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatalf("second call got %v err %v", again, err)
	}
}

func TestAncestorsBranchABAAndIndependentSlices(t *testing.T) {
	edges := []Edge{
		{SessionID: "s1", ID: "root"},
		{SessionID: "s1", ID: "a", Parent: "root", Causes: []string{"root"}},
		{SessionID: "s1", ID: "b", Parent: "root", CompensationOf: "root"},
		{SessionID: "s1", ID: "a2", Parent: "a"},
		{SessionID: "s1", ID: "b2", Parent: "b", Causes: []string{"b", "root"}},
	}
	gotA, err := Ancestors("s1", "a2", edges)
	if err != nil || !reflect.DeepEqual(gotA, []int{0, 1, 3}) {
		t.Fatalf("A: got %v err %v", gotA, err)
	}
	gotB, err := Ancestors("s1", "b2", edges)
	if err != nil || !reflect.DeepEqual(gotB, []int{0, 2, 4}) {
		t.Fatalf("B: got %v err %v", gotB, err)
	}
	gotA2, err := Ancestors("s1", "a2", edges)
	if err != nil || !reflect.DeepEqual(gotA2, []int{0, 1, 3}) {
		t.Fatalf("A again: got %v err %v", gotA2, err)
	}
	gotA[0] = 42
	gotA2[1] = 42
	gotA3, err := Ancestors("s1", "a2", edges)
	if err != nil || !reflect.DeepEqual(gotA3, []int{0, 1, 3}) {
		t.Fatalf("A third: got %v err %v", gotA3, err)
	}
	gotRoot, err := Ancestors("s1", "root", edges)
	if err != nil || !reflect.DeepEqual(gotRoot, []int{0}) {
		t.Fatalf("root: got %v err %v", gotRoot, err)
	}
}

func TestAncestorsRejectsMalformedInput(t *testing.T) {
	cases := []struct {
		name    string
		head    string
		edges   []Edge
		wantErr error
	}{
		{"cross session", "e1", []Edge{{SessionID: "s2", ID: "e1"}}, ErrCrossSession},
		{"cross session non-chain", "e1", []Edge{edge("e1", ""), {SessionID: "s2", ID: "x"}}, ErrCrossSession},
		{"empty head still rejects cross session", "", []Edge{{SessionID: "s2", ID: "e1"}}, ErrCrossSession},
		{"empty id", "e1", []Edge{edge("e1", ""), edge("", "e1")}, ErrEmptyEventID},
		{"duplicate id", "e1", []Edge{edge("e1", ""), edge("dup", "e1"), edge("dup", "e1")}, ErrDuplicateEventID},
		{"duplicate id other branch", "e1", []Edge{edge("e1", ""), edge("dup", "e1"), edge("b", "e1"), edge("dup", "b")}, ErrDuplicateEventID},
		{"missing head", "missing", []Edge{edge("e1", "")}, ErrMissingHead},
		{"nil edges missing head", "e1", nil, ErrMissingHead},
		{"broken chain", "e2", []Edge{edge("e2", "ghost")}, ErrBrokenChain},
		{"broken chain mid", "e3", []Edge{edge("e3", "e2"), edge("e2", "ghost")}, ErrBrokenChain},
		{"self cycle", "e1", []Edge{edge("e1", "e1")}, ErrCycle},
		{"two node cycle", "e1", []Edge{edge("e1", "e2"), edge("e2", "e1")}, ErrCycle},
		{"tail into cycle", "e3", []Edge{edge("e3", "e1"), edge("e1", "e2"), edge("e2", "e1")}, ErrCycle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Ancestors("s1", tc.head, tc.edges)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v want %v", err, tc.wantErr)
			}
			if got != nil {
				t.Fatalf("on error got slice %v", got)
			}
		})
	}
}

func TestAncestorsIgnoresUnselectedBranchProblems(t *testing.T) {
	edges := []Edge{
		edge("r", ""),
		edge("a", "r", ""),
		edge("b", "r", "r"),
		edge("c", "r", "r", "r"),
		edge("cyc1", "cyc2"),
		edge("cyc2", "cyc1"),
	}
	got, err := Ancestors("s1", "b", edges)
	if err != nil || !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("b: got %v err %v", got, err)
	}
	got, err = Ancestors("s1", "r", edges)
	if err != nil || !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("r: got %v err %v", got, err)
	}
}

func TestAncestorsValidatesCausesOnSelectedChain(t *testing.T) {
	good := []Edge{
		edge("r", ""),
		edge("a", "r", "r"),
		edge("b", "a", "r", "a"),
	}
	got, err := Ancestors("s1", "b", good)
	if err != nil || !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("valid causes: got %v err %v", got, err)
	}
	cases := []struct {
		name    string
		edges   []Edge
		wantErr error
	}{
		{"empty cause", []Edge{edge("r", ""), edge("a", "r", "")}, ErrEmptyCause},
		{"duplicate cause", []Edge{edge("r", ""), edge("a", "r", "r", "r")}, ErrDuplicateCause},
		{"self cause", []Edge{edge("r", ""), edge("a", "r", "a")}, ErrCauseNotAncestor},
		{"future cause", []Edge{edge("r", ""), edge("a", "r", "b"), edge("b", "a")}, ErrCauseNotAncestor},
		{"unknown cause", []Edge{edge("r", ""), edge("a", "r", "ghost")}, ErrCauseNotAncestor},
		{"cross branch cause", []Edge{edge("r", ""), edge("x", "r"), edge("a", "r", "x")}, ErrCauseNotAncestor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head := tc.edges[len(tc.edges)-1].ID
			got, err := Ancestors("s1", head, tc.edges)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v want %v", err, tc.wantErr)
			}
			if got != nil {
				t.Fatalf("on error got slice %v", got)
			}
		})
	}
}

func TestAncestorsValidatesCompensationOnSelectedChain(t *testing.T) {
	good := []Edge{
		{SessionID: "s1", ID: "r"},
		{SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "r"},
		{SessionID: "s1", ID: "b", Parent: "a", Causes: []string{"a"}, CompensationOf: "a"},
	}
	got, err := Ancestors("s1", "b", good)
	if err != nil || !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("valid compensation: got %v err %v", got, err)
	}
	cases := []struct {
		name    string
		edges   []Edge
		head    string
		wantErr error
	}{
		{"self compensation", []Edge{{SessionID: "s1", ID: "r"}, {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "a"}}, "a", ErrCompensationNotAncestor},
		{"future compensation", []Edge{{SessionID: "s1", ID: "r"}, {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "b"}, {SessionID: "s1", ID: "b", Parent: "a"}}, "b", ErrCompensationNotAncestor},
		{"cross branch compensation", []Edge{{SessionID: "s1", ID: "r"}, {SessionID: "s1", ID: "x", Parent: "r"}, {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "x"}}, "a", ErrCompensationNotAncestor},
		{"unknown compensation", []Edge{{SessionID: "s1", ID: "r"}, {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "ghost"}}, "a", ErrCompensationNotAncestor},
		{"duplicate compensation target", []Edge{{SessionID: "s1", ID: "r"}, {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "r"}, {SessionID: "s1", ID: "b", Parent: "a", CompensationOf: "r"}}, "b", ErrDuplicateCompensation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Ancestors("s1", tc.head, tc.edges)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v want %v", err, tc.wantErr)
			}
			if got != nil {
				t.Fatalf("on error got slice %v", got)
			}
		})
	}
	branch := []Edge{
		{SessionID: "s1", ID: "r"},
		{SessionID: "s1", ID: "a", Parent: "r", CompensationOf: "r"},
		{SessionID: "s1", ID: "b", Parent: "r", CompensationOf: "r"},
	}
	for _, head := range []string{"a", "b"} {
		if _, err := Ancestors("s1", head, branch); err != nil {
			t.Fatalf("branch %s: compensation on sibling branch must not conflict: %v", head, err)
		}
	}
}

func TestAncestorsErrorsAreFixedCategoriesWithoutRawValues(t *testing.T) {
	const secret = "SECRET-RAW-VALUE"
	cases := []struct {
		name    string
		edges   []Edge
		head    string
		wantErr error
	}{
		{"cross session", []Edge{{SessionID: secret, ID: secret}}, secret, ErrCrossSession},
		{"empty id", []Edge{{SessionID: "s1", ID: ""}}, secret, ErrEmptyEventID},
		{"duplicate id", []Edge{edge(secret, ""), edge(secret, "")}, secret, ErrDuplicateEventID},
		{"missing head", []Edge{edge(secret, "")}, "missing-head", ErrMissingHead},
		{"broken chain", []Edge{edge(secret, "missing-parent")}, secret, ErrBrokenChain},
		{"cycle", []Edge{edge(secret, secret)}, secret, ErrCycle},
		{"unknown cause", []Edge{edge("r", ""), edge(secret, "r", secret)}, secret, ErrCauseNotAncestor},
		{"cross branch cause", []Edge{edge("r", ""), edge(secret, "r"), edge("a", "r", secret)}, "a", ErrCauseNotAncestor},
		{"cross branch compensation", []Edge{edge("r", ""), edge(secret, "r"), {SessionID: "s1", ID: "a", Parent: "r", CompensationOf: secret}}, "a", ErrCompensationNotAncestor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Ancestors("s1", tc.head, tc.edges)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks raw value: %q", err.Error())
			}
		})
	}
}

func TestAncestorsLongShuffledChain(t *testing.T) {
	const n = 50000
	natural := make([]Edge, n)
	for i := 0; i < n; i++ {
		e := Edge{SessionID: "s1", ID: fmt.Sprintf("e%06d", i)}
		if i > 0 {
			e.Parent = fmt.Sprintf("e%06d", i-1)
		}
		if i > 1 && i%7 == 0 {
			e.Causes = []string{fmt.Sprintf("e%06d", i-2), fmt.Sprintf("e%06d", i-1)}
		}
		if i > 0 && i%11 == 0 {
			e.CompensationOf = fmt.Sprintf("e%06d", i-1)
		}
		natural[i] = e
	}
	shuffled := append([]Edge(nil), natural...)
	state := uint64(12345)
	for i := len(shuffled) - 1; i > 0; i-- {
		state = state*6364136223846793005 + 1442695040888963407
		j := int((state >> 33) % uint64(i+1))
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	}
	deepCopy := make([]Edge, len(shuffled))
	for i := range shuffled {
		deepCopy[i] = shuffled[i]
		deepCopy[i].Causes = append([]string(nil), shuffled[i].Causes...)
	}
	got, err := Ancestors("s1", fmt.Sprintf("e%06d", n-1), shuffled)
	if err != nil {
		t.Fatalf("long chain: %v", err)
	}
	if len(got) != n {
		t.Fatalf("long chain len %d want %d", len(got), n)
	}
	prev := -1
	for k, idx := range got {
		if idx < 0 || idx >= n {
			t.Fatalf("index %d out of range at %d", idx, k)
		}
		if shuffled[idx].ID != natural[k].ID {
			t.Fatalf("at %d: got %q want %q", k, shuffled[idx].ID, natural[k].ID)
		}
		if idx == prev {
			t.Fatalf("duplicate index %d", idx)
		}
		prev = idx
	}
	if !reflect.DeepEqual(shuffled, deepCopy) {
		t.Fatal("long chain input mutated")
	}
}
