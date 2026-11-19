package gateway

import (
	"strings"
	"testing"
)

func TestPrefixFreeAndSingleRuneStreamingRoundtrip(t *testing.T) {
	if !VerifyPrefixFree() {
		t.Fatal("zhuyinPairs violated prefix-free Huffman invariant")
	}

	var words []string
	for _, p := range zhuyinPairs {
		words = append(words, p.Plain)
	}
	sample := "11\u5c81 / \u4e5d\u5c81 / \u5341\u4e00\u5468\u5c81 | " + strings.Join(words, " | ") + " | `keep code 11\u5c81 untouched`"
	encoded := EncodeNaturalText(sample)
	if !strings.Contains(encoded, "`keep code 11\u5c81 untouched`") {
		t.Fatalf("inline code span was mutated: %s", encoded)
	}

	dec := NewStreamDecoder()
	var got strings.Builder
	for _, r := range encoded {
		got.WriteString(dec.Push(string(r)))
	}
	got.WriteString(dec.Flush())

	if got.String() != sample {
		t.Fatalf("1-rune streaming roundtrip mismatch:\n got: %s\nwant: %s", got.String(), sample)
	}
}
