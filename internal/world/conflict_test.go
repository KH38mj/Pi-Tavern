package world

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func conflictRev(id, subject, predicate, value, evidence, kind string, revision, from int64, to *int64) FactRevision {
	return FactRevision{
		ID: id, Subject: subject, Predicate: predicate, Value: value,
		Evidence: evidence, Kind: kind, Revision: revision, From: from,
		To: to, RecordedAt: 1700000000000 + revision,
	}
}

func conflictSupersede(prev FactRevision, value, evidence, kind string, revision int64, from int64, to *int64) FactRevision {
	r := conflictRev(prev.ID, prev.Subject, prev.Predicate, value, evidence, kind, revision, from, to)
	r.Supersedes = prev.Evidence
	r.Locked = kind == factKindLock
	return r
}

func TestFactConflictsOverlapUsesEffectiveEvidence(t *testing.T) {
	a := []FactRevision{conflictRev("fact-a", "heroine", "likes_coffee", "likes", "turn:1:v1", "initial", 1, 0, minutePtr(100))}
	b := []FactRevision{conflictRev("fact-b", "heroine", "likes_coffee", "dislikes", "turn:2:v1", "initial", 1, 50, minutePtr(120))}
	got, err := FactConflicts([][]FactRevision{a, b}, []string{"likes_coffee"})
	if err != nil || len(got) != 1 {
		t.Fatalf("conflicts = %+v, %v", got, err)
	}
	if got[0].Left != "turn:1:v1" || got[0].Right != "turn:2:v1" || got[0].From != 50 ||
		got[0].To == nil || *got[0].To != 100 {
		t.Fatalf("conflict = %+v", got[0])
	}
	if b[0].To == nil || *b[0].To != 120 || a[0].Value != "likes" {
		t.Fatalf("input history mutated: %+v %+v", a[0], b[0])
	}
	*got[0].To = 999
	if *b[0].To == 999 {
		t.Fatalf("result aliases input interval")
	}
}

func TestFactConflictsSkipsAdjacentEqualAndUnlisted(t *testing.T) {
	a := []FactRevision{conflictRev("fact-a", "heroine", "likes_coffee", "likes", "e1", "initial", 1, 0, minutePtr(60))}
	b := []FactRevision{conflictRev("fact-b", "heroine", "likes_coffee", "dislikes", "e2", "initial", 1, 60, nil)}
	same := []FactRevision{conflictRev("fact-c", "heroine", "likes_coffee", "likes", "e3", "initial", 1, 0, minutePtr(60))}
	other := []FactRevision{conflictRev("fact-d", "heroine", "mood", "sad", "e4", "initial", 1, 0, nil)}
	if got, err := FactConflicts([][]FactRevision{a, same}, []string{"likes_coffee"}); err != nil || len(got) != 0 {
		t.Fatalf("equal value conflicts = %+v, %v", got, err)
	}
	if got, err := FactConflicts([][]FactRevision{a, b}, []string{"likes_coffee"}); err != nil || len(got) != 0 {
		t.Fatalf("adjacent conflicts = %+v, %v", got, err)
	}
	if got, err := FactConflicts([][]FactRevision{a, b, other}, []string{"mood"}); err != nil || len(got) != 0 {
		t.Fatalf("unlisted predicate conflicts = %+v, %v", got, err)
	}
	open1 := []FactRevision{conflictRev("fact-x", "heroine", "likes_coffee", "likes", "e5", "initial", 1, 10, nil)}
	open2 := []FactRevision{conflictRev("fact-y", "heroine", "likes_coffee", "dislikes", "e6", "initial", 1, 20, nil)}
	got, err := FactConflicts([][]FactRevision{open1, open2}, []string{"likes_coffee"})
	if err != nil || len(got) != 1 || got[0].From != 20 || got[0].To != nil {
		t.Fatalf("open interval conflict = %+v, %v", got, err)
	}
}

func TestFactConflictsCorrectAndLockKeepOneEffective(t *testing.T) {
	initial := conflictRev("fact-a", "heroine", "likes_coffee", "likes", "e1", "initial", 1, 0, nil)
	correct := conflictSupersede(initial, "dislikes", "e2", factKindCorrect, 2, 0, nil)
	lock := conflictSupersede(correct, "dislikes", "e3", factKindLock, 3, 0, nil)
	b := []FactRevision{conflictRev("fact-b", "heroine", "likes_coffee", "likes", "e4", "initial", 1, 0, nil)}
	got, err := FactConflicts([][]FactRevision{[]FactRevision{initial, correct, lock}, b}, []string{"likes_coffee"})
	if err != nil || len(got) != 1 || got[0].Left != "e3" || got[0].Right != "e4" {
		t.Fatalf("lock conflict = %+v, %v", got, err)
	}
	fixed := []FactRevision{initial, conflictSupersede(initial, "likes", "e2", factKindCorrect, 2, 0, nil)}
	fixed[0].Value = "likes"
	if got, err = FactConflicts([][]FactRevision{fixed, b}, []string{"likes_coffee"}); err != nil || len(got) != 0 {
		t.Fatalf("corrected to same value conflicts = %+v, %v", got, err)
	}
}

