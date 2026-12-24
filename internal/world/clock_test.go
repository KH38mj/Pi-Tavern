package world

import (
	"math"
	"strings"
	"testing"
)

func testJob(id string, due, order int64, status string) Job {
	return Job{ID: id, DueAt: due, StableOrder: order, Status: status}
}

func TestDueBetweenOutOfOrderAndSameInstant(t *testing.T) {
	jobs := []Job{
		testJob("p-late", 30, 2, "pending"),
		testJob("p-early", 20, 9, "pending"),
		testJob("p-same-b", 20, 3, "pending"),
		testJob("p-at-new", 40, 1, "pending"),
		testJob("c-in", 20, 4, "cancelled"),
		testJob("c-before", 5, 5, "cancelled"),
		testJob("s-now", 10, 6, "settled"),
		testJob("s-old", 2, 8, "settled"),
		testJob("p-after", 41, 7, "pending"),
	}
	before := append([]Job(nil), jobs...)
	next, due, err := DueBetween(10, 30, jobs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if next != 40 || len(due) != 4 {
		t.Fatalf("next=%d due=%v", next, due)
	}
	want := []string{"p-same-b", "p-early", "p-late", "p-at-new"}
	for i, id := range want {
		if due[i].ID != id {
			t.Fatalf("index %d: got %q want %q", i, due[i].ID, id)
		}
	}
	due[0].ID = "mutated"
	for i := range jobs {
		if jobs[i] != before[i] {
			t.Fatalf("input mutated at %d: %+v", i, jobs[i])
		}
	}
}

func TestDueBetweenBoundaries(t *testing.T) {
	if MaxAdvanceMinutes != 525600 || MaxSettlements != 128 {
		t.Fatalf("constants changed: %d %d", MaxAdvanceMinutes, MaxSettlements)
	}
	next, due, err := DueBetween(100, MaxAdvanceMinutes, []Job{
		testJob("at-new", 100+MaxAdvanceMinutes, 1, "pending"),
		testJob("after-new", 100+MaxAdvanceMinutes+1, 2, "pending"),
	})
	if err != nil || next != 100+MaxAdvanceMinutes || len(due) != 1 || due[0].ID != "at-new" {
		t.Fatalf("next=%d due=%v err=%v", next, due, err)
	}
	next, due, err = DueBetween(math.MaxInt64-MaxAdvanceMinutes, MaxAdvanceMinutes, nil)
	if err != nil || next != math.MaxInt64 || len(due) != 0 || due == nil {
		t.Fatalf("max boundary: next=%d due=%v err=%v", next, due, err)
	}
}

func TestDueBetweenRejectsArguments(t *testing.T) {
	cases := []struct {
		name  string
		now   int64
		delta int64
	}{
		{"negative now", -1, 1},
		{"zero delta", 0, 0},
		{"negative delta", 0, -5},
		{"delta over cap", 0, MaxAdvanceMinutes + 1},
		{"overflow", math.MaxInt64 - MaxAdvanceMinutes + 1, MaxAdvanceMinutes},
	}
	for _, tc := range cases {
		next, due, err := DueBetween(tc.now, tc.delta, nil)
		if err == nil || next != tc.now || due != nil {
			t.Fatalf("%s: next=%d due=%v err=%v", tc.name, next, due, err)
		}
		if strings.ContainsAny(err.Error(), "0123456789") {
			t.Fatalf("%s: error leaks values: %q", tc.name, err.Error())
		}
	}
}

func TestDueBetweenRejectsInvalidJobs(t *testing.T) {
	cases := []struct {
		name string
		jobs []Job
	}{
		{"empty id", []Job{testJob("", 5, 1, "pending")}},
		{"duplicate id", []Job{testJob("SECRET-ID-42", 5, 1, "pending"), testJob("SECRET-ID-42", 6, 2, "pending")}},
		{"duplicate order", []Job{testJob("SECRET-ID-42", 5, 1, "pending"), testJob("b", 6, 1, "cancelled")}},
		{"zero order", []Job{testJob("SECRET-ID-42", 5, 0, "pending")}},
		{"negative order", []Job{testJob("SECRET-ID-42", 5, -1, "pending")}},
		{"zero due", []Job{testJob("SECRET-ID-42", 0, 1, "pending")}},
		{"negative due", []Job{testJob("SECRET-ID-42", -3, 1, "cancelled")}},
		{"overdue pending", []Job{testJob("SECRET-ID-42", 9, 1, "pending")}},
		{"due at now pending", []Job{testJob("SECRET-ID-42", 10, 1, "pending")}},
		{"future settled", []Job{testJob("SECRET-ID-42", 11, 1, "settled")}},
		{"future settled in window", []Job{testJob("SECRET-ID-42", 15, 1, "settled")}},
		{"empty status", []Job{testJob("SECRET-ID-42", 5, 1, "")}},
		{"unknown status", []Job{testJob("SECRET-ID-42", 5, 1, "done")}},
		{"uppercase status", []Job{testJob("SECRET-ID-42", 5, 1, "PENDING")}},
	}
	for _, tc := range cases {
		before := append([]Job(nil), tc.jobs...)
		next, due, err := DueBetween(10, 30, tc.jobs)
		if err == nil || next != 10 || due != nil {
			t.Fatalf("%s: next=%d due=%v err=%v", tc.name, next, due, err)
		}
		if err.Error() == "" || strings.Contains(err.Error(), "SECRET") || strings.ContainsAny(err.Error(), "0123456789") {
			t.Fatalf("%s: error not fixed text: %q", tc.name, err.Error())
		}
		for i := range tc.jobs {
			if tc.jobs[i] != before[i] {
				t.Fatalf("%s: input mutated", tc.name)
			}
		}
	}
}

func TestDueBetweenSettlementCapAtomic(t *testing.T) {
	makeJobs := func(n int) []Job {
		jobs := make([]Job, 0, n+2)
		for i := 0; i < n; i++ {
			jobs = append(jobs, testJob("p"+string(rune('A'+i%26))+"-"+strings.Repeat("x", i/26), int64(11+i), int64(i+1), "pending"))
		}
		jobs = append(jobs, testJob("settled", 5, 1000, "settled"))
		jobs = append(jobs, testJob("cancelled", 12, 1001, "cancelled"))
		return jobs
	}
	next, due, err := DueBetween(10, 200, makeJobs(MaxSettlements))
	if err != nil || next != 210 || len(due) != MaxSettlements {
		t.Fatalf("at cap: next=%d len=%d err=%v", next, len(due), err)
	}
	over := makeJobs(MaxSettlements + 1)
	before := append([]Job(nil), over...)
	next, due, err = DueBetween(10, 200, over)
	if err == nil || next != 10 || due != nil {
		t.Fatalf("over cap: next=%d due=%v err=%v", next, due, err)
	}
	for i := range over {
		if over[i] != before[i] {
			t.Fatalf("over cap mutated input at %d", i)
		}
	}
}

func TestDueBetweenRepeatedRunAndSettle(t *testing.T) {
	jobs := []Job{
		testJob("a", 12, 2, "pending"),
		testJob("b", 12, 1, "pending"),
		testJob("c", 40, 3, "pending"),
	}
	n1, d1, err := DueBetween(10, 15, jobs)
	if err != nil {
		t.Fatal(err)
	}
	n2, d2, err := DueBetween(10, 15, jobs)
	if err != nil || n1 != n2 || len(d1) != len(d2) || len(d1) != 2 {
		t.Fatalf("repeat differs: %v %v %d %d %v", n1, n2, len(d1), len(d2), err)
	}
	for i := range d1 {
		if d1[i] != d2[i] {
			t.Fatalf("repeat item %d differs", i)
		}
	}
	settled := append([]Job(nil), jobs...)
	for i := range settled {
		if settled[i].ID == "a" || settled[i].ID == "b" {
			settled[i].Status = "settled"
		}
	}
	n3, d3, err := DueBetween(n1, 5, settled)
	if err != nil || n3 != 30 || len(d3) != 0 || d3 == nil {
		t.Fatalf("after settle: next=%d due=%v err=%v", n3, d3, err)
	}
	n4, d4, err := DueBetween(n3, 5, settled)
	if err != nil || n4 != 35 || len(d4) != 0 {
		t.Fatalf("no reread: next=%d due=%v err=%v", n4, d4, err)
	}
}
