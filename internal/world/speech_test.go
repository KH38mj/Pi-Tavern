package world

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHeardSpeechFiltersByMinuteAndPresentOrder(t *testing.T) {
	records := []Speech{
		{ID: "s-10", Speaker: "alice", Text: "late", Evidence: "ev-10", Minute: 10, Listeners: []string{"bob"}},
		{ID: "s-0", Speaker: "alice", Text: "start", Evidence: "ev-0", Minute: 0, Listeners: []string{"bob", "carol"}},
		{ID: "s-5", Speaker: "bob", Text: "mid", Evidence: "ev-5", Minute: 5},
		{ID: "s-5b", Speaker: "carol", Text: "mid two", Evidence: "ev-5b", Minute: 5, Listeners: []string{"alice"}},
	}
	got, err := HeardSpeech(records, 5, []string{"bob"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 2 || got[0].ID != "s-0" || got[1].ID != "s-5" {
		t.Fatalf("want [s-0 s-5], got %+v", got)
	}
	// Every present ID must be inside the audience; one unlisted observer hides it.
	got, err = HeardSpeech(records, 5, []string{"alice", "bob"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "s-0" {
		t.Fatalf("want only s-0 when alice and bob are present, got %+v", got)
	}
	// Exactly at the record minute is included; a minute earlier excludes it.
	got, err = HeardSpeech(records, 4, []string{"alice"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "s-0" {
		t.Fatalf("want only s-0 at minute 4, got %+v", got)
	}
	// Minute zero is a valid boundary.
	got, err = HeardSpeech(records, 0, []string{"alice"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "s-0" {
		t.Fatalf("want only s-0 at minute 0, got %+v", got)
	}
	got, err = HeardSpeech(records, 5, []string{"carol"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 2 || got[0].ID != "s-0" || got[1].ID != "s-5b" {
		t.Fatalf("want s-0 and s-5b for carol, got %+v", got)
	}
	// Input order is preserved even when minutes are not sorted.
	ordered := []Speech{
		{ID: "late", Speaker: "alice", Text: "a", Evidence: "ev-a", Minute: 9},
		{ID: "early", Speaker: "alice", Text: "b", Evidence: "ev-b", Minute: 1},
		{ID: "middle", Speaker: "alice", Text: "c", Evidence: "ev-c", Minute: 5},
	}
	got, err = HeardSpeech(ordered, 9, []string{"alice"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 3 || got[0].ID != "late" || got[1].ID != "early" || got[2].ID != "middle" {
		t.Fatalf("want input order [late early middle], got %+v", got)
	}
	// Zero listeners still lets the speaker see their own speech, nobody else.
	solo := []Speech{{ID: "solo", Speaker: "bob", Text: "alone", Evidence: "ev-solo", Minute: 2}}
	got, err = HeardSpeech(solo, 2, []string{"bob"})
	if err != nil || len(got) != 1 {
		t.Fatalf("speaker must hear zero-listener speech, got %+v err %v", got, err)
	}
	got, err = HeardSpeech(solo, 2, []string{"alice"})
	if err != nil || len(got) != 0 {
		t.Fatalf("non-speaker must not hear zero-listener speech, got %+v err %v", got, err)
	}
	// No present set means nobody is known to be listening.
	got, err = HeardSpeech(records, 100, nil)
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("nil present must hide every speech, got %+v", got)
	}
}

func TestHeardSpeechHidesPrivateSentinelFromUnknownPresence(t *testing.T) {
	const sentinel = "PRIVATE-SENTINEL-c947797"
	records := []Speech{{
		ID: "whisper", Speaker: "alice", Text: sentinel, Evidence: "ev-whisper",
		Minute: 3, Listeners: []string{"bob"},
	}}
	for _, present := range [][]string{{"bob"}, {"alice"}, {"alice", "bob"}} {
		got, err := HeardSpeech(records, 3, present)
		if err != nil {
			t.Fatalf("HeardSpeech(%v) returned error: %v", present, err)
		}
		if len(got) != 1 || got[0].Text != sentinel {
			t.Fatalf("authorized presence %v must see sentinel, got %+v", present, got)
		}
	}
	for _, present := range [][]string{
		nil, {}, {"carol"}, {"bob", "carol"}, {"bob", ""}, {"bob", " bob"}, {"bob", "bob\n"},
	} {
		got, err := HeardSpeech(records, 3, present)
		if err != nil {
			t.Fatalf("HeardSpeech(%v) returned error: %v", present, err)
		}
		if len(got) != 0 {
			t.Fatalf("unknown/malformed presence %v leaked sentinel: %+v", present, got)
		}
	}
	got, err := HeardSpeech(records, 2, []string{"bob"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("future speech must be hidden, got %+v", got)
	}
}

func TestHeardSpeechRejectsMalformedRecords(t *testing.T) {
	mk := func() Speech {
		return Speech{ID: "speech-1", Speaker: "alice", Text: "hello", Evidence: "ev-1", Minute: 1, Listeners: []string{"bob"}}
	}
	with := func(change func(*Speech)) []Speech {
		r := mk()
		change(&r)
		return []Speech{r}
	}
	dupID := mk()
	dupID.Evidence = "ev-2"
	dupEvidence := mk()
	dupEvidence.ID = "speech-2"
	tooMany := make([]string, maxSpeechListeners+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("listener-%02d", i)
	}
	cases := []struct {
		name    string
		records []Speech
		minute  int64
		want    error
	}{
		{"negative query minute", []Speech{mk()}, -1, ErrSpeechNegativeMinute},
		{"negative record minute", with(func(r *Speech) { r.Minute = -5 }), 1, ErrSpeechNegativeMinute},
		{"empty id", with(func(r *Speech) { r.ID = "" }), 1, ErrSpeechInvalidField},
		{"blank id", with(func(r *Speech) { r.ID = "  " }), 1, ErrSpeechInvalidField},
		{"control in id", with(func(r *Speech) { r.ID = "a\x00b" }), 1, ErrSpeechInvalidField},
		{"invalid utf8 id", with(func(r *Speech) { r.ID = "a\xffb" }), 1, ErrSpeechInvalidField},
		{"oversize id", with(func(r *Speech) { r.ID = strings.Repeat("i", maxAudienceIDBytes+1) }), 1, ErrSpeechInvalidField},
		{"duplicate id", []Speech{mk(), dupID}, 2, ErrDuplicateSpeechID},
		{"duplicate evidence", []Speech{mk(), dupEvidence}, 2, ErrDuplicateSpeechEvidence},
		{"empty evidence", with(func(r *Speech) { r.Evidence = "" }), 1, ErrSpeechInvalidField},
		{"malformed evidence", with(func(r *Speech) { r.Evidence = "ev\t1" }), 1, ErrSpeechInvalidField},
		{"empty speaker", with(func(r *Speech) { r.Speaker = "" }), 1, ErrSpeechInvalidField},
		{"malformed speaker", with(func(r *Speech) { r.Speaker = "alice " }), 1, ErrSpeechInvalidField},
		{"empty text", with(func(r *Speech) { r.Text = "" }), 1, ErrSpeechInvalidField},
		{"blank text", with(func(r *Speech) { r.Text = " \n\t" }), 1, ErrSpeechInvalidField},
		{"invalid utf8 text", with(func(r *Speech) { r.Text = "a\xffb" }), 1, ErrSpeechInvalidField},
		{"oversize text", with(func(r *Speech) { r.Text = strings.Repeat("a", maxSpeechTextBytes+1) }), 1, ErrSpeechInvalidField},
		{"malformed listener", with(func(r *Speech) { r.Listeners = []string{" bob"} }), 1, ErrSpeechInvalidField},
		{"duplicate listener", with(func(r *Speech) { r.Listeners = []string{"bob", "bob"} }), 1, ErrSpeechDuplicateListener},
		{"listener repeats speaker", with(func(r *Speech) { r.Listeners = []string{"alice"} }), 1, ErrSpeechListenerIsSpeaker},
		{"too many listeners", with(func(r *Speech) { r.Listeners = tooMany }), 1, ErrSpeechTooManyListeners},
		{"future record still validated", []Speech{{ID: "future", Speaker: "alice", Text: " ", Evidence: "ev-f", Minute: 99}}, 0, ErrSpeechInvalidField},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := HeardSpeech(tc.records, tc.minute, []string{"alice"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("want error %v, got %v", tc.want, err)
			}
		})
	}
}

func TestHeardSpeechErrorsNeverEchoTextOrID(t *testing.T) {
	const secretID = "SECRET-SPEECH-ID-42"
	const secretText = "SECRET-SPEECH-TEXT-42"
	cases := [][]Speech{
		{{ID: secretID, Speaker: "alice", Text: secretText, Evidence: "ev-1", Minute: -1}},
		{{ID: secretID, Speaker: " ", Text: secretText, Evidence: "ev-1", Minute: 1}},
		{{ID: secretID, Speaker: "alice", Text: secretText, Evidence: "ev-1", Minute: 1, Listeners: []string{"alice"}}},
		{{ID: secretID, Speaker: "alice", Text: secretText, Evidence: "ev-1", Minute: 1}, {ID: secretID, Speaker: "bob", Text: "x", Evidence: "ev-2", Minute: 1}},
		{{ID: secretID, Speaker: "alice", Text: strings.Repeat("x", maxSpeechTextBytes+1), Evidence: "ev-1", Minute: 1}},
		{{ID: secretID, Speaker: "alice", Text: secretText, Evidence: "ev-1", Minute: 1, Listeners: []string{"bob", "bob"}}},
	}
	for i, records := range cases {
		_, err := HeardSpeech(records, 10, []string{"alice"})
		if err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		if strings.Contains(err.Error(), secretID) || strings.Contains(err.Error(), secretText) {
			t.Fatalf("case %d: error echoed input: %q", i, err.Error())
		}
	}
}

func TestHeardSpeechLimitsAndIndependentCopies(t *testing.T) {
	id := strings.Repeat("i", maxAudienceIDBytes)
	evidence := strings.Repeat("e", maxAudienceIDBytes)
	text := strings.Repeat("狐", 1365) + "a"
	if len(text) != maxSpeechTextBytes {
		t.Fatalf("test fixture must be exactly %d bytes, got %d", maxSpeechTextBytes, len(text))
	}
	listeners := make([]string, maxSpeechListeners)
	for i := range listeners {
		listeners[i] = fmt.Sprintf("listener-%02d", i)
	}
	records := []Speech{{ID: id, Speaker: "alice", Text: text, Evidence: evidence, Minute: 7, Listeners: listeners}}
	present := append([]string{"alice"}, listeners...)
	got, err := HeardSpeech(records, 7, present)
	if err != nil {
		t.Fatalf("max-size record rejected: %v", err)
	}
	if len(got) != 1 || got[0].Text != text || len(got[0].Listeners) != maxSpeechListeners {
		t.Fatalf("max-size record was not returned intact")
	}
	got[0].Listeners[0] = "mallory"
	if records[0].Listeners[0] != "listener-00" {
		t.Fatalf("result listener slice aliases input")
	}
	records[0].Listeners[1] = "changed"
	if got[0].Listeners[1] != "listener-01" {
		t.Fatalf("input mutation leaked into earlier result")
	}
	again, err := HeardSpeech(records, 7, []string{"alice"})
	if err != nil || len(again) != 1 || again[0].Listeners[1] != "changed" {
		t.Fatalf("fresh call must read current input, got %+v err %v", again, err)
	}
	records[0].ID = "tampered"
	if got[0].ID != id {
		t.Fatalf("result must keep its own copy of the record")
	}
}

func TestHeardSpeechKeepsSpeakersSeparateAndNeverInfersFacts(t *testing.T) {
	// A speech may contradict a private preference; the helper only reports who
	// said what per declared listeners and never turns speech into facts.
	preference := "likes coffee"
	records := []Speech{
		{ID: "claim", Speaker: "alice", Text: "I hate coffee", Evidence: "ev-claim", Minute: 5, Listeners: []string{"bob", "carol"}},
		{ID: "reply", Speaker: "bob", Text: "since when?", Evidence: "ev-reply", Minute: 5, Listeners: []string{"alice"}},
		{ID: "aside", Speaker: "carol", Text: "she is lying", Evidence: "ev-aside", Minute: 6, Listeners: []string{"bob"}},
	}
	got, err := HeardSpeech(records, 6, []string{"alice", "bob"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 2 || got[0].ID != "claim" || got[1].ID != "reply" {
		t.Fatalf("want claim and reply only, got %+v", got)
	}
	if got[0].Text != "I hate coffee" || preference != "likes coffee" {
		t.Fatalf("speech must keep exact text without touching preference")
	}
	// Earlier history keeps only records at or before that minute.
	got, err = HeardSpeech(records, 5, []string{"alice", "bob"})
	if err != nil || len(got) != 2 || got[0].ID != "claim" || got[1].ID != "reply" {
		t.Fatalf("minute 5 history mismatch: %+v err %v", got, err)
	}
	got, err = HeardSpeech(records, 0, []string{"alice", "bob"})
	if err != nil || len(got) != 0 {
		t.Fatalf("minute 0 history must be empty, got %+v err %v", got, err)
	}
	// Carol only listed bob as witness, so alice must not see her aside.
	got, err = HeardSpeech(records, 6, []string{"carol", "bob"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 2 || got[0].ID != "claim" || got[1].ID != "aside" {
		t.Fatalf("carol and bob must hear claim and aside, got %+v", got)
	}
	got, err = HeardSpeech(records, 6, []string{"alice"})
	if err != nil {
		t.Fatalf("HeardSpeech returned error: %v", err)
	}
	if len(got) != 2 || got[0].ID != "claim" || got[1].ID != "reply" {
		t.Fatalf("alice alone must hear claim and reply, got %+v", got)
	}
}
