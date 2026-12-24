package world

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestKnowledgeAtSeparateTruthAndWitnesses(t *testing.T) {
	pub := Audience{Public: true}
	staff := Audience{Readers: []string{"player", "clerk"}}
	msg := Speech{ID: "line", Evidence: "quote", Minute: 3, Speaker: "clerk", Listeners: []string{"player", "guest"}, Text: "I dislike coffee"}
	h := coffeeHistory(nil)
	h[1].Value = "CONFIDENTIAL_PREFERENCE"
	records := []KnowledgeRecord{
		{Source: Source{ID: "chapter", Scope: pub, Parents: []string{"private-note"}}},
		{Source: Source{ID: "quote", Scope: pub}, Speech: &msg},
		{Source: Source{ID: h[0].Evidence, Scope: pub}, Fact: &h[0]},
		{Source: Source{ID: h[1].Evidence, Scope: pub, Parents: []string{"digest"}}, Fact: &h[1]},
		{Source: Source{ID: "private-note", Scope: staff}},
		{Source: Source{ID: "digest", Scope: pub, Parents: []string{"chapter"}}},
	}
	for _, tc := range []struct {
		minute  int64
		present []string
		value   string
		heard   bool
	}{
		{2, nil, "dislikes", false}, {3, []string{"player", "guest"}, "dislikes", true},
		{60, []string{"clerk", "player"}, h[1].Value, true}, {60, []string{"player", "guest"}, "", true},
		{60, []string{"messenger"}, "", false}, {60, nil, "", false},
	} {
		got, err := KnowledgeAt(records, tc.minute, tc.present)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Facts) > 1 || len(got.Speech) > 1 || (len(got.Speech) == 1) != tc.heard {
			t.Fatal("wrong witness scope")
		}
		if tc.heard && (got.Speech[0].Text != msg.Text || got.Speech[0].Speaker != msg.Speaker) {
			t.Fatal("speech changed")
		}
		if tc.value == "" && len(got.Facts) != 0 || tc.value != "" && (len(got.Facts) != 1 || got.Facts[0].Value != tc.value) {
			t.Fatal("wrong truth")
		}
		raw, _ := json.Marshal(got)
		for _, secret := range []string{"Evidence", "Listeners", "Supersedes", "RecordedAt", "private-note", "turn:5:v1"} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("operational data leaked")
			}
		}
		if tc.value != h[1].Value && strings.Contains(string(raw), h[1].Value) {
			t.Fatal("private fact leaked")
		}
	}
	// A public lock cannot declassify a restricted correction, nor can an
	// unlabelled transcript be disclosed even to a listener.
	lock := h[1]
	lock.Kind = "lock"
	lock.Locked = true
	lock.Evidence = "lock"
	lock.Supersedes = h[1].Evidence
	lock.Revision++
	records = append(records, KnowledgeRecord{Source: Source{ID: "lock", Scope: pub}, Fact: &lock})
	records[1].Source.Scope = Audience{}
	got, err := KnowledgeAt(records, 61, []string{"guest"})
	if err != nil || len(got.Facts)+len(got.Speech) != 0 {
		t.Fatal("widened audience", err)
	}
}

func TestKnowledgeAtRejectsSpeechAsEvidence(t *testing.T) {
	pub := Audience{Public: true}
	h := coffeeHistory(nil)
	line := Speech{ID: "line", Evidence: "opaque", Speaker: "player", Text: "SENTINEL"}
	records := []KnowledgeRecord{
		{Source: Source{ID: "opaque", Scope: pub}, Speech: &line},
		{Source: Source{ID: "summary", Scope: pub, Parents: []string{"opaque"}}},
		{Source: Source{ID: h[0].Evidence, Scope: pub, Parents: []string{"summary"}}, Fact: &h[0]},
	}
	reject := func() {
		t.Helper()
		v, err := KnowledgeAt(records, 5, []string{"player"})
		if err == nil || strings.Contains(err.Error(), line.Text) || len(v.Speech)+len(v.Facts) != 0 {
			t.Fatal("accepted invalid evidence or returned partial results")
		}
	}
	reject()
	records[2].Source.Parents = nil
	records[2].Source.ID = "unbound"
	reject()
	records[2].Source.ID = h[0].Evidence
	records[2].Speech = &line
	reject()
	records[2].Speech = nil
	records[1].Source.Parents = []string{"missing"}
	reject()
}
