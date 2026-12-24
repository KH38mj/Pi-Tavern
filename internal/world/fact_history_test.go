package world

import (
	"errors"
	"testing"
)

func minutePtr(v int64) *int64 { return &v }

func coffeeHistory(end *int64) []FactRevision {
	return []FactRevision{
		{
			ID: "fact-coffee", Subject: "heroine", Predicate: "likes_coffee",
			Value: "dislikes", Evidence: "turn:1:v1", Kind: "initial",
			Revision: 1, From: 0, To: end, RecordedAt: 1700000000000,
		},
		{
			ID: "fact-coffee", Subject: "heroine", Predicate: "likes_coffee",
			Value: "likes", Evidence: "turn:5:v1", Supersedes: "turn:1:v1",
			Kind: "change", Revision: 2, From: 60, To: end, RecordedAt: 1700000005000,
		},
	}
}

func TestFactAtCoffeePreferenceChange(t *testing.T) {
	history := coffeeHistory(minutePtr(100))
	got, ok, err := FactAt(history, 59)
	if err != nil || !ok || got.Value != "dislikes" || got.Kind != "initial" || got.Revision != 1 {
		t.Fatalf("minute 59 = %+v, %v, %v", got, ok, err)
	}
	if got.From != 0 || got.To == nil || *got.To != 60 {
		t.Fatalf("minute 59 interval = [%d,%v)", got.From, got.To)
	}
	got, ok, err = FactAt(history, 60)
	if err != nil || !ok || got.Value != "likes" || got.Kind != "change" || got.Revision != 2 {
		t.Fatalf("minute 60 = %+v, %v, %v", got, ok, err)
	}
	if got.From != 60 || got.To == nil || *got.To != 100 {
		t.Fatalf("minute 60 interval = [%d,%v)", got.From, got.To)
	}
	if _, ok, err = FactAt(history, 100); err != nil || ok {
		t.Fatalf("minute 100 should be outside closed segment, ok=%v err=%v", ok, err)
	}
	if history[0].To == nil || *history[0].To != 100 {
		t.Fatalf("input history was mutated: %+v", history[0].To)
	}

	open := coffeeHistory(nil)
	got, ok, err = FactAt(open, 5000)
	if err != nil || !ok || got.Value != "likes" || got.To != nil {
		t.Fatalf("open change at 5000 = %+v, %v, %v", got, ok, err)
	}
	got, ok, err = FactAt(open, 30)
	if err != nil || !ok || got.Value != "dislikes" || got.To == nil || *got.To != 60 {
		t.Fatalf("open change at 30 = %+v, %v, %v", got, ok, err)
	}
}

func TestFactAtCorrectionRestoresLatestValue(t *testing.T) {
	history := []FactRevision{
		{
			ID: "fact-kin", Subject: "heroine", Predicate: "sister_rank",
			Value: "older_sister", Evidence: "turn:2:v1", Kind: "initial",
			Revision: 1, From: 10, RecordedAt: 1700000010000,
		},
		{
			ID: "fact-kin", Subject: "heroine", Predicate: "sister_rank",
			Value: "younger_sister", Evidence: "turn:7:v1", Supersedes: "turn:2:v1",
			Kind: "correct", Revision: 2, From: 10, RecordedAt: 1700000020000,
		},
	}
	got, ok, err := FactAt(history, 10)
	if err != nil || !ok {
		t.Fatalf("corrected query = %+v, %v, %v", got, ok, err)
	}
	if got.Value != "younger_sister" || got.Kind != "correct" || got.Revision != 2 ||
		got.Evidence != "turn:7:v1" || got.Supersedes != "turn:2:v1" {
		t.Fatalf("corrected revision = %+v", got)
	}
	if got.From != 10 || got.To != nil {
		t.Fatalf("correction must keep full interval, got [%d,%v)", got.From, got.To)
	}
	if history[0].Value != "older_sister" || history[0].Kind != "initial" {
		t.Fatalf("original erroneous record must be preserved: %+v", history[0])
	}
	if _, ok, err = FactAt(history, 9); err != nil || ok {
		t.Fatalf("minute before interval should have no fact, ok=%v err=%v", ok, err)
	}
	if got, ok, err = FactAt(history, 99999); err != nil || !ok || got.Value != "younger_sister" {
		t.Fatalf("corrected tail query = %+v, %v, %v", got, ok, err)
	}
}

