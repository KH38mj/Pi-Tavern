package world

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestAudienceValidPublicPrivateAndZeroValue(t *testing.T) {
	var zero Audience
	if zero.Valid() {
		t.Fatal("zero audience must be invalid: no trusted source")
	}
	if zero.VisibleTo(nil) || zero.VisibleTo([]string{"alice"}) {
		t.Fatal("zero audience must not be visible")
	}

	public := Audience{Public: true}
	if !public.Valid() {
		t.Fatal("public audience with no readers must be valid")
	}
	if !(Audience{Public: true, Readers: []string{}}).Valid() {
		t.Fatal("public audience with empty readers must be valid")
	}
	if (Audience{Public: true, Readers: []string{"alice"}}).Valid() {
		t.Fatal("public audience must not carry readers")
	}

	if (Audience{}).Valid() {
		t.Fatal("private audience with nil readers must be invalid")
	}
	if (Audience{Readers: []string{}}).Valid() {
		t.Fatal("private audience with empty readers must be invalid")
	}
	if !(Audience{Readers: []string{"alice"}}).Valid() {
		t.Fatal("private audience with one valid reader must be valid")
	}
	if !(Audience{Readers: []string{"alice", "bob", "a b"}}).Valid() {
		t.Fatal("private audience with multiple valid readers must be valid")
	}
	if (Audience{Readers: []string{"alice", "alice"}}).Valid() {
		t.Fatal("private audience must reject duplicate readers")
	}
	if !(Audience{Readers: []string{"Alice", "alice"}}).Valid() {
		t.Fatal("exact case-distinct IDs are distinct readers; no case folding")
	}

	maxID := strings.Repeat("x", 128)
	if !(Audience{Readers: []string{maxID}}).Valid() {
		t.Fatal("128-byte reader ID must be valid")
	}
	if (Audience{Readers: []string{strings.Repeat("x", 129)}}).Valid() {
		t.Fatal("129-byte reader ID must be invalid")
	}

	sixtyFour := make([]string, 64)
	for i := range sixtyFour {
		sixtyFour[i] = fmt.Sprintf("reader-%02d", i)
	}
	if !(Audience{Readers: sixtyFour}).Valid() {
		t.Fatal("64 readers must be valid")
	}
	sixtyFive := append(append([]string(nil), sixtyFour...), "reader-64")
	if (Audience{Readers: sixtyFive}).Valid() {
		t.Fatal("65 readers must be invalid")
	}
}

func TestAudienceValidRejectsMalformedIDs(t *testing.T) {
	badIDs := []string{
		"",
		" alice",
		"alice ",
		"\talice",
		"alice\n",
		"\u00a0alice",
		"alice\u3000",
		"a b ",
		"a\x00b",
		"a\nb",
		"a\x7fb",
		"a\u0085b",
		string([]byte{0xff}),
		string([]byte{'a', 0xc3}),
	}
	for _, id := range badIDs {
		if (Audience{Readers: []string{id}}).Valid() {
			t.Errorf("reader ID %q must be invalid", id)
		}
	}
	if !(Audience{Readers: []string{"a b"}}).Valid() {
		t.Fatal("inner space is allowed")
	}
}

func TestAudienceVisibleToPublicAndPrivate(t *testing.T) {
	public := Audience{Public: true}
	for _, present := range [][]string{nil, {}, {"alice"}, {"stranger"}, {" malformed"}} {
		if !public.VisibleTo(present) {
			t.Errorf("public audience must be visible to %#v", present)
		}
	}

	private := Audience{Readers: []string{"alice", "bob"}}
	visible := [][]string{{"alice"}, {"bob"}, {"alice", "bob"}, {"alice", "alice"}}
	for _, present := range visible {
		if !private.VisibleTo(present) {
			t.Errorf("private audience must be visible to %#v", present)
		}
	}
	hidden := [][]string{
		nil,
		{},
		{"stranger"},
		{"alice", "stranger"},
		{"alice", ""},
		{"alice", " bob"},
		{"alice", "bad\x00id"},
	}
	for _, present := range hidden {
		if private.VisibleTo(present) {
			t.Errorf("private audience must not be visible to %#v", present)
		}
	}
}

func TestAudienceVisibleToRejectsInvalidAndNormalizesNothing(t *testing.T) {
	invalid := []Audience{
		{},
		{Public: true, Readers: []string{"alice"}},
		{Readers: []string{}},
		{Readers: []string{"alice", "alice"}},
		{Readers: []string{" alice"}},
	}
	for _, a := range invalid {
		if a.VisibleTo([]string{"alice"}) {
			t.Errorf("invalid audience %#v must not be visible", a)
		}
		if a.VisibleTo(nil) {
			t.Errorf("invalid audience %#v must not be visible to unknown presence", a)
		}
	}

	composed := Audience{Readers: []string{"caf\u00e9"}}
	if composed.VisibleTo([]string{"cafe\u0301"}) {
		t.Fatal("IDs must not be Unicode-normalized before comparison")
	}
	if !composed.VisibleTo([]string{"caf\u00e9"}) {
		t.Fatal("exact composed ID must be visible")
	}
	if (Audience{Readers: []string{"alice "}}).VisibleTo([]string{"alice"}) {
		t.Fatal("padded readership must not match trimmed ID")
	}
}

