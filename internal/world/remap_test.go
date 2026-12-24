package world

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func remapCmd(turn int64, cand, id, rule, subject string, amount int64) Command {
	return Command{OperationID: "op-" + id, TriggerID: "trig-" + id, TurnID: turn, CandidateID: cand, Rule: rule, Subject: subject, Amount: amount}
}

func remapStep(t *testing.T, es []Event, parent, id string, c Command) Event {
	t.Helper()
	e, err := Plan("s", parent, es, c, id, 1700000000000+int64(len(es)))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func remapFixture(t *testing.T) []Event {
	t.Helper()
	var es []Event
	add := func(id, parent string, c Command) {
		es = append(es, remapStep(t, es, parent, id, c))
	}
	add("e1", "", remapCmd(3, "c1", "e1", LeaveLetter, "mail", 0))
	add("e2", "e1", remapCmd(3, "c1", "e2", AdvanceClock, "", 1440))
	add("e3", "e2", remapCmd(4, "c2", "e3", RecallLetter, "mail", 0))
	add("e4", "e3", remapCmd(4, "c2", "e4", AdvanceClock, "", 2880))
	add("e5", "e2", remapCmd(4, "c2", "e5", AdvanceClock, "", 2880))
	add("e6", "e2", remapCmd(4, "c2", "e6", ChangeItem, "coins", 5))
	undo := remapCmd(4, "c2", "e7", UndoItem, "coins", 0)
	undo.Target = "e6"
	add("e7", "e6", undo)
	return es
}

func remapMaps() (map[int64]int64, map[string]string) {
	return map[int64]int64{3: 30, 4: 40}, map[string]string{"c1": "a1", "c2": "b2"}
}

func remapGen(prefix string) func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("%s%d", prefix, n)
	}
}

func remapClone(es []Event, f func([]Event)) []Event {
	out := slices.Clone(es)
	for i := range out {
		out[i].Causes = slices.Clone(out[i].Causes)
		out[i].Effects = slices.Clone(out[i].Effects)
	}
	f(out)
	return out
}

