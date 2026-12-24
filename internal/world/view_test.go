package world

import (
	"strings"
	"testing"
)

func TestViewIDFormatAndDeterminism(t *testing.T) {
	id1, err := ViewID("局/一", "head-1", "cand-1", 1, 0, nil)
	if err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	id2, err := ViewID("局/一", "head-1", "cand-1", 1, 0, nil)
	if err != nil || id1 != id2 {
		t.Fatalf("determinism failed: %q %q %v", id1, id2, err)
	}
	if !strings.HasPrefix(id1, ViewPolicyVersion+":") || ViewPolicyVersion != "world-v1" {
		t.Fatalf("bad prefix or policy: %q %q", id1, ViewPolicyVersion)
	}
	hexPart := strings.TrimPrefix(id1, ViewPolicyVersion+":")
	if len(hexPart) != 64 {
		t.Fatalf("want 64 hex chars, got %d", len(hexPart))
	}
	for _, r := range hexPart {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			t.Fatalf("non lowercase hex char %q in %q", r, id1)
		}
	}
}

func TestViewIDDimensionsChangeOutput(t *testing.T) {
	base, err := ViewID("s", "h", "c", 1, 0, []string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		call func() (string, error)
	}{
		{"session", func() (string, error) { return ViewID("s2", "h", "c", 1, 0, []string{"alice"}) }},
		{"head", func() (string, error) { return ViewID("s", "h2", "c", 1, 0, []string{"alice"}) }},
		{"candidate", func() (string, error) { return ViewID("s", "h", "c2", 1, 0, []string{"alice"}) }},
		{"epoch", func() (string, error) { return ViewID("s", "h", "c", 2, 0, []string{"alice"}) }},
		{"revision", func() (string, error) { return ViewID("s", "h", "c", 1, 1, []string{"alice"}) }},
		{"present-member", func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{"bob"}) }},
		{"present-unknown", func() (string, error) { return ViewID("s", "h", "c", 1, 0, nil) }},
		{"present-size", func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{"alice", "bob"}) }},
	}
	for _, tc := range cases {
		got, err := tc.call()
		if err != nil {
			t.Fatalf("%s rejected: %v", tc.name, err)
		}
		if got == base {
			t.Fatalf("%s change did not change view id", tc.name)
		}
	}
}

