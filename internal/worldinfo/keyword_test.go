package worldinfo

import "testing"

func TestKeywordModesAndBoundaries(t *testing.T) {
	for _, c := range []struct {
		text, key              string
		sensitive, whole, want bool
	}{
		{"xfoo_ _foo", "foo", false, true, false},
		{"xa.a.a", "a.a", true, true, true},
		{"仓FOO库", "foo", false, true, true},
		{"仓FOO库", "foo", true, true, false},
		{"猫咪", "猫", true, true, true},
		{"sea foggy", "sea fog", true, true, true},
		{"AB.foo", `/a.*\Q.foo/ii`, true, true, true},
		{"A/B", "/a/b/i", true, true, true},
		{"xapple", "/(?<=x)app/g", true, true, true},
		{"apple", "/(?<=x)app/g", false, false, false},
		{"[", "/[/", false, false, false},
	} {
		if got := MatchSingleKey(c.text, c.key, c.sensitive, c.whole); got != c.want {
			t.Errorf("%q / %q (sensitive=%t whole=%t): got %v", c.text, c.key, c.sensitive, c.whole, got)
		}
	}
}