func TestFactConflictsRejectsInvalidHistories(t *testing.T) {
	valid := conflictRev("fact-a", "heroine", "likes_coffee", "likes", "e1", "initial", 1, 0, nil)
	badKind := valid
	badKind.Kind = "guess"
	dupID := conflictRev("fact-a", "heroine", "likes_coffee", "dislikes", "e2", "initial", 1, 0, nil)
	dupEvidence := conflictRev("fact-b", "heroine", "likes_coffee", "dislikes", "e1", "initial", 1, 0, nil)
	cases := []struct {
		name      string
		histories [][]FactRevision
		want      error
	}{
		{"empty", [][]FactRevision{{}}, ErrFactConflictHistory},
		{"duplicate id", [][]FactRevision{{valid}, {dupID}}, ErrFactConflictDuplicateID},
		{"duplicate evidence", [][]FactRevision{{valid}, {dupEvidence}}, ErrFactConflictDuplicateEvidence},
		{"unknown kind", [][]FactRevision{{badKind}}, ErrFactKind},
	}
	for _, tc := range cases {
		got, err := FactConflicts(tc.histories, []string{"likes_coffee"})
		if !errors.Is(err, tc.want) || len(got) != 0 {
			t.Fatalf("%s: got=%+v err=%v want=%v", tc.name, got, err, tc.want)
		}
		if strings.Contains(err.Error(), "likes_coffee") || strings.Contains(err.Error(), "fact-a") {
			t.Fatalf("%s: error echoed input: %q", tc.name, err.Error())
		}
	}
	if got, err := FactConflicts(nil, []string{"likes_coffee"}); err != nil || len(got) != 0 {
		t.Fatalf("no histories = %+v, %v", got, err)
	}
}

func conflictOpenFact(i int) []FactRevision {
	id := "fact-" + strconv.Itoa(i)
	ev := "e:" + id
	return []FactRevision{conflictRev(id, "heroine", "likes_coffee", id, ev, "initial", 1, 0, nil)}
}

func TestFactConflictsLimitsAndRejectsWholeBatch(t *testing.T) {
	tooMany := make([][]FactRevision, 4097)
	for i := range tooMany {
		tooMany[i] = conflictOpenFact(i)
	}
	if got, err := FactConflicts(tooMany, []string{"likes_coffee"}); !errors.Is(err, ErrFactConflictLimit) || len(got) != 0 {
		t.Fatalf("revision limit = %d, %v", len(got), err)
	}
	fits := tooMany[:4096]
	if got, err := FactConflicts(fits, nil); err != nil || len(got) != 0 {
		t.Fatalf("4096 revisions = %d, %v", len(got), err)
	}
	maxOK := make([][]FactRevision, 45)
	for i := range maxOK {
		maxOK[i] = conflictOpenFact(i)
	}
	got, err := FactConflicts(maxOK, []string{"likes_coffee"})
	if err != nil || len(got) != 45*44/2 {
		t.Fatalf("990 conflicts = %d, %v", len(got), err)
	}
	over := append(maxOK, conflictOpenFact(45))
	if got, err = FactConflicts(over, []string{"likes_coffee"}); !errors.Is(err, ErrFactConflictLimit) || len(got) != 0 {
		t.Fatalf("conflict limit = %d, %v", len(got), err)
	}
}

func TestFactConflictsDeterministicOrder(t *testing.T) {
	a := conflictRev("fact-a", "heroine", "likes_coffee", "likes", "e-z", "initial", 1, 0, minutePtr(80))
	b := conflictRev("fact-b", "heroine", "likes_coffee", "dislikes", "e-a", "initial", 1, 50, nil)
	c := conflictRev("fact-c", "heroine", "age", "20", "e-c", "initial", 1, 0, nil)
	d := conflictRev("fact-d", "heroine", "age", "30", "e-b", "initial", 1, 10, nil)
	left, err := FactConflicts([][]FactRevision{{a}, {b}, {c}, {d}}, []string{"likes_coffee", "age"})
	if err != nil {
		t.Fatal(err)
	}
	right, err := FactConflicts([][]FactRevision{{d}, {b}, {c}, {a}}, []string{"age", "likes_coffee"})
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || !reflect.DeepEqual(left, right) {
		t.Fatalf("order dependent: %+v vs %+v", left, right)
	}
	if left[0].Left != "e-b" || left[0].Right != "e-c" || left[0].From != 10 || left[0].To != nil {
		t.Fatalf("first conflict = %+v", left[0])
	}
	if left[1].Left != "e-a" || left[1].Right != "e-z" || left[1].From != 50 || left[1].To == nil || *left[1].To != 80 {
		t.Fatalf("second conflict = %+v", left[1])
	}
}
