package macros

import (
	"math/rand"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestSubstituteParamsAndVariables(t *testing.T) {
	env := &Env{
		UserName:        "千叶",
		CharName:        "爱莉希雅",
		ChatID:          "sess_001",
		LastUserMessage: "向北星港前进",
		Vars: map[string]any{
			"stat_data": map[string]any{
				"主角": map[string]any{
					"信用点": 1000,
				},
			},
		},
		RNG: rand.New(rand.NewSource(42)),
	}

	in := "你好 <USER> 与 {{char}}！检定={{roll:1d20+5}}{{setvar::mood::开心}}{{addvar::score::10}} 心情={{getvar::mood}} 分数={{getvar::score}} 星币={{get_message_variable::stat_data.主角.信用点}} 固定签={{pick::上上签::中平签::下下签}}{{//隐藏注释}}"
	out1 := SubstituteParams(in, env)
	if !env.VarsChanged {
		t.Fatalf("expected VarsChanged=true")
	}
	if out1 == "" || len(out1) < 20 {
		t.Fatalf("unexpected macro output: %q", out1)
	}
	// Verify {{pick}} determinism on identical chatId + content + offset
	pickA := SubstituteParams("命运：{{pick::红::蓝::金}}", env)
	pickB := SubstituteParams("命运：{{pick::红::蓝::金}}", env)
	if pickA != pickB {
		t.Fatalf("expected deterministic {{pick}}, got %q vs %q", pickA, pickB)
	}
}

func TestGetRegexedStringWithNamedGroupsTrimAndLookahead(t *testing.T) {
	env := &Env{UserName: "千叶", CharName: "司书"}
	rules := []card.RegexRule{
		{
			ScriptName:    "Named group + trimStrings",
			FindRegex:     `/\[状态:(?<val>[^\]]+)\]/g`,
			ReplaceString: `<span data-user="{{user}}">$<val></span>`,
			TrimStrings:   []string{"冗余"},
			Placement:     []int{PlacementAIOutput},
			MarkdownOnly:  true,
		},
		{
			ScriptName:    "JS lookahead fallback",
			FindRegex:     `/秘密(?=口令)/g`,
			ReplaceString: `{{match}}★`,
			Placement:     []int{PlacementAIOutput},
			MarkdownOnly:  true,
		},
	}

	got := GetRegexedString("测试 [状态:满血冗余] 与 秘密口令", rules, PlacementAIOutput, RegexParams{
		IsMarkdown: true,
		Env:        env,
	})
	want := `测试 <span data-user="千叶">满血</span> 与 秘密★口令`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMacroCommentsBeforeSideEffectsAndJSRegexParity(t *testing.T) {
	env := &Env{
		UserName:     "千叶",
		CharName:     "艾琳娜",
		ModelName:    "gemini-4-carbon",
		Persona:      "星际指挥官",
		IdleDuration: "2m",
		Vars:         map[string]any{},
	}
	// Commented {{setvar}} / {{roll}} must NOT execute
	out := SubstituteParams("A{{// {{setvar::secret::boom}} {{roll:1d100}} }}B {{model}}|{{Persona}}|{{idle_duration}}", env)
	if out != "AB gemini-4-carbon|星际指挥官|2m" {
		t.Fatalf("unexpected macro output: %q", out)
	}
	if _, leaked := env.Vars["secret"]; leaked {
		t.Fatalf("commented setvar executed unexpectedly: %#v", env.Vars)
	}

	// Bare regex preserves spaces; NBSP (\u00A0) matches \s via JS fallback
	rules := []card.RegexRule{
		{
			ScriptName:    "preserve bare leading space",
			FindRegex:     " foo ",
			ReplaceString: " bar ",
			Placement:     []int{PlacementAIOutput},
			MarkdownOnly:  true,
		},
		{
			ScriptName:    "NBSP whitespace parity",
			FindRegex:     `/a\sb/g`,
			ReplaceString: "OK",
			Placement:     []int{PlacementAIOutput},
			MarkdownOnly:  true,
		},
	}
	got := GetRegexedString("x foo y a\u00A0b", rules, PlacementAIOutput, RegexParams{IsMarkdown: true, Env: env})
	if got != "x bar y OK" {
		t.Fatalf("unexpected JS/RE2 parity output: %q", got)
	}
}
