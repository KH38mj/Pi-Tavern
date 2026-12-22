package macros

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func matrixIntPtr(v int) *int { return &v }

func TestMacrosCompatMatrixStagesVariablesAndNegativeControls(t *testing.T) {
	env := &Env{
		UserName: "千叶",
		CharName: "小狐",
		ChatID:   "cafe-matrix",
		Vars: map[string]any{
			"nested": "{{char}}的咖啡",
			"mood":   "平静",
		},
		Outlets: map[string]string{"HUD": "余额充足"},
		RNG:     rand.New(rand.NewSource(7)),
	}

	in := "{{// {{setvar::leak::1}} {{roll:1d100}} }}开场 <USER> 在 {{outlet::HUD}} 点单：" +
		"{{setvar::mood::开心}}{{getvar::mood}}，{{char}}推荐 {{getvar::nested}}，" +
		"骰子 {{roll:1d1+4}}，{{reverse:咖啡}}，{{banned \"秘密\"}}{{noop}}"
	out := SubstituteParams(in, env)

	for _, want := range []string{
		"开场 千叶 在 余额充足 点单：",
		"开心，小狐推荐 小狐的咖啡",
		"骰子 5",
		"啡咖",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("macro output missing %q; got %q", want, out)
		}
	}
	if strings.Contains(out, "{{") || strings.Contains(out, "秘密") {
		t.Fatalf("unexpanded/comment macro leaked: %q", out)
	}
	if _, leaked := env.Vars["leak"]; leaked {
		t.Fatalf("comment-embedded setvar must not execute: %v", env.Vars)
	}
	// Nested getvar is expanded on the bounded subsequent pass.
	if got := env.Vars["mood"]; got != "开心" {
		t.Fatalf("setvar ordering wrong: mood=%v", got)
	}

	// {{newline}} + {{trim}} stage and unknown macro preservation.
	if got := SubstituteParams("A{{newline}}B{{trim}}\nC", env); got != "A\nBC" {
		t.Fatalf("newline/trim stage = %q", got)
	}
	if got := SubstituteParams("{{no_such_macro}}", env); got != "{{no_such_macro}}" {
		t.Fatalf("unknown macro must remain untouched, got %q", got)
	}
	// Deterministic roll: same seed yields identical result across calls; 1d1 is fixed.
	if a, b := SubstituteParams("{{roll:1d1+2}}", env), SubstituteParams("{{roll:1d1+2}}", env); a != "3" || b != "3" {
		t.Fatalf("1d1 roll nondeterministic: %q %q", a, b)
	}
}