func TestFactAtLockBoundaryAndUnlock(t *testing.T) {
	base := FactRevision{
		ID: "fact-coffee", Subject: "heroine", Predicate: "likes_coffee",
		Value: "likes", Evidence: "e1", Kind: "initial", Revision: 1,
		From: 0, To: minutePtr(120), RecordedAt: 1000,
	}
	lock := FactRevision{
		ID: base.ID, Subject: base.Subject, Predicate: base.Predicate,
		Value: base.Value, Evidence: "e2", Supersedes: "e1", Kind: "lock",
		Revision: 2, From: 0, To: minutePtr(120), RecordedAt: 1100, Locked: true,
	}
	locked := []FactRevision{base, lock}
	got, ok, err := FactAt(locked, 10)
	if err != nil || !ok || !got.Locked || got.Kind != "lock" || got.Value != "likes" {
		t.Fatalf("locked query = %+v, %v, %v", got, ok, err)
	}
	if got.To == nil || *got.To != 120 {
		t.Fatalf("lock must not alter interval: %+v", got.To)
	}

	with := func(next FactRevision) []FactRevision {
		return append(append([]FactRevision{}, locked...), next)
	}
	change := FactRevision{
		ID: base.ID, Subject: base.Subject, Predicate: base.Predicate,
		Value: "dislikes", Evidence: "e3", Supersedes: "e2", Kind: "change",
		Revision: 3, From: 30, To: minutePtr(120), RecordedAt: 1200,
	}
	if _, _, err = FactAt(with(change), 30); !errors.Is(err, ErrFactLocked) {
		t.Fatalf("change while locked = %v", err)
	}
	correct := change
	correct.Kind = "correct"
	correct.From, correct.To = 0, minutePtr(120)
	if _, _, err = FactAt(with(correct), 10); !errors.Is(err, ErrFactLocked) {
		t.Fatalf("correct while locked = %v", err)
	}
	relock := lock
	relock.Evidence, relock.Supersedes, relock.Revision = "e4", "e2", 3
	if _, _, err = FactAt(with(relock), 10); !errors.Is(err, ErrFactLocked) {
		t.Fatalf("double lock = %v", err)
	}
	unlock := lock
	unlock.Evidence, unlock.Supersedes, unlock.Revision = "e5", "e2", 3
	unlock.Kind, unlock.Locked = "unlock", false
	stillLockedWrong := lock
	stillLockedWrong.Evidence, stillLockedWrong.Supersedes, stillLockedWrong.Revision = "e5", "e2", 3
	stillLockedWrong.Kind = "unlock"
	if _, _, err = FactAt(with(stillLockedWrong), 10); !errors.Is(err, ErrFactLockState) {
		t.Fatalf("unlock keeping Locked=true = %v", err)
	}
	unlockedHistory := with(unlock)
	got, ok, err = FactAt(unlockedHistory, 10)
	if err != nil || !ok || got.Locked || got.Kind != "unlock" {
		t.Fatalf("unlock query = %+v, %v, %v", got, ok, err)
	}
	after := change
	after.Evidence, after.Supersedes, after.Revision = "e6", "e5", 4
	final := append(unlockedHistory, after)
	got, ok, err = FactAt(final, 30)
	if err != nil || !ok || got.Value != "dislikes" || got.Kind != "change" {
		t.Fatalf("change after unlock = %+v, %v, %v", got, ok, err)
	}
	got, ok, err = FactAt(final, 20)
	if err != nil || !ok || got.Value != "likes" || got.To == nil || *got.To != 30 {
		t.Fatalf("segment before post-unlock change = %+v, %v, %v", got, ok, err)
	}
}

