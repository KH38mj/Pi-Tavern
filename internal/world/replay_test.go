package world

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
)

func request(id, rule, subject string, amount int64) Command {
	return Command{Rule: rule, Subject: subject, Amount: amount, OperationID: "op-" + id, TriggerID: "trigger-" + id, TurnID: 3, CandidateID: "c1"}
}

func step(t *testing.T, events []Event, parent, id string, c Command) Event {
	t.Helper()
	e, err := Plan("s", parent, events, c, id, 999)
	if err != nil {
		t.Fatal(err)
	}
	return e
}
func TestSealedLetterBranchReplay(t *testing.T) {
	for n := 0; n < 3; n++ {
		var es []Event
		add := func(id, parent, rule, subject string, a int64) {
			es = append(es, step(t, es, parent, id, request(id, rule, subject, a)))
		}
		add("e1", "", LeaveLetter, "mail", 0)
		add("e2", "e1", AdvanceClock, "", 1440)
		add("e3", "e2", RecallLetter, "mail", 0)
		add("e4", "e3", AdvanceClock, "", 2880)
		add("e5", "e2", AdvanceClock, "", 2880)
		if len(es[3].Effects) != 0 || len(es[4].Effects) != 1 || es[4].Effects[0] != (Effect{Kind: "letter.delivered", Subject: "mail", Minute: 2880, Source: "e1"}) {
			t.Fatal("wrong delivery")
		}
		slices.Reverse(es)
		for _, tc := range []struct {
			head, status string
			minute       int64
		}{{"e4", "cancelled", 4320}, {"e5", "settled", 4320}, {"e4", "cancelled", 4320}, {"e2", "pending", 1440}} {
			p, err := Replay("s", tc.head, es)
			if err != nil || p.Minute != tc.minute || p.Jobs["mail"].Status != tc.status {
				t.Fatalf("%+v: %+v %v", tc, p, err)
			}
			delete(p.Jobs, "mail")
		}
		if _, err := Plan("s", "e5", es, request("late", RecallLetter, "mail", 0), "late", 200); err == nil {
			t.Fatal("recalled delivered mail")
		}
	}
}
func TestReplayRejectsCorruptSettlement(t *testing.T) {
	a := step(t, nil, "", "z", request("z", ScheduleTask, "z", 60))
	b := step(t, []Event{a}, "z", "a", request("a", ScheduleTask, "a", 60))
	es := []Event{a, b}
	c := step(t, es, "a", "c", request("c", AdvanceClock, "", 61))
	if len(c.Effects) != 2 || c.Effects[0].Subject != "z" || c.Effects[1].Subject != "a" {
		t.Fatal(c)
	}
	for _, mutate := range []func(*Event){
		func(e *Event) { e.Effects = nil }, func(e *Event) { slices.Reverse(e.Effects) }, func(e *Event) { e.Effects[1].Minute++ },
		func(e *Event) { e.Causes = e.Causes[:1] }, func(e *Event) { e.Version++ }, func(e *Event) { e.Minute-- }, func(e *Event) { e.Command.Rule = "tool" },
		func(e *Event) { e.Command.OperationID = b.Command.OperationID }, func(e *Event) { e.Command.TurnID = 0 },
	} {
		bad := c
		bad.Effects = slices.Clone(c.Effects)
		mutate(&bad)
		if _, err := Replay("s", "c", append(es, bad)); err == nil {
			t.Fatal("accepted malformed settlement", bad)
		}
	}
	d := step(t, append(es, c), "c", "d", request("d", AdvanceClock, "", 1))
	if len(d.Effects) > 0 {
		t.Fatal("paid task twice")
	}
}
func TestWorldDuplicateTriggerAndUndo(t *testing.T) {
	c := request("a", ChangeItem, "coins", 4)
	a := step(t, nil, "", "a", c)
	es := []Event{a}
	check := func(c Command, head string, want error) {
		if _, err := Plan("s", head, es, c, "new", 15); !errors.Is(err, want) {
			t.Fatalf("got %v want %v", err, want)
		}
	}
	check(c, "a", ErrDuplicateOperation)
	c.OperationID = "different"
	check(c, "a", ErrDuplicateTrigger)
	check(request("b", ChangeItem, "coins", -5), "a", ErrInvalidCommand)
	check(request("b", ChangeItem, "coins", math.MaxInt64), "a", ErrInvalidCommand)
	undo := request("u", UndoItem, "coins", 0)
	undo.Target = "a"
	check(undo, "", ErrInvalidCommand)
	b := step(t, es, "a", "b", request("b", ChangeItem, "coins", 1))
	es = append(es, b)
	check(undo, "b", ErrInvalidCommand)
	u := step(t, es, "a", "u", undo)
	es = append(es, u)
	p, err := Replay("s", "u", es)
	if err != nil || p.Items["coins"] != 0 || u.CompensationOf != "a" {
		t.Fatal(err, p)
	}
	check(request("again", UndoItem, "coins", 0), "u", ErrInvalidCommand)
}
func TestWorldSettlementAtomic(t *testing.T) {
	var es []Event
	head := ""
	for i := 0; i <= MaxSettlements; i++ {
		id := fmt.Sprint(i)
		es = append(es, step(t, es, head, id, request(id, ScheduleTask, id, 100)))
		head = id
	}
	before, _ := Replay("s", head, es)
	if _, err := Plan("s", head, es, request("no", AdvanceClock, "", 101), "x", 1); !errors.Is(err, errSettlementLimit) {
		t.Fatal(err)
	}
	after, err := Replay("s", head, es)
	if err != nil || !reflect.DeepEqual(before, after) || after.Minute != 0 {
		t.Fatal(err)
	}
}

func TestRuleBoundaries(t *testing.T) {
	a := step(t, nil, "", "a", request("a", ScheduleTask, "j", 15))
	es := []Event{a}
	for _, c := range []Command{request("b", CancelTask, "j", 1), request("b", RecallLetter, "j", 0), request("b", AdvanceClock, "x", 10), request("b", LeaveLetter, "mail", 1), request("b", ScheduleTask, "j", 1), request("b", ChangeItem, "stock", math.MinInt64), request("b", "custom-script", "x", 1), {}} {
		if _, err := Plan("s", "a", es, c, "b", 1); err == nil {
			t.Fatal(c)
		}
	}
	b := step(t, es, "a", "b", request("b", CancelTask, "j", 0))
	es = append(es, b)
	if _, err := Plan("s", "b", es, request("c", AdvanceClock, "", 50), "a", 20); !errors.Is(err, ErrDuplicateEventID) {
		t.Fatal(err)
	}
	c := step(t, es, "b", "c", request("c", AdvanceClock, "", 50))
	if len(c.Effects) != 0 {
		t.Fatal(c)
	}
	if _, err := Plan("s", "c", append(es, c), request("d", ScheduleTask, "new", math.MaxInt64), "d", 20); err == nil {
		t.Fatal("overflow")
	}
}