func TestRegexCompatMatrixPlacementDepthFlagsAndChains(t *testing.T) {
	env := &Env{UserName: "A.B", CharName: "司书"}

	mkRules := func() []card.RegexRule {
		return []card.RegexRule{
			{ScriptName: "ai输出屏蔽词", FindRegex: "/\\bsecret\\b/g", ReplaceString: "[masked]",
				Placement: []int{PlacementAIOutput}, PromptOnly: true, MinDepth: matrixIntPtr(1), MaxDepth: matrixIntPtr(1)},
			{ScriptName: "仅Markdown世界规则", FindRegex: "foo", ReplaceString: "bar",
				Placement: []int{PlacementAIOutput}, MarkdownOnly: true},
			{ScriptName: "旧卡空placement", FindRegex: "x", ReplaceString: "y"},
			{ScriptName: "世界书专用", FindRegex: "豆", ReplaceString: "咖啡豆",
				Placement: []int{PlacementWorldInfo}, PromptOnly: true},
			{ScriptName: "编辑默认不跑", FindRegex: "edit", ReplaceString: "E",
				Placement: []int{PlacementAIOutput}},
			{ScriptName: "编辑显式开启", FindRegex: "edit", ReplaceString: "E",
				Placement: []int{PlacementAIOutput}, RunOnEdit: true},
			{ScriptName: "禁用规则", FindRegex: "disabled", ReplaceString: "D",
				Placement: []int{PlacementAIOutput}, Disabled: true},
		}
	}
	rules := mkRules()

	// AI_OUTPUT prompt at depth 1 applies the depth-scoped prompt rule.
	if got := GetRegexedString("a secret note", rules, PlacementAIOutput, RegexParams{IsPrompt: true, Depth: matrixIntPtr(1), Env: env}); got != "a [masked] note" {
		t.Fatalf("depth=1 prompt rule = %q", got)
	}
	// Negative controls: depth 0 and depth 2 are outside MinDepth/MaxDepth.
	if got := GetRegexedString("a secret note", rules, PlacementAIOutput, RegexParams{IsPrompt: true, Depth: matrixIntPtr(0), Env: env}); got != "a secret note" {
		t.Fatalf("depth=0 must not apply depth rule, got %q", got)
	}
	if got := GetRegexedString("a secret note", rules, PlacementAIOutput, RegexParams{IsPrompt: true, Depth: matrixIntPtr(2), Env: env}); got != "a secret note" {
		t.Fatalf("depth=2 must not apply depth rule, got %q", got)
	}

	// MarkdownOnly rule must not fire in prompt mode, and does fire in markdown mode.
	if got := GetRegexedString("foo", rules, PlacementAIOutput, RegexParams{IsPrompt: true, Env: env}); got != "foo" {
		t.Fatalf("MarkdownOnly rule leaked into prompt: %q", got)
	}
	if got := GetRegexedString("foo", rules, PlacementAIOutput, RegexParams{IsMarkdown: true, Env: env}); got != "bar" {
		t.Fatalf("MarkdownOnly rule missing in markdown: %q", got)
	}

	// Legacy empty placement with promptOnly=false/markdownOnly=false only matches when
	// neither IsPrompt nor IsMarkdown is set (observed current engine behavior; see PROMPT_MATRIX.md).
	if got := GetRegexedString("x", rules, PlacementUserInput, RegexParams{IsPrompt: true, Env: env}); got != "x" {
		t.Fatalf("legacy placement in prompt mode should not fire, got %q", got)
	}
	if got := GetRegexedString("x", rules, PlacementUserInput, RegexParams{Env: env}); got != "y" {
		t.Fatalf("legacy placement user input = %q", got)
	}
	if got := GetRegexedString("x", rules, PlacementAIOutput, RegexParams{Env: env}); got != "y" {
		t.Fatalf("legacy placement ai output = %q", got)
	}
	if got := GetRegexedString("x", rules, PlacementWorldInfo, RegexParams{Env: env}); got != "x" {
		t.Fatalf("legacy placement must not fire on world info: %q", got)
	}

	// WORLD_INFO placement does not leak into AI_OUTPUT.
	if got := GetRegexedString("豆", rules, PlacementWorldInfo, RegexParams{IsPrompt: true, Env: env}); got != "咖啡豆" {
		t.Fatalf("world info placement = %q", got)
	}
	if got := GetRegexedString("豆", rules, PlacementAIOutput, RegexParams{IsPrompt: true, Env: env}); got != "豆" {
		t.Fatalf("WORLD_INFO rule leaked into AI_OUTPUT: %q", got)
	}

	// Edit pass skips RunOnEdit=false but runs RunOnEdit=true.
	if got := GetRegexedString("edit", rules, PlacementAIOutput, RegexParams{IsEdit: true, Env: env}); got != "E" {
		t.Fatalf("RunOnEdit=false/true negative control failed: %q", got)
	}
	// Disabled rule never fires.
	if got := GetRegexedString("disabled", rules, PlacementAIOutput, RegexParams{Env: env}); got != "disabled" {
		t.Fatalf("disabled rule fired: %q", got)
	}

	// Rule chain order is significant: a→b→c vs a→c.
	c1 := card.RegexRule{FindRegex: "a", ReplaceString: "b", Placement: []int{PlacementAIOutput}}
	c2 := card.RegexRule{FindRegex: "b", ReplaceString: "c", Placement: []int{PlacementAIOutput}}
	if got := GetRegexedString("a", []card.RegexRule{c1, c2}, PlacementAIOutput, RegexParams{Env: env}); got != "c" {
		t.Fatalf("chain c1,c2 = %q", got)
	}
	if got := GetRegexedString("a", []card.RegexRule{c2, c1}, PlacementAIOutput, RegexParams{Env: env}); got != "b" {
		t.Fatalf("chain c2,c1 = %q", got)
	}

	// substitute_find_regex RAW vs ESCAPED: username "A.B" matches "AxB" only in RAW mode.
	rawRule := card.RegexRule{FindRegex: "{{user}}", ReplaceString: "RAW", Placement: []int{PlacementAIOutput}, SubstituteRegex: SubstituteRegexRaw}
	escRule := card.RegexRule{FindRegex: "{{user}}", ReplaceString: "ESC", Placement: []int{PlacementAIOutput}, SubstituteRegex: SubstituteRegexEscaped}
	if got := GetRegexedString("AxB A.B", []card.RegexRule{rawRule}, PlacementAIOutput, RegexParams{Env: env}); got != "RAW RAW" {
		t.Fatalf("RAW macro regex = %q", got)
	}
	if got := GetRegexedString("AxB A.B", []card.RegexRule{escRule}, PlacementAIOutput, RegexParams{Env: env}); got != "AxB ESC" {
		t.Fatalf("ESCAPED macro regex = %q", got)
	}
}