func TestCommonAudiencePublicPrivateAndInvalidSources(t *testing.T) {
	if got := CommonAudience(nil); got.Valid() || !reflect.DeepEqual(got, Audience{}) {
		t.Fatalf("no sources: got %#v, want zero audience", got)
	}
	if got := CommonAudience([]Audience{}); got.Valid() || !reflect.DeepEqual(got, Audience{}) {
		t.Fatalf("empty sources: got %#v, want zero audience", got)
	}

	public := Audience{Public: true}
	if got := CommonAudience([]Audience{public, {Public: true, Readers: []string{}}}); !reflect.DeepEqual(got, public) || !got.Valid() {
		t.Fatalf("all public: got %#v", got)
	}

	private := Audience{Readers: []string{"bob", "alice"}}
	got := CommonAudience([]Audience{public, private})
	if got.Public || !reflect.DeepEqual(got.Readers, []string{"alice", "bob"}) || !got.Valid() {
		t.Fatalf("public plus private: got %#v", got)
	}

	invalid := []Audience{
		{},
		{Public: true, Readers: []string{"alice"}},
		{Readers: []string{"alice", "alice"}},
		{Readers: []string{" alice"}},
		{Readers: []string{"alice", ""}},
	}
	for _, bad := range invalid {
		if got := CommonAudience([]Audience{public, bad}); !reflect.DeepEqual(got, Audience{}) {
			t.Errorf("invalid source %#v: got %#v, want zero audience", bad, got)
		}
	}

	a := Audience{Readers: []string{"alice", "bob"}}
	b := Audience{Readers: []string{"carol", "dave"}}
	if got := CommonAudience([]Audience{a, b}); !reflect.DeepEqual(got, Audience{}) || got.Valid() {
		t.Fatalf("disjoint sources: got %#v, want zero audience", got)
	}
}

func TestCommonAudiencePrivateSentinelAndDerivedDerivation(t *testing.T) {
	const sentinel = "私信哨兵-7f3a"
	sources := []Audience{
		{Public: true},
		{Readers: []string{"bob", sentinel, "alice"}},
		{Readers: []string{"carol", "alice", sentinel, "bob"}},
	}
	first := CommonAudience(sources)
	wantFirst := []string{"alice", "bob", sentinel}
	if first.Public || !reflect.DeepEqual(first.Readers, wantFirst) || !first.Valid() {
		t.Fatalf("first derivation: got %#v, want readers %v", first, wantFirst)
	}
	if !first.VisibleTo([]string{"alice", sentinel}) {
		t.Fatal("authorized view including sentinel reader must see private audience")
	}
	if first.VisibleTo([]string{"alice", "stranger"}) || first.VisibleTo(nil) {
		t.Fatal("unknown presence must not see private audience")
	}

	second := CommonAudience([]Audience{first, {Readers: []string{"bob", "alice"}}})
	if second.Public || !reflect.DeepEqual(second.Readers, []string{"alice", "bob"}) {
		t.Fatalf("second derivation must drop sentinel: got %#v", second)
	}
	if second.VisibleTo([]string{sentinel}) {
		t.Fatal("dropped sentinel reader must not see derived audience")
	}

	third := CommonAudience([]Audience{second, first})
	if !reflect.DeepEqual(third, second) {
		t.Fatalf("re-derived audience changed: got %#v want %#v", third, second)
	}
}

func TestCommonAudienceSortsWithoutAliasing(t *testing.T) {
	input := []string{"zoe", "amy", "amy-sentinel"}
	original := append([]string(nil), input...)
	source := Audience{Readers: input}
	got := CommonAudience([]Audience{source})
	if !reflect.DeepEqual(got.Readers, []string{"amy", "amy-sentinel", "zoe"}) {
		t.Fatalf("output not sorted: %#v", got.Readers)
	}
	if !reflect.DeepEqual(input, original) {
		t.Fatalf("input readers mutated: %#v", input)
	}
	got.Readers[0] = "mallory"
	if !reflect.DeepEqual(input, original) {
		t.Fatalf("output aliases input storage: %#v", input)
	}
	again := CommonAudience([]Audience{source})
	if !reflect.DeepEqual(again.Readers, []string{"amy", "amy-sentinel", "zoe"}) {
		t.Fatalf("second call affected by output mutation: %#v", again.Readers)
	}

	derived := CommonAudience([]Audience{source, {Readers: []string{"zoe", "amy"}}})
	derived.Readers[0] = "mallory"
	if !reflect.DeepEqual(source.Readers, original) {
		t.Fatalf("derived output aliases source: %#v", source.Readers)
	}
	if !reflect.DeepEqual(CommonAudience([]Audience{source}).Readers, []string{"amy", "amy-sentinel", "zoe"}) {
		t.Fatal("source changed through derived output mutation")
	}
}
