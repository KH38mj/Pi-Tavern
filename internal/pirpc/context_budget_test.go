package pirpc

import "testing"

func TestBudgetDiagnostic(t *testing.T) {
	for input, want := range map[string]bool{
		`400: {"code":"context_length_exceeded"}`:    true,
		`422: {"type":"context_length_exceeded"}`:    true,
		`429: {"type":"context_length_exceeded"}`:    false,
		`400: {"message":"context_length_exceeded"}`: false,
		`400: context_length_exceeded`:               false,
		`Request aborted`:                            false,
	} {
		if piContextOverflow(input) != want {
			t.Fatal(input)
		}
	}
}
