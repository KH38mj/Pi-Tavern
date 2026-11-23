package macros

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/pi-tavern/pi-tavern/internal/card"
)

// Placement constants matching SillyTavern public/scripts/extensions/regex/engine.js.
const (
	PlacementMDDisplay    = 0
	PlacementUserInput    = 1
	PlacementAIOutput     = 2
	PlacementSlashCommand = 3
	PlacementWorldInfo    = 5
	PlacementReasoning    = 6
)

// SubstituteFindRegex constants matching SillyTavern substitute_find_regex.
const (
	SubstituteRegexNone    = 0
	SubstituteRegexRaw     = 1
	SubstituteRegexEscaped = 2
)

// RegexParams mirrors getRegexedString options in SillyTavern regex/engine.js.
type RegexParams struct {
	IsMarkdown bool
	IsPrompt   bool
	IsEdit     bool
	Depth      *int
	Env        *Env
}

var (
	reMatchMacro = regexp.MustCompile(`(?i)\{\{match\}\}`)
	reGroupToken = regexp.MustCompile(`\$(\d+)|\$<([^>]+)>`)
	reCacheMu    sync.RWMutex
	reCache      = make(map[string]*regexp.Regexp, 256)
)

// GetRegexedString is a 1:1 port of getRegexedString from SillyTavern extensions/regex/engine.js.
func GetRegexedString(rawString string, rules []card.RegexRule, placement int, params RegexParams) string {
	if rawString == "" || len(rules) == 0 {
		return rawString
	}
	finalString := rawString
	for _, script := range rules {
		if script.Disabled || script.FindRegex == "" {
			continue
		}
		applies := (script.MarkdownOnly && params.IsMarkdown) ||
			(script.PromptOnly && params.IsPrompt) ||
			(!script.MarkdownOnly && !script.PromptOnly && !params.IsMarkdown && !params.IsPrompt)
		if !applies {
			continue
		}
		if params.IsEdit && !script.RunOnEdit {
			continue
		}
		if params.Depth != nil {
			d := *params.Depth
			if script.MinDepth != nil && *script.MinDepth >= -1 && d < *script.MinDepth {
				continue
			}
			if script.MaxDepth != nil && *script.MaxDepth >= 0 && d > *script.MaxDepth {
				continue
			}
		}
		// Legacy cards exported before `placement` array existed may leave Placement empty;
		// treat empty Placement on legacy scripts as matching USER_INPUT + AI_OUTPUT.
		if len(script.Placement) > 0 {
			foundPlacement := false
			for _, p := range script.Placement {
				if p == placement {
					foundPlacement = true
					break
				}
			}
			if !foundPlacement {
				continue
			}
		} else if placement != PlacementUserInput && placement != PlacementAIOutput {
			continue
		}

		finalString = RunRegexScript(script, finalString, params.Env)
	}
	return finalString
}

// RunRegexScript is a 1:1 port of runRegexScript in SillyTavern extensions/regex/engine.js,
// using Go RE2 on the fast path and falling back to Goja ECMAScript RegExp when lookarounds/backreferences are present.
func RunRegexScript(script card.RegexRule, rawString string, env *Env) string {
	if script.Disabled || script.FindRegex == "" || rawString == "" {
		return rawString
	}

	var regexString string
	switch script.SubstituteRegex {
	case SubstituteRegexRaw:
		regexString = SubstituteParamsExtended(script.FindRegex, env, nil)
	case SubstituteRegexEscaped:
		regexString = SubstituteParamsExtended(script.FindRegex, env, SanitizeRegexMacro)
	default:
		regexString = script.FindRegex
	}

	pattern, rawFlags, global := splitJSRegexLiteral(regexString)
	if !needsJSRegExpFallback(pattern, rawFlags, rawString) {
		if re, ok := compileCachedRE2(pattern, rawFlags); ok {
			return replaceWithRE2(re, global, rawString, script, env)
		}
	}
	// Fallback to ECMAScript RegExp via goja for lookaheads, sticky /y, NBSP \s, zero-width /g quirks, etc.
	if out, ok := replaceWithJSRegExp(pattern, rawFlags, rawString, script, env); ok {
		return out
	}
	return rawString
}

func needsJSRegExpFallback(pattern, rawFlags, rawString string) bool {
	if strings.Contains(rawFlags, "y") || strings.Contains(rawFlags, "u") {
		return true
	}
	if strings.Contains(pattern, `\s`) && strings.ContainsRune(rawString, '\u00A0') {
		return true
	}
	if strings.Contains(rawFlags, "g") && (strings.Contains(pattern, "|$") || strings.HasPrefix(pattern, "$") || pattern == ".*" || pattern == ".*?") {
		return true
	}
	return false
}

func splitJSRegexLiteral(expr string) (pattern string, flags string, global bool) {
	trimmed := strings.TrimSpace(expr)
	if strings.HasPrefix(trimmed, "/") {
		last := strings.LastIndex(trimmed, "/")
		if last > 0 {
			pattern = trimmed[1:last]
			flags = trimmed[last+1:]
			return pattern, flags, strings.Contains(flags, "g")
		}
	}
	// Non-slash regex string preserves whitespace verbatim and defaults to global replacement in SillyTavern utils.js regexFromString
	return expr, "g", true
}