func TestRemapRewritesReferencesAndKeepsProjection(t *testing.T) {
	es := remapFixture(t)
	turns, cands := remapMaps()
	calls := 0
	out, err := Remap("s", "fork", es, turns, cands, func() string {
		calls++
		return fmt.Sprintf("new-%d", calls)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(es) || calls != 2*len(es) {
		t.Fatalf("len=%d calls=%d", len(out), calls)
	}
	oldIDs, newIDs := map[string]bool{}, map[string]bool{}
	for _, e := range es {
		oldIDs[e.ID], oldIDs[e.Command.OperationID] = true, true
	}
	byOld := make(map[string]string, len(es))
	for i, e := range out {
		byOld[es[i].ID] = e.ID
		if e.SessionID != "fork" || e.ID == "" || oldIDs[e.ID] || newIDs[e.ID] ||
			e.Command.OperationID == "" || oldIDs[e.Command.OperationID] || newIDs[e.Command.OperationID] {
			t.Fatalf("bad ids at %d: %+v", i, e)
		}
		newIDs[e.ID], newIDs[e.Command.OperationID] = true, true
		if e.Command.TriggerID != es[i].Command.TriggerID || e.Command.Subject != es[i].Command.Subject ||
			e.Command.Rule != es[i].Command.Rule || e.Command.Amount != es[i].Command.Amount ||
			e.Minute != es[i].Minute || e.RecordedAt != es[i].RecordedAt || e.Version != es[i].Version {
			t.Fatalf("changed preserved field at %d: %+v", i, e)
		}
		if e.Command.TurnID != turns[es[i].Command.TurnID] || e.Command.CandidateID != cands[es[i].Command.CandidateID] {
			t.Fatalf("unmapped target at %d: %+v", i, e)
		}
	}
	for i, want := range es {
		got := out[i]
		if got.Parent != byOld[want.Parent] || got.CompensationOf != byOld[want.CompensationOf] || got.Command.Target != byOld[want.Command.Target] {
			t.Fatalf("bad edge or target remap at %d: %+v", i, got)
		}
		if len(got.Causes) != len(want.Causes) || len(got.Effects) != len(want.Effects) {
			t.Fatalf("slice length changed at %d: %+v", i, got)
		}
		for j := range want.Causes {
			if got.Causes[j] != byOld[want.Causes[j]] {
				t.Fatalf("cause remap at %d.%d: %q", i, j, got.Causes[j])
			}
		}
		for j, eff := range want.Effects {
			if got.Effects[j].Source != byOld[eff.Source] || got.Effects[j].Subject != eff.Subject ||
				got.Effects[j].Kind != eff.Kind || got.Effects[j].Minute != eff.Minute {
				t.Fatalf("effect remap at %d.%d: %+v", i, j, got.Effects[j])
			}
		}
	}
	for _, head := range []string{"e4", "e5", "e7"} {
		want, err := Replay("s", head, es)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Replay("fork", byOld[head], out)
		if err != nil || !reflect.DeepEqual(want, got) {
			t.Fatalf("projection mismatch at %s: want=%+v got=%+v err=%v", head, want, got, err)
		}
	}
	if out[6].CompensationOf != byOld["e6"] || out[6].Command.Target != byOld["e6"] || out[6].Causes[0] != byOld["e6"] {
		t.Fatalf("compensation not remapped: %+v", out[6])
	}
	if out[4].Effects[0].Source != byOld["e1"] {
		t.Fatalf("delivery source not remapped: %+v", out[4].Effects)
	}
	es[4].Effects[0].Source = "tamper"
	es[6].Causes[0] = "tamper"
	if out[4].Effects[0].Source != byOld["e1"] || out[6].Causes[0] != byOld["e6"] {
		t.Fatal("nested slices aliased the input")
	}
}

func TestRemapRejectsBadInputs(t *testing.T) {
	es := remapFixture(t)
	check := func(name string, ev []Event, src, dst string, tr map[int64]int64, ca map[string]string, gen func() string, want error) {
		t.Helper()
		out, err := Remap(src, dst, ev, tr, ca, gen)
		if out != nil || !errors.Is(err, want) {
			t.Fatalf("%s: out=%v err=%v want %v", name, out, err, want)
		}
	}
	turns, cands := remapMaps()
	ok := func() func() string { return remapGen("ok-") }
	check("empty src", es, "", "fork", turns, cands, ok(), ErrInvalidSession)
	check("empty dst", es, "s", "", turns, cands, ok(), ErrInvalidSession)
	check("same session", es, "s", "s", turns, cands, ok(), ErrInvalidSession)
	check("nil fresh", es, "s", "fork", turns, cands, nil, ErrInvalidGenerator)
	check("cross session", remapClone(es, func(e []Event) { e[2].SessionID = "other" }), "s", "fork", turns, cands, ok(), ErrCrossSession)
	check("empty old id", remapClone(es, func(e []Event) { e[1].ID = "" }), "s", "fork", turns, cands, ok(), ErrEmptyEventID)
	check("duplicate old id", remapClone(es, func(e []Event) { e[3].ID = "e2" }), "s", "fork", turns, cands, ok(), ErrDuplicateEventID)
	check("empty old op", remapClone(es, func(e []Event) { e[2].Command.OperationID = "" }), "s", "fork", turns, cands, ok(), ErrInvalidCommand)
	check("duplicate old op", remapClone(es, func(e []Event) { e[2].Command.OperationID = "op-e2" }), "s", "fork", turns, cands, ok(), ErrDuplicateOperation)
	check("missing turn", es, "s", "fork", map[int64]int64{3: 30}, cands, ok(), ErrMissingMapping)
	check("missing candidate", es, "s", "fork", turns, map[string]string{"c1": "a1"}, ok(), ErrMissingMapping)
	check("duplicate turn target", es, "s", "fork", map[int64]int64{3: 30, 4: 30}, cands, ok(), ErrDuplicateTarget)
	check("duplicate candidate target", es, "s", "fork", turns, map[string]string{"c1": "a1", "c2": "a1"}, ok(), ErrDuplicateTarget)
	check("zero turn target", es, "s", "fork", map[int64]int64{3: 0, 4: 40}, cands, ok(), ErrInvalidMapping)
	check("empty candidate target", es, "s", "fork", turns, map[string]string{"c1": "", "c2": "b2"}, ok(), ErrInvalidMapping)
	empty := func() func() string {
		n := 0
		return func() string {
			n++
			if n == 3 {
				return ""
			}
			return fmt.Sprintf("empty-%d", n)
		}
	}()
	check("empty fresh id", es, "s", "fork", turns, cands, empty, ErrInvalidFreshID)
	check("fresh collision", es, "s", "fork", turns, cands, func() string { return "same" }, ErrFreshCollision)
	n := 0
	reuseEvent := func() string {
		n++
		if n == 1 {
			return "e1"
		}
		return fmt.Sprintf("ev-%d", n)
	}
	check("reuse old event id", es, "s", "fork", turns, cands, reuseEvent, ErrReusedOldID)
	n = 0
	reuseOp := func() string {
		n++
		if n == 2 {
			return "op-e2"
		}
		return fmt.Sprintf("op-%d", n)
	}
	check("reuse old op id", es, "s", "fork", turns, cands, reuseOp, ErrReusedOldID)
}

func TestRemapRejectsBadReferences(t *testing.T) {
	es := remapFixture(t)
	turns, cands := remapMaps()
	check := func(name string, mutate func([]Event), want error) {
		t.Helper()
		out, err := Remap("s", "fork", remapClone(es, mutate), turns, cands, remapGen("ref-"))
		if out != nil || !errors.Is(err, want) {
			t.Fatalf("%s: out=%v err=%v want %v", name, out, err, want)
		}
	}
	check("unknown parent", func(e []Event) { e[1].Parent = "ghost" }, ErrUnknownReference)
	check("future parent", func(e []Event) { e[1].Parent = "e5" }, ErrForwardReference)
	check("self parent", func(e []Event) { e[1].Parent = "e2" }, ErrForwardReference)
	check("unknown cause", func(e []Event) { e[4].Causes[0] = "ghost" }, ErrUnknownReference)
	check("future cause", func(e []Event) { e[2].Causes[0] = "e5" }, ErrForwardReference)
	check("empty cause", func(e []Event) { e[4].Causes[0] = "" }, ErrEmptyCause)
	check("duplicate cause", func(e []Event) { e[4].Causes = []string{"e1", "e1"} }, ErrDuplicateCause)
	check("unknown compensation", func(e []Event) { e[6].CompensationOf = "ghost" }, ErrUnknownReference)
	check("future compensation", func(e []Event) { e[5].CompensationOf = "e7" }, ErrForwardReference)
	check("self compensation", func(e []Event) { e[6].CompensationOf = "e7" }, ErrForwardReference)
	check("unknown target", func(e []Event) { e[6].Command.Target = "ghost" }, ErrUnknownReference)
	check("future target", func(e []Event) { e[5].Command.Target = "e7" }, ErrForwardReference)
	check("self target", func(e []Event) { e[6].Command.Target = "e7" }, ErrForwardReference)
	check("unknown effect source", func(e []Event) { e[4].Effects[0].Source = "ghost" }, ErrUnknownReference)
	check("future effect source", func(e []Event) { e[4].Effects[0].Source = "e6" }, ErrForwardReference)
	check("empty effect source", func(e []Event) { e[4].Effects[0].Source = "" }, ErrUnknownReference)
}