func TestViewIDPresentOrderAndUnknown(t *testing.T) {
	a, err := ViewID("s", "h", "c", 1, 0, []string{"bob", "alice"})
	if err != nil {
		t.Fatal(err)
	}
	unsorted := []string{"bob", "alice"}
	b, err := ViewID("s", "h", "c", 1, 0, unsorted)
	if err != nil {
		t.Fatal(err)
	}
	if a != b || unsorted[0] != "bob" || unsorted[1] != "alice" {
		t.Fatalf("present must be sorted on a copy: %q %q %v", a, b, unsorted)
	}
	nilID, err := ViewID("s", "h", "c", 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyID, err := ViewID("s", "h", "c", 1, 0, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if nilID != emptyID {
		t.Fatalf("nil and empty present must mean the same unknown presence")
	}
	if nilID == a {
		t.Fatalf("unknown present must differ from a known set")
	}
}

func TestViewIDUnambiguousSerialization(t *testing.T) {
	pairs := [][2][5]string{
		{{"a", "bc", "c", "1", "0"}, {"ab", "c", "c", "1", "0"}},
		{{"a/b", "c", "d", "1", "0"}, {"a", "b/c", "d", "1", "0"}},
		{{"s", "ha", "b", "1", "0"}, {"s", "h", "ab", "1", "0"}},
	}
	for _, p := range pairs {
		a, err := ViewID(p[0][0], p[0][1], p[0][2], 1, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ViewID(p[1][0], p[1][1], p[1][2], 1, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if a == b {
			t.Fatalf("concatenation ambiguity between %v and %v", p[0], p[1])
		}
	}
	x, err := ViewID("s", "h", "c", 1, 0, []string{"ab", "c"})
	if err != nil {
		t.Fatal(err)
	}
	y, err := ViewID("s", "h", "c", 1, 0, []string{"a", "bc"})
	if err != nil {
		t.Fatal(err)
	}
	if x == y {
		t.Fatal("present concatenation ambiguity")
	}
	u1, _ := ViewID("s/h", "c", "d", 1, 0, []string{"x"})
	u2, _ := ViewID("s", "h/c", "d", 1, 0, []string{"x"})
	if u1 == u2 {
		t.Fatal("session/head slash concatenation ambiguity")
	}
}

func TestViewIDRejectsInvalidInputsWithoutEcho(t *testing.T) {
	type call func() (string, error)
	bad := map[string]call{
		"empty-session":    func() (string, error) { return ViewID("", "h", "c", 1, 0, nil) },
		"bad-utf8-session": func() (string, error) { return ViewID("se\xff", "h", "c", 1, 0, nil) },
		"ctrl-session":     func() (string, error) { return ViewID("se\x00cret", "h", "c", 1, 0, nil) },
		"newline-session":  func() (string, error) { return ViewID("se\ncret", "h", "c", 1, 0, nil) },
		"empty-head":       func() (string, error) { return ViewID("s", "", "c", 1, 0, nil) },
		"empty-candidate":  func() (string, error) { return ViewID("s", "h", "", 1, 0, nil) },
		"space-candidate":  func() (string, error) { return ViewID("s", "h", " c ", 1, 0, nil) },
		"ctrl-candidate":   func() (string, error) { return ViewID("s", "h", "c\x00d", 1, 0, nil) },
		"long-candidate":   func() (string, error) { return ViewID("s", "h", strings.Repeat("x", 257), 1, 0, nil) },
		"bad-utf8-cand":    func() (string, error) { return ViewID("s", "h", "c\xff", 1, 0, nil) },
		"zero-epoch":       func() (string, error) { return ViewID("s", "h", "c", 0, 0, nil) },
		"negative-epoch":   func() (string, error) { return ViewID("s", "h", "c", -1, 0, nil) },
		"negative-rev":     func() (string, error) { return ViewID("s", "h", "c", 1, -1, nil) },
		"dup-present":      func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{"alice", "alice"}) },
		"bad-present":      func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{" alice"}) },
		"empty-present":    func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{""}) },
		"ctrl-present":     func() (string, error) { return ViewID("s", "h", "c", 1, 0, []string{"a\tb"}) },
		"too-many-present": func() (string, error) {
			p := make([]string, 65)
			for i := range p {
				p[i] = "r" + strings.Repeat("x", i%8) + string(rune('a'+i%26)) + string(rune('A'+i/26))
			}
			return ViewID("s", "h", "c", 1, 0, p)
		},
	}
	for name, fn := range bad {
		if id, err := fn(); err == nil {
			t.Fatalf("%s: expected error, got %q", name, id)
		}
	}
	// Error text must not echo secret sentinel values from invalid inputs.
	_, err := ViewID("SENTINEL-SESSION\x00", "SENTINEL-HEAD", "SENTINEL-CAND", 1, 0, nil)
	if err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("error leaked sentinel: %v", err)
	}
	_, err = ViewID("SENTINEL-SESSION", "SENTINEL-HEAD", "SENTINEL-CAND", 1, 0, []string{" SENTINEL-READER"})
	if err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("error leaked sentinel: %v", err)
	}
}

func TestViewIDValidEdgesAndNoValueEcho(t *testing.T) {
	if _, err := ViewID("局/一", "head/中文", "候选", 1, 0, []string{"读者", "读者/二"}); err != nil {
		t.Fatalf("Chinese and slash inputs rejected: %v", err)
	}
	if _, err := ViewID("s", "h", strings.Repeat("x", 256), 1, 0, nil); err != nil {
		t.Fatalf("256-byte candidate must be valid: %v", err)
	}
	if _, err := ViewID("s", "h", "c", 1, 0, []string{"r"}); err != nil {
		t.Fatalf("revision 0 and one reader must be valid: %v", err)
	}
	p64 := make([]string, 64)
	for i := range p64 {
		p64[i] = "reader-" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + string(rune('A'+i/26))
	}
	if _, err := ViewID("s", "h", "c", 1, 0, p64); err != nil {
		t.Fatalf("64 unique readers must be valid: %v", err)
	}
	secret := "TOPSECRET-局/一"
	valid, err := ViewID(secret, secret+"-h", secret+"-c", 7, 3, []string{secret + "-r"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(valid, secret) || strings.Contains(valid, "TOPSECRET") {
		t.Fatalf("view id echoed raw input: %q", valid)
	}
}