func compileCachedRE2(pattern, jsFlags string) (*regexp.Regexp, bool) {
	re2Flags := ""
	if strings.Contains(jsFlags, "i") {
		re2Flags += "i"
	}
	if strings.Contains(jsFlags, "m") {
		re2Flags += "m"
	}
	if strings.Contains(jsFlags, "s") {
		re2Flags += "s"
	}
	// Normalize JS named capture (?<name>...) to Go RE2 (?P<name>...) when safe
	normPattern := normalizeJSNamedGroups(pattern)
	full := normPattern
	if re2Flags != "" {
		full = "(?" + re2Flags + ")" + normPattern
	}

	reCacheMu.RLock()
	cached, exists := reCache[full]
	reCacheMu.RUnlock()
	if exists {
		return cached, cached != nil
	}

	compiled, err := regexp.Compile(full)
	reCacheMu.Lock()
	if len(reCache) >= 1024 {
		reCache = make(map[string]*regexp.Regexp, 256)
	}
	reCache[full] = compiled
	reCacheMu.Unlock()
	return compiled, err == nil
}

var jsNamedGroupRe = regexp.MustCompile(`\(\?<([A-Za-z_][A-Za-z0-9_]*)>`)

func normalizeJSNamedGroups(p string) string {
	if !strings.Contains(p, "(?<") || strings.Contains(p, "(?<=") || strings.Contains(p, "(?<!") {
		if !strings.Contains(p, "(?<=") && !strings.Contains(p, "(?<!") {
			return jsNamedGroupRe.ReplaceAllString(p, "(?P<$1>")
		}
		return p
	}
	return jsNamedGroupRe.ReplaceAllString(p, "(?P<$1>")
}

func replaceWithRE2(re *regexp.Regexp, global bool, rawString string, script card.RegexRule, env *Env) string {
	subNames := re.SubexpNames()
	locs := re.FindAllStringSubmatchIndex(rawString, -1)
	if len(locs) == 0 {
		return rawString
	}
	if !global {
		locs = locs[:1]
	}

	replaceTpl := reMatchMacro.ReplaceAllString(script.ReplaceString, "$$0")
	var out strings.Builder
	cursor := 0
	for _, loc := range locs {
		out.WriteString(rawString[cursor:loc[0]])
		groups := make([]string, len(loc)/2)
		named := make(map[string]string)
		for g := 0; g < len(groups); g++ {
			s, e := loc[2*g], loc[2*g+1]
			if s >= 0 && e >= 0 {
				groups[g] = rawString[s:e]
				if g < len(subNames) && subNames[g] != "" {
					named[subNames[g]] = groups[g]
				}
			}
		}
		withGroups := expandCaptureGroups(replaceTpl, groups, named, script.TrimStrings, env)
		out.WriteString(SubstituteParams(withGroups, env))
		cursor = loc[1]
	}
	out.WriteString(rawString[cursor:])
	return out.String()
}

func expandCaptureGroups(replaceTpl string, groups []string, named map[string]string, trimStrings []string, env *Env) string {
	return reGroupToken.ReplaceAllStringFunc(replaceTpl, func(tok string) string {
		sub := reGroupToken.FindStringSubmatch(tok)
		var matched string
		if sub[1] != "" {
			idx, err := strconv.Atoi(sub[1])
			if err == nil && idx >= 0 && idx < len(groups) {
				matched = groups[idx]
			}
		} else if sub[2] != "" && named != nil {
			matched = named[sub[2]]
		}
		if matched == "" {
			return ""
		}
		return filterTrimStrings(matched, trimStrings, env)
	})
}

func filterTrimStrings(s string, trimStrings []string, env *Env) string {
	if len(trimStrings) == 0 || s == "" {
		return s
	}
	out := s
	for _, ts := range trimStrings {
		if ts == "" {
			continue
		}
		sub := SubstituteParams(ts, env)
		if sub != "" {
			out = strings.ReplaceAll(out, sub, "")
		}
	}
	return out
}

func replaceWithJSRegExp(pattern, flags, rawString string, script card.RegexRule, env *Env) (string, bool) {
	vm := goja.New()
	timer := time.AfterFunc(80*time.Millisecond, func() {
		vm.Interrupt("regex timeout")
	})
	defer timer.Stop()

	replaceTpl := reMatchMacro.ReplaceAllString(script.ReplaceString, "$$0")
	_ = vm.Set("__pat", pattern)
	_ = vm.Set("__flags", flags)
	_ = vm.Set("__raw", rawString)
	_ = vm.Set("__tpl", replaceTpl)
	_ = vm.Set("__applyFinish", func(groups []string, named map[string]string) string {
		withGroups := expandCaptureGroups(replaceTpl, groups, named, script.TrimStrings, env)
		return SubstituteParams(withGroups, env)
	})

	val, err := vm.RunString(`
		(function() {
			const re = new RegExp(__pat, __flags);
			return __raw.replace(re, function() {
				const args = Array.prototype.slice.call(arguments);
				const last = args[args.length - 1];
				const hasNamed = last && typeof last === 'object' && !Array.isArray(last);
				const groupEnd = hasNamed ? args.length - 3 : args.length - 2;
				const groups = [];
				for (let i = 0; i < groupEnd; i++) {
					groups.push(args[i] == null ? '' : String(args[i]));
				}
				const named = {};
				if (hasNamed) {
					for (const k of Object.keys(last)) {
						named[k] = last[k] == null ? '' : String(last[k]);
					}
				}
				return __applyFinish(groups, named);
			});
		})()
	`)
	if err != nil {
		return rawString, false
	}
	return val.String(), true
}
