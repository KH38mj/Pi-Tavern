package world

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func private(ids ...string) Audience { return Audience{Readers: ids} }

func TestSourceScopesDiamondAndMixedCharacters(t *testing.T) {
	// 原文 a 公开，章节 b 仅 alice/bob 可见，章节 c 仅 bob/carol 可见；
	// 提要 d 依赖 b 与 c（菱形两条路径），工具输出 e 依赖 a 与 d。
	// 私密哨兵只存在于 d、e 的私有交集内。
	sources := []Source{
		{ID: "a", Scope: Audience{Public: true}},
		{ID: "b", Scope: private("alice", "bob")},
		{ID: "c", Scope: private("bob", "carol")},
		{ID: "d", Scope: private("alice", "bob", "carol", "dave"), Parents: []string{"b", "c"}},
		{ID: "e", Scope: Audience{Public: true}, Parents: []string{"a", "d"}},
	}
	got, err := SourceScopes(sources)
	if err != nil {
		t.Fatalf("SourceScopes: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("len=%d want 5", len(got))
	}
	if !reflect.DeepEqual(got["a"], Audience{Public: true}) {
		t.Fatalf("a=%+v", got["a"])
	}
	if want := private("alice", "bob"); !reflect.DeepEqual(got["b"], want) {
		t.Fatalf("b=%+v want %+v", got["b"], want)
	}
	if want := private("bob", "carol"); !reflect.DeepEqual(got["c"], want) {
		t.Fatalf("c=%+v want %+v", got["c"], want)
	}
	if want := private("bob"); !reflect.DeepEqual(got["d"], want) {
		t.Fatalf("d=%+v want %+v", got["d"], want)
	}
	if want := private("bob"); !reflect.DeepEqual(got["e"], want) {
		t.Fatalf("e=%+v want %+v", got["e"], want)
	}
	if !got["e"].VisibleTo([]string{"bob"}) {
		t.Fatal("bob should see e")
	}
	if got["e"].VisibleTo([]string{"alice"}) || got["e"].VisibleTo([]string{"carol"}) || got["e"].VisibleTo([]string{"dave"}) {
		t.Fatal("only shared reader may see diamond descendant")
	}
	if got["e"].VisibleTo(nil) || got["e"].VisibleTo([]string{}) {
		t.Fatal("unknown presence must not see private descendant")
	}
	if got["e"].VisibleTo([]string{"bob", "eve"}) || got["e"].VisibleTo([]string{""}) {
		t.Fatal("unknown or malformed presence must stay hidden")
	}
}

func TestSourceScopesOutOfOrderDeepChain(t *testing.T) {
	// 乱序提供：原文→章节→二级提要→工具输出，后出现的才是上游。
	sources := []Source{
		{ID: "tool-output", Scope: private("alice", "bob", "carol"), Parents: []string{"summary"}},
		{ID: "summary", Scope: Audience{Public: true}, Parents: []string{"chapter"}},
		{ID: "chapter", Scope: private("alice", "bob"), Parents: []string{"raw"}},
		{ID: "raw", Scope: private("alice", "bob", "carol", "dave")},
	}
	got, err := SourceScopes(sources)
	if err != nil {
		t.Fatalf("SourceScopes: %v", err)
	}
	if want := private("alice", "bob", "carol", "dave"); !reflect.DeepEqual(got["raw"], want) {
		t.Fatalf("raw=%+v want %+v", got["raw"], want)
	}
	want := private("alice", "bob")
	for _, id := range []string{"chapter", "summary", "tool-output"} {
		if !reflect.DeepEqual(got[id], want) {
			t.Fatalf("%s=%+v want %+v", id, got[id], want)
		}
	}
	if got["tool-output"].VisibleTo([]string{"carol"}) {
		t.Fatal("descendant must not gain carol")
	}
	if !got["tool-output"].VisibleTo([]string{"alice", "bob"}) {
		t.Fatal("alice and bob both inside intersection")
	}
}

func TestSourceScopesInvalidOrMissingScopeCannotWiden(t *testing.T) {
	sources := []Source{
		{ID: "public-root", Scope: Audience{Public: true}},
		{ID: "missing"},
		{ID: "invalid-readers", Scope: Audience{Readers: []string{" alice"}}},
		{ID: "invalid-public-with-readers", Scope: Audience{Public: true, Readers: []string{"alice"}}},
		{ID: "child-of-missing", Scope: Audience{Public: true}, Parents: []string{"missing"}},
		{ID: "child-of-invalid", Scope: Audience{Public: true}, Parents: []string{"invalid-readers"}},
		{ID: "grandchild", Scope: private("alice"), Parents: []string{"child-of-missing", "child-of-invalid"}},
		{ID: "unrelated", Scope: private("alice"), Parents: []string{"public-root"}},
	}
	got, err := SourceScopes(sources)
	if err != nil {
		t.Fatalf("SourceScopes: %v", err)
	}
	want := map[string]Audience{
		"public-root":                 {Public: true},
		"missing":                     {},
		"invalid-readers":             {},
		"invalid-public-with-readers": {},
		"child-of-missing":            {},
		"child-of-invalid":            {},
		"grandchild":                  {},
		"unrelated":                   private("alice"),
	}
	for id, w := range want {
		if !reflect.DeepEqual(got[id], w) {
			t.Fatalf("%s=%+v want %+v", id, got[id], w)
		}
	}
	for _, id := range []string{"missing", "invalid-readers", "invalid-public-with-readers", "child-of-missing", "child-of-invalid", "grandchild"} {
		if got[id].VisibleTo(nil) || got[id].VisibleTo([]string{"alice"}) || got[id].VisibleTo([]string{"bob"}) {
			t.Fatalf("%s leaked visibility", id)
		}
	}
}

func TestSourceScopesRejectsBadGraphWithoutEchoingInput(t *testing.T) {
	secret := "private-sentinel-9f3a"
	cases := []struct {
		name string
		in   []Source
	}{
		{"empty-id", []Source{{ID: "", Scope: Audience{Public: true}}}},
		{"duplicate-id", []Source{
			{ID: secret, Scope: Audience{Public: true}},
			{ID: secret, Scope: private("alice")},
		}},
		{"missing-parent", []Source{
			{ID: secret, Scope: Audience{Public: true}, Parents: []string{secret + "-gone"}},
		}},
		{"empty-parent", []Source{
			{ID: secret, Scope: Audience{Public: true}, Parents: []string{""}},
		}},
		{"duplicate-parent", []Source{
			{ID: "root", Scope: private("alice")},
			{ID: secret, Scope: Audience{Public: true}, Parents: []string{"root", "root"}},
		}},
		{"self-cycle", []Source{
			{ID: secret, Scope: Audience{Public: true}, Parents: []string{secret}},
		}},
		{"multi-cycle", []Source{
			{ID: "ok", Scope: Audience{Public: true}},
			{ID: secret, Scope: Audience{Public: true}, Parents: []string{"b"}},
			{ID: "b", Scope: Audience{Public: true}, Parents: []string{secret}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SourceScopes(tc.in)
			if err == nil {
				t.Fatalf("want error, got %+v", got)
			}
			if got != nil {
				t.Fatalf("rejected graph must return nil map, got %+v", got)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "private") {
				t.Fatalf("error echoes input: %v", err)
			}
		})
	}
}

func TestSourceScopesDoesNotAliasOrMutateInput(t *testing.T) {
	sources := []Source{
		{ID: "root", Scope: private("bob", "alice")},
		{ID: "leaf", Scope: private("alice", "bob", "carol"), Parents: []string{"root"}},
	}
	snapshot := []Source{
		{ID: "root", Scope: private("bob", "alice")},
		{ID: "leaf", Scope: private("alice", "bob", "carol"), Parents: []string{"root"}},
	}
	got, err := SourceScopes(sources)
	if err != nil {
		t.Fatalf("SourceScopes: %v", err)
	}
	if !reflect.DeepEqual(sources, snapshot) {
		t.Fatalf("input mutated: %+v", sources)
	}
	got["root"].Readers[0] = "mallory"
	if !reflect.DeepEqual(sources, snapshot) {
		t.Fatalf("output aliases input: %+v", sources)
	}
	if got["leaf"].VisibleTo([]string{"mallory"}) {
		t.Fatal("result audiences should not share reader slices")
	}

	empty, err := SourceScopes(nil)
	if err != nil {
		t.Fatalf("nil input: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("nil input should yield empty non-nil map, got %#v", empty)
	}
}

func TestSourceScopesCycleErrorIsDistinct(t *testing.T) {
	_, err := SourceScopes([]Source{
		{ID: "a", Scope: Audience{Public: true}, Parents: []string{"b"}},
		{ID: "b", Scope: Audience{Public: true}, Parents: []string{"a"}},
	})
	if !errors.Is(err, ErrSourceCycle) {
		t.Fatalf("err=%v want ErrSourceCycle", err)
	}
}