func TestFactAtRejectsSpeechAndInvalidHistory(t *testing.T) {
	good := FactRevision{
		ID: "fact-coffee", Subject: "heroine", Predicate: "likes_coffee",
		Value: "dislikes", Evidence: "turn:1:v1", Kind: "initial",
		Revision: 1, From: 0, RecordedAt: 1000,
	}
	cases := []struct {
		name    string
		history []FactRevision
		minute  int64
		want    error
	}{
		{"speech kind", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "speech", Revision: 1, From: 0, RecordedAt: 1}}, 0, ErrFactKind},
		{"speech evidence", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "speech:turn:3", Kind: "initial", Revision: 1, From: 0, RecordedAt: 1}}, 0, ErrFactSpeechSource},
		{"negative minute", []FactRevision{good}, -1, ErrFactQueryMinute},
		{"empty id", []FactRevision{{ID: "", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "initial", Revision: 1, From: 0, RecordedAt: 1}}, 0, ErrFactIdentity},
		{"missing evidence", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "", Kind: "initial", Revision: 1, From: 0, RecordedAt: 1}}, 0, ErrFactEvidence},
		{"zero recorded", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "initial", Revision: 1, From: 0, RecordedAt: 0}}, 0, ErrFactRecordedAt},
		{"negative from", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "initial", Revision: 1, From: -1, RecordedAt: 1}}, 0, ErrFactInterval},
		{"empty interval", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "initial", Revision: 1, From: 5, To: minutePtr(5), RecordedAt: 1}}, 0, ErrFactInterval},
		{"first not initial", []FactRevision{{ID: "f", Subject: "s", Predicate: "p", Value: "v", Evidence: "e1", Kind: "change", Revision: 1, From: 5, RecordedAt: 1}}, 5, ErrFactKind},
		{"gap revision", []FactRevision{good, {ID: "fact-coffee", Subject: "heroine", Predicate: "likes_coffee", Value: "likes", Evidence: "e2", Supersedes: "turn:1:v1", Kind: "change", Revision: 3, From: 10, RecordedAt: 2000}}, 10, ErrFactRevisionOrder},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := FactAt(tc.history, tc.minute)
			if !errors.Is(err, tc.want) || ok {
				t.Fatalf("got ok=%v err=%v, want %v", ok, err, tc.want)
			}
			if tc.name == "speech evidence" && err.Error() != ErrFactSpeechSource.Error() {
				t.Fatalf("speech error must be a fixed category, got %q", err.Error())
			}
		})
	}
	if got, ok, err := FactAt(nil, 12); err != nil || ok || got != (FactRevision{}) {
		t.Fatalf("empty history = %+v, %v, %v", got, ok, err)
	}
}

