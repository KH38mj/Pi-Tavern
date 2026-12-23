package macros

import (
	"slices"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

// Stage bits: plain display, markdown rendering, and prompt construction.
const (
	stageNormal   = 1
	stageMarkdown = 2
	stagePrompt   = 4
)

// stageMask maps the markdownOnly/promptOnly pair to its stage set.
func stageMask(markdownOnly, promptOnly bool) int {
	mask := 0
	if !markdownOnly && !promptOnly {
		return stageNormal
	}
	if markdownOnly {
		mask |= stageMarkdown
	}
	if promptOnly {
		mask |= stagePrompt
	}
	return mask
}

// depthAllows applies inclusive depth bounds; nil or invalid bounds are ignored.
func depthAllows(r card.RegexRule, depth *int) bool {
	if depth == nil {
		return true
	}
	d := *depth
	if r.MinDepth != nil && *r.MinDepth >= -1 && d < *r.MinDepth {
		return false
	}
	if r.MaxDepth != nil && *r.MaxDepth >= 0 && d > *r.MaxDepth {
		return false
	}
	return true
}

// ruleApplies checks placement, edit, stage, and depth filters for one rule.
func ruleApplies(r card.RegexRule, position int, opts RegexParams) bool {
	if r.Disabled || r.FindRegex == "" {
		return false
	}
	placement := r.Placement
	if len(placement) == 0 {
		placement = []int{PlacementUserInput, PlacementAIOutput}
	}
	if !slices.Contains(placement, position) {
		return false
	}
	if opts.IsEdit && !r.RunOnEdit {
		return false
	}
	if stageMask(r.MarkdownOnly, r.PromptOnly)&stageMask(opts.IsMarkdown, opts.IsPrompt) == 0 {
		return false
	}
	return depthAllows(r, opts.Depth)
}

// GetRegexedString chains applicable rules in slice order.
func GetRegexedString(text string, rules []card.RegexRule, position int, opts RegexParams) string {
	if text == "" {
		return text
	}
	for _, r := range rules {
		if ruleApplies(r, position, opts) {
			text = RunRegexScript(r, text, opts.Env)
		}
	}
	return text
}

// RunRegexScript applies one rule with the selected regex engine.
func RunRegexScript(r card.RegexRule, text string, env *Env) string {
	if text == "" || r.Disabled || r.FindRegex == "" {
		return text
	}
	source := r.FindRegex
	switch r.SubstituteRegex {
	case SubstituteRegexEscaped:
		source = SubstituteParamsExtended(source, env, SanitizeRegexMacro)
	case SubstituteRegexRaw:
		source = SubstituteParamsExtended(source, env, nil)
	}
	pattern, flags, all := splitJSRegexLiteral(source)
	if !needsJSRegExpFallback(pattern, flags, text) {
		if re, ok := compileCachedRE2(pattern, flags); ok {
			return replaceWithRE2(re, all, text, r, env)
		}
	}
	out, ok := replaceWithJSRegExp(pattern, flags, text, r, env)
	if !ok {
		return text
	}
	return out
}
