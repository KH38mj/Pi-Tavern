package macros

import (
	"github.com/pi-tavern/pi-tavern/internal/card"
	"testing"
)

func TestRulePipelinePhaseUnionAndLiteralExpansion(t *testing.T) {
	rule := card.RegexRule{FindRegex: "{{user}}", SubstituteRegex: SubstituteRegexRaw, ReplaceString: "X", MarkdownOnly: true, PromptOnly: true}
	opts := RegexParams{Env: &Env{UserName: "/a/i"}}
	if got := RunRegexScript(rule, "AA", opts.Env); got != "XA" {
		t.Fatalf("expanded literal = %q", got)
	}
	for flags, want := range []string{"AA", "XA", "XA", "XA"} {
		opts.IsMarkdown = flags&1 != 0
		opts.IsPrompt = flags&2 != 0
		if got := GetRegexedString("AA", []card.RegexRule{rule}, PlacementUserInput, opts); got != want {
			t.Errorf("stage %d got %q, want %q", flags, got, want)
		}
	}
	d, min, max := -1, -2, -1
	rule.MinDepth, rule.MaxDepth, opts.Depth = &min, &max, &d
	if got := GetRegexedString("AA", []card.RegexRule{rule}, PlacementAIOutput, opts); got != "XA" {
		t.Errorf("ignored bounds: %q", got)
	}
	rule.MinDepth, opts.Depth = &d, &min
	if got := GetRegexedString("AA", []card.RegexRule{rule}, PlacementAIOutput, opts); got != "AA" {
		t.Errorf("active min: %q", got)
	}
}
