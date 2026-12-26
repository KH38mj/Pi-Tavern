package worldinfo

import (
	"fmt"
	"sync"
	"testing"
)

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

func TestKeywordCachesJSRegExpLastIndexAndConcurrency(t *testing.T) {
	// 1. Cached Go regex hits remain accurate across repeated calls.
	for i := 0; i < 10; i++ {
		if !MatchSingleKey("Approaching Sector_42", `/sector_\d+/i`, true, false) {
			t.Fatalf("iteration %d: expected cached Go regex match", i)
		}
		if MatchSingleKey("Approaching Harbor", `/sector_\d+/i`, true, false) {
			t.Fatalf("iteration %d: unexpected cached Go regex match", i)
		}
	}

	// 2. Repeated JS fallback regexes with /g and /y must reset lastIndex to 0 every time.
	for i := 0; i < 10; i++ {
		if !MatchSingleKey("xapple", "/(?<=x)app/g", false, false) {
			t.Fatalf("iteration %d: expected repeated JS /g lookbehind match (lastIndex must reset)", i)
		}
		if MatchSingleKey("apple", "/(?<=x)app/g", false, false) {
			t.Fatalf("iteration %d: unexpected JS /g lookbehind match", i)
		}
		if !MatchSingleKey("xapple", "/x(?=apple)/y", false, false) {
			t.Fatalf("iteration %d: expected repeated JS /y lookahead match", i)
		}
	}

	// 3. Invalid regexes fail cleanly across repeated calls without poisoning pooled VMs.
	for i := 0; i < 5; i++ {
		if MatchSingleKey("[unclosed", "/[/", false, false) {
			t.Fatalf("iteration %d: invalid regex must not match", i)
		}
		if MatchSingleKey("abc", "/(unclosed/", false, false) {
			t.Fatalf("iteration %d: invalid regex must not match", i)
		}
	}
	if !MatchSingleKey("xapple", "/(?<=x)app/g", false, false) {
		t.Fatal("pooled JS regex runner must still work after invalid regexes")
	}

	// 4. Cached haystack preserves raw text for regex and case-sensitive plain keys while lazily lowercasing for insensitive keys.
	hs := &cachedHaystack{raw: "SilverWing Starship"}
	if !matchSingleKeyCached(hs, `/SilverWing/`, false, false) {
		t.Fatal("regex key must match raw mixed-case text")
	}
	if hs.hasLower {
		t.Fatal("regex key must not trigger lazy lowercasing")
	}
	if !matchSingleKeyCached(hs, "SilverWing", true, true) {
		t.Fatal("case-sensitive plain key must match exact case")
	}
	if matchSingleKeyCached(hs, "silverwing", true, true) {
		t.Fatal("case-sensitive plain key must reject wrong case")
	}
	if hs.hasLower {
		t.Fatal("case-sensitive plain key must not trigger lazy lowercasing")
	}
	if !matchSingleKeyCached(hs, "silverwing", false, true) {
		t.Fatal("case-insensitive plain key must match lazily lowercased text")
	}
	if !hs.hasLower {
		t.Fatal("case-insensitive plain key should populate lazy lowercase cache")
	}

	// 5. Concurrent Go + JS regex matching is race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			goKey := fmt.Sprintf("/unit_%d_\\d+/i", id)
			jsKey := fmt.Sprintf("/(?<=dock_)%d/g", id)
			for i := 0; i < 20; i++ {
				if !MatchSingleKey(fmt.Sprintf("UNIT_%d_99", id), goKey, false, false) {
					t.Errorf("goroutine %d: expected Go regex match", id)
					return
				}
				if !MatchSingleKey(fmt.Sprintf("dock_%d", id), jsKey, false, false) {
					t.Errorf("goroutine %d: expected JS regex match", id)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