func TestFactAtRejectsBrokenRevisionRules(t *testing.T) {
	first := FactRevision{
		ID: "f", Subject: "s", Predicate: "p", Value: "a", Evidence: "e1",
		Kind: "initial", Revision: 1, From: 0, To: minutePtr(100), RecordedAt: 1000,
	}
	next := func(kind, value, evidence, supersedes string, rev, from int64, to *int64) FactRevision {
		return FactRevision{
			ID: "f", Subject: "s", Predicate: "p", Value: value, Evidence: evidence,
			Supersedes: supersedes, Kind: kind, Revision: rev, From: from, To: to, RecordedAt: 2000,
		}
	}
	cases := []struct {
		name    string
		history []FactRevision
		minute  int64
		want    error
	}{
		{"subject mismatch", []FactRevision{first, func() FactRevision {
			r := next("change", "b", "e2", "e1", 2, 10, minutePtr(100))
			r.Subject = "other"
			return r
		}()}, 10, ErrFactIdentity},
		{"predicate mismatch", []FactRevision{first, func() FactRevision {
			r := next("change", "b", "e2", "e1", 2, 10, minutePtr(100))
			r.Predicate = "q"
			return r
		}()}, 10, ErrFactIdentity},
		{"duplicate evidence", []FactRevision{first, next("change", "b", "e1", "e1", 2, 10, minutePtr(100))}, 10, ErrFactEvidence},
		{"missing supersedes", []FactRevision{first, next("change", "b", "e2", "", 2, 10, minutePtr(100))}, 10, ErrFactSupersedes},
		{"wrong supersedes", []FactRevision{first, next("change", "b", "e2", "e0", 2, 10, minutePtr(100))}, 10, ErrFactSupersedes},
		{"change at same from", []FactRevision{first, next("change", "b", "e2", "e1", 2, 0, minutePtr(100))}, 0, ErrFactChangeTime},
		{"change at old to", []FactRevision{first, next("change", "b", "e2", "e1", 2, 100, minutePtr(150))}, 0, ErrFactChangeTime},
		{"change same value", []FactRevision{first, next("change", "a", "e2", "e1", 2, 10, minutePtr(100))}, 0, ErrFactChangeValue},
		{"change drops end", []FactRevision{first, next("change", "b", "e2", "e1", 2, 10, nil)}, 0, ErrFactInterval},
		{"correct shifts from", []FactRevision{first, next("correct", "b", "e2", "e1", 2, 5, minutePtr(100))}, 0, ErrFactInterval},
		{"correct drops end", []FactRevision{first, next("correct", "b", "e2", "e1", 2, 0, nil)}, 0, ErrFactInterval},
		{"lock alters value", []FactRevision{first, func() FactRevision {
			r := next("lock", "b", "e2", "e1", 2, 0, minutePtr(100))
			r.Locked = true
			return r
		}()}, 0, ErrFactLockState},
		{"unlock when open", []FactRevision{first, next("unlock", "a", "e2", "e1", 2, 0, minutePtr(100))}, 0, ErrFactLockState},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok, err := FactAt(tc.history, tc.minute); !errors.Is(err, tc.want) || ok {
				t.Fatalf("got ok=%v err=%v, want %v", ok, err, tc.want)
			}
		})
	}
}

func TestFactAtOutputDoesNotAliasAndIgnoresRecordedOrder(t *testing.T) {
	history := []FactRevision{
		{
			ID: "f", Subject: "s", Predicate: "p", Value: "a", Evidence: "e1",
			Kind: "initial", Revision: 1, From: 0, To: minutePtr(100), RecordedAt: 9000,
		},
		{
			ID: "f", Subject: "s", Predicate: "p", Value: "b", Evidence: "e2",
			Supersedes: "e1", Kind: "change", Revision: 2, From: 10,
			To: minutePtr(100), RecordedAt: 1000,
		},
	}
	got, ok, err := FactAt(history, 20)
	if err != nil || !ok || got.Revision != 2 {
		t.Fatalf("non-monotonic recorded time = %+v, %v, %v", got, ok, err)
	}
	if got.To == history[1].To {
		t.Fatalf("output To aliases history")
	}
	*got.To = 777
	if *history[1].To != 100 {
		t.Fatalf("mutating output changed history: %d", *history[1].To)
	}
	old, ok, err := FactAt(history, 5)
	if err != nil || !ok || old.Revision != 1 || old.To == nil || *old.To != 10 {
		t.Fatalf("old segment = %+v, %v, %v", old, ok, err)
	}
	if old.To == history[0].To || old.To == history[1].To {
		t.Fatalf("truncated To aliases history")
	}
	*old.To = 1
	if *history[0].To != 100 || *history[1].To != 100 {
		t.Fatalf("old segment mutation leaked into history")
	}
	history[1].To = minutePtr(333)
	if *got.To != 777 {
		t.Fatalf("mutating history changed output: %d", *got.To)
	}
}
