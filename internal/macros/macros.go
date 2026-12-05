package macros

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Env carries the full SillyTavern macro & variable substitution context (1:1 with scripts/macros.js & scripts/variables.js).
type Env struct {
	UserName        string
	CharName        string
	GroupName       string
	ModelName       string
	Persona         string
	IdleDuration    string
	ChatID          string
	Vars            map[string]any // local session variables (supports flat & stat_data nested paths)
	GlobalVars      map[string]any // optional global variables
	LastMessage     string
	LastUserMessage string
	LastCharMessage string
	LastMessageID   int
	CurrentSwipeID  int
	LastSwipeID     int
	MaxContext      int
	Outlets         map[string]string
	Now             time.Time
	RNG             *rand.Rand
	VarsChanged     bool
}

var (
	reUserTag     = regexp.MustCompile(`(?i)<USER>`)
	reBotTag      = regexp.MustCompile(`(?i)<(?:BOT|CHAR)>`)
	reGroupTag    = regexp.MustCompile(`(?i)<(?:GROUP|CHARIFNOTGROUP)>`)
	reRoll        = regexp.MustCompile(`(?i)\{\{roll[ :]([^}]+)\}\}`)
	reDiceFormula = regexp.MustCompile(`(?i)^(\d*)d(\d+)([+-]\d+)?$`)

	reSetVar       = regexp.MustCompile(`(?i)\{\{setvar::([^:}]+)::([^}]*)\}\}`)
	reAddVar       = regexp.MustCompile(`(?i)\{\{addvar::([^:}]+)::([^}]+)\}\}`)
	reIncVar       = regexp.MustCompile(`(?i)\{\{incvar::([^}]+)\}\}`)
	reDecVar       = regexp.MustCompile(`(?i)\{\{decvar::([^}]+)\}\}`)
	reGetVar       = regexp.MustCompile(`(?i)\{\{getvar::([^}]+)\}\}`)
	reSetGlobalVar = regexp.MustCompile(`(?i)\{\{setglobalvar::([^:}]+)::([^}]*)\}\}`)
	reAddGlobalVar = regexp.MustCompile(`(?i)\{\{addglobalvar::([^:}]+)::([^}]+)\}\}`)
	reIncGlobalVar = regexp.MustCompile(`(?i)\{\{incglobalvar::([^}]+)\}\}`)
	reDecGlobalVar = regexp.MustCompile(`(?i)\{\{decglobalvar::([^}]+)\}\}`)
	reGetGlobalVar = regexp.MustCompile(`(?i)\{\{getglobalvar::([^}]+)\}\}`)
	reGetMsgVar    = regexp.MustCompile(`(?i)\{\{(?:get_message_variable|format_message_variable)::([^}]+)\}\}`)

	reNewline        = regexp.MustCompile(`(?i)\{\{newline\}\}`)
	reTrim           = regexp.MustCompile(`(?i)(?:\r?\n)*\{\{trim\}\}(?:\r?\n)*`)
	reNoop           = regexp.MustCompile(`(?i)\{\{(?:noop|input|banned\s+"[^"]*")\}\}`)
	reComment        = regexp.MustCompile(`(?s)\{\{//.*?\}\}`)
	reReverse        = regexp.MustCompile(`(?i)\{\{reverse:(.+?)\}\}`)
	reOutlet         = regexp.MustCompile(`(?i)\{\{outlet::(.+?)\}\}`)
	reTimeUTC        = regexp.MustCompile(`(?i)\{\{time_UTC([-+]\d+)\}\}`)
	reDateTimeFormat = regexp.MustCompile(`(?i)\{\{datetimeformat\s+([^}]*)\}\}`)
	reRandom         = regexp.MustCompile(`(?i)\{\{random\s?::?([^}]+)\}\}`)
	rePick           = regexp.MustCompile(`(?i)\{\{pick\s?::?([^}]+)\}\}`)
)

// DeterministicRNG builds a reproducible PRNG seeded by sessionID + salt so {{random::...}}
// anti-routing macros in SillyTavern presets stay 100% stable across turns (preserving KV cache!).
func DeterministicRNG(seedParts ...string) *rand.Rand {
	h := fnv.New64a()
	for _, s := range seedParts {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	return rand.New(rand.NewSource(int64(h.Sum64())))
}

// SubstituteParams evaluates SillyTavern {{macros}} in exact preEnv -> env -> postEnv order from scripts/macros.js,
// running up to 3 bounded passes when nested macros (e.g. {{getvar}} expanding into {{user}}) are present.
func SubstituteParams(content string, env *Env) string {
	out := SubstituteParamsExtended(content, env, nil)
	for pass := 1; pass < 3 && strings.Contains(out, "{{"); pass++ {
		next := SubstituteParamsExtended(out, env, nil)
		if next == out {
			break
		}
		out = next
	}
	return out
}

// SubstituteParamsExtended supports optional postProcessFn (e.g. sanitizeRegexMacro for substitute_find_regex.ESCAPED).
func SubstituteParamsExtended(content string, env *Env, postProcess func(string) string) string {
	if content == "" {
		return ""
	}
	if env == nil {
		env = &Env{UserName: "Player", CharName: "Character"}
	}
	wrap := func(s string) string {
		if postProcess != nil {
			return postProcess(s)
		}
		return s
	}

	user := env.UserName
	if user == "" {
		user = "Player"
	}
	char := env.CharName
	grp := env.GroupName
	if grp == "" {
		grp = char
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}

	rawContent := content

	// 1. Legacy angle-bracket macros (<USER>, <BOT>, <CHAR>, <GROUP>)
	if strings.Contains(content, "<") {
		content = reUserTag.ReplaceAllStringFunc(content, func(string) string { return wrap(user) })
		content = reBotTag.ReplaceAllStringFunc(content, func(string) string { return wrap(char) })
		content = reGroupTag.ReplaceAllStringFunc(content, func(string) string { return wrap(grp) })
	}

	if !strings.Contains(content, "{{") {
		return content
	}

	// 1.5 Strip {{// comments }} (brace-balanced) BEFORE variable/roll macros so nested commented macros have zero side effects
	content = stripMacroComments(content)

	// 2. Pre-env macros: {{roll:...}}, variable macros, {{newline}}, {{trim}}, {{noop}}
	content = reRoll.ReplaceAllStringFunc(content, func(m string) string {
		sub := reRoll.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		return wrap(evalDiceRoll(strings.TrimSpace(sub[1]), env.RNG))
	})

	content = applyVariableMacros(content, env, wrap)
	content = reNewline.ReplaceAllStringFunc(content, func(string) string { return wrap("\n") })
	content = reTrim.ReplaceAllString(content, "")
	content = reNoop.ReplaceAllString(content, "")

	if !strings.Contains(content, "{{") {
		return content
	}

	// 3. Core Env macros ({{user}}, {{char}}, {{Persona}}, {{model}}, etc.)
	corePairs := [][2]string{
		{"user", user},
		{"char", char},
		{"group", grp},
		{"charIfNotGroup", grp},
		{"model", env.ModelName},
		{"persona", env.Persona},
	}
	for _, kv := range corePairs {
		re := regexp.MustCompile(`(?i)\{\{` + regexp.QuoteMeta(kv[0]) + `\}\}`)
		content = re.ReplaceAllStringFunc(content, func(string) string { return wrap(kv[1]) })
	}

	if !strings.Contains(content, "{{") {
		return content
	}

	// 4. Post-env macros from scripts/macros.js
	maxCtx := env.MaxContext
	if maxCtx <= 0 {
		maxCtx = 128000
	}
	idleDur := env.IdleDuration
	if idleDur == "" {
		idleDur = "just now"
	}
	simplePost := [][2]string{
		{"maxPrompt", strconv.Itoa(maxCtx)},
		{"lastMessage", env.LastMessage},
		{"lastMessageId", strconv.Itoa(max(0, env.LastMessageID))},
		{"lastUserMessage", env.LastUserMessage},
		{"lastCharMessage", env.LastCharMessage},
		{"currentSwipeId", strconv.Itoa(max(1, env.CurrentSwipeID))},
		{"lastSwipeId", strconv.Itoa(max(1, env.LastSwipeID))},
		{"time", now.Format("15:04")},
		{"date", now.Format("January 2, 2006")},
		{"weekday", now.Weekday().String()},
		{"isotime", now.Format("15:04")},
		{"isodate", now.Format("2006-01-02")},
		{"idle_duration", idleDur},
		{"isMobile", "false"},
	}
	for _, kv := range simplePost {
		re := regexp.MustCompile(`(?i)\{\{` + regexp.QuoteMeta(kv[0]) + `\}\}`)
		content = re.ReplaceAllStringFunc(content, func(string) string { return wrap(kv[1]) })
	}

	content = reReverse.ReplaceAllStringFunc(content, func(m string) string {
		sub := reReverse.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		r := []rune(sub[1])
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return wrap(string(r))
	})

	content = reTimeUTC.ReplaceAllStringFunc(content, func(m string) string {
		sub := reTimeUTC.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		off, _ := strconv.Atoi(sub[1])
		return wrap(now.UTC().Add(time.Duration(off) * time.Hour).Format("15:04"))
	})

	content = reDateTimeFormat.ReplaceAllStringFunc(content, func(m string) string {
		sub := reDateTimeFormat.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		return wrap(formatMomentStyle(now, sub[1]))
	})

	content = reOutlet.ReplaceAllStringFunc(content, func(m string) string {
		sub := reOutlet.FindStringSubmatch(m)
		if len(sub) < 2 || env.Outlets == nil {
			return ""
		}
		return wrap(env.Outlets[strings.TrimSpace(sub[1])])
	})

	content = reRandom.ReplaceAllStringFunc(content, func(m string) string {
		sub := reRandom.FindStringSubmatch(m)
		if len(sub) < 2 {
			return ""
		}
		items := splitMacroList(sub[1])
		if len(items) == 0 {
			return ""
		}
		var idx int
		if env.RNG != nil {
			idx = env.RNG.Intn(len(items))
		} else {
			idx = rand.Intn(len(items))
		}
		return wrap(items[idx])
	})

	// {{pick::a::b}} uses deterministic seed derived from chatId + rawContent + offset (exact scripts/macros.js behavior!)
	if strings.Contains(strings.ToLower(content), "{{pick") {
		chatHash := hashString32(env.ChatID)
		rawHash := hashString32(rawContent)
		locs := rePick.FindAllStringSubmatchIndex(content, -1)
		if len(locs) > 0 {
			var b strings.Builder
			cursor := 0
			for _, loc := range locs {
				b.WriteString(content[cursor:loc[0]])
				listStr := content[loc[2]:loc[3]]
				items := splitMacroList(listStr)
				if len(items) > 0 {
					seed := hashString32(fmt.Sprintf("%d-%d-%d", chatHash, rawHash, loc[0]))
					idx := int(seed % uint32(len(items)))
					b.WriteString(wrap(items[idx]))
				}
				cursor = loc[1]
			}
			b.WriteString(content[cursor:])
			content = b.String()
		}
	}

	return content
}

func stripMacroComments(s string) string {
	if !strings.Contains(s, "{{//") {
		return s
	}
	var out strings.Builder
	i := 0
	n := len(s)
	for i < n {
		if i+4 <= n && s[i:i+4] == "{{//" {
			depth := 1
			j := i + 4
			for j < n && depth > 0 {
				if j+1 < n && s[j] == '{' && s[j+1] == '{' {
					depth++
					j += 2
					continue
				}
				if j+1 < n && s[j] == '}' && s[j+1] == '}' {
					depth--
					j += 2
					continue
				}
				j++
			}
			i = j
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func splitMacroList(listString string) []string {
	if strings.Contains(listString, "::") {
		return strings.Split(listString, "::")
	}
	const commaPlaceholder = "\x00COMMA\x00"
	safe := strings.ReplaceAll(listString, `\,`, commaPlaceholder)
	parts := strings.Split(safe, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.ReplaceAll(strings.TrimSpace(p), commaPlaceholder, ","))
	}
	return out
}

func hashString32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

func evalDiceRoll(formula string, rng *rand.Rand) string {
	formula = strings.ReplaceAll(strings.TrimSpace(formula), " ", "")
	if formula == "" {
		return ""
	}
	allDigits := true
	for _, r := range formula {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		formula = "1d" + formula
	}
	m := reDiceFormula.FindStringSubmatch(formula)
	if len(m) < 3 {
		return ""
	}
	count := 1
	if m[1] != "" {
		count, _ = strconv.Atoi(m[1])
	}
	sides, _ := strconv.Atoi(m[2])
	mod := 0
	if len(m) >= 4 && m[3] != "" {
		mod, _ = strconv.Atoi(m[3])
	}
	if count <= 0 || count > 1000 || sides <= 0 || sides > 1000000 {
		return ""
	}
	total := mod
	for i := 0; i < count; i++ {
		if rng != nil {
			total += rng.Intn(sides) + 1
		} else {
			total += rand.Intn(sides) + 1
		}
	}
	return strconv.Itoa(total)
}

func formatMomentStyle(t time.Time, fmtStr string) string {
	r := strings.NewReplacer(
		"YYYY", "2006",
		"YY", "06",
		"MM", "01",
		"DD", "02",
		"HH", "15",
		"hh", "03",
		"mm", "04",
		"ss", "05",
	)
	return t.Format(r.Replace(fmtStr))
}

func applyVariableMacros(content string, env *Env, wrap func(string) string) string {
	ensureVars := func(global bool) map[string]any {
		if global {
			if env.GlobalVars == nil {
				env.GlobalVars = make(map[string]any)
			}
			return env.GlobalVars
		}
		if env.Vars == nil {
			env.Vars = make(map[string]any)
		}
		return env.Vars
	}

	content = reSetVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reSetVar.FindStringSubmatch(m)
		setNestedVar(ensureVars(false), strings.TrimSpace(sub[1]), parseScalarOrString(sub[2]))
		env.VarsChanged = true
		return ""
	})
	content = reAddVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reAddVar.FindStringSubmatch(m)
		addNestedVar(ensureVars(false), strings.TrimSpace(sub[1]), sub[2])
		env.VarsChanged = true
		return ""
	})
	content = reIncVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reIncVar.FindStringSubmatch(m)
		res := addNestedVar(ensureVars(false), strings.TrimSpace(sub[1]), "1")
		env.VarsChanged = true
		return wrap(res)
	})
	content = reDecVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reDecVar.FindStringSubmatch(m)
		res := addNestedVar(ensureVars(false), strings.TrimSpace(sub[1]), "-1")
		env.VarsChanged = true
		return wrap(res)
	})
	content = reGetVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reGetVar.FindStringSubmatch(m)
		return wrap(getNestedVarString(ensureVars(false), strings.TrimSpace(sub[1])))
	})
	content = reGetMsgVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reGetMsgVar.FindStringSubmatch(m)
		key := strings.TrimSpace(sub[1])
		// Support {{format_message_variable::stat_data.xxx}} or key::fallback
		if idx := strings.Index(key, "::"); idx >= 0 {
			key = strings.TrimSpace(key[:idx])
		}
		return wrap(getNestedVarString(ensureVars(false), key))
	})

	content = reSetGlobalVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reSetGlobalVar.FindStringSubmatch(m)
		setNestedVar(ensureVars(true), strings.TrimSpace(sub[1]), parseScalarOrString(sub[2]))
		return ""
	})
	content = reAddGlobalVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reAddGlobalVar.FindStringSubmatch(m)
		addNestedVar(ensureVars(true), strings.TrimSpace(sub[1]), sub[2])
		return ""
	})
	content = reIncGlobalVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reIncGlobalVar.FindStringSubmatch(m)
		return wrap(addNestedVar(ensureVars(true), strings.TrimSpace(sub[1]), "1"))
	})
	content = reDecGlobalVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reDecGlobalVar.FindStringSubmatch(m)
		return wrap(addNestedVar(ensureVars(true), strings.TrimSpace(sub[1]), "-1"))
	})
	content = reGetGlobalVar.ReplaceAllStringFunc(content, func(m string) string {
		sub := reGetGlobalVar.FindStringSubmatch(m)
		return wrap(getNestedVarString(ensureVars(true), strings.TrimSpace(sub[1])))
	})

	return content
}

func splitPath(path string) []string {
	clean := strings.ReplaceAll(path, "[", ".")
	clean = strings.ReplaceAll(clean, "]", "")
	raw := strings.Split(clean, ".")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.Trim(p, `"' `)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func getNestedVar(root map[string]any, key string) (any, bool) {
	if root == nil || key == "" {
		return nil, false
	}
	if v, ok := root[key]; ok {
		return v, true
	}
	parts := splitPath(key)
	if v, ok := walkMap(root, parts); ok {
		return v, true
	}
	if sd, ok := root["stat_data"].(map[string]any); ok {
		stripped := strings.TrimPrefix(key, "stat_data.")
		if v, ok2 := sd[stripped]; ok2 {
			return v, true
		}
		if v, ok2 := walkMap(sd, splitPath(stripped)); ok2 {
			return v, true
		}
	}
	return nil, false
}

func walkMap(cur any, parts []string) (any, bool) {
	for _, p := range parts {
		switch m := cur.(type) {
		case map[string]any:
			nxt, ok := m[p]
			if !ok {
				return nil, false
			}
			cur = nxt
		case []any:
			idx, err := strconv.Atoi(p)
			if err != nil || idx < 0 || idx >= len(m) {
				return nil, false
			}
			cur = m[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func getNestedVarString(root map[string]any, key string) string {
	val, ok := getNestedVar(root, key)
	if !ok || val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool, int, int64:
		return fmt.Sprint(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func setNestedVar(root map[string]any, key string, val any) {
	if root == nil || key == "" {
		return
	}
	target := root
	// If session already stores variables under stat_data and key has dot path without stat_data prefix, keep local variables consistent
	if !strings.Contains(key, ".") {
		target[key] = val
		return
	}
	parts := splitPath(key)
	if len(parts) == 0 {
		return
	}
	cur := target
	for i := 0; i < len(parts)-1; i++ {
		nxt, ok := cur[parts[i]].(map[string]any)
		if !ok {
			nxt = make(map[string]any)
			cur[parts[i]] = nxt
		}
		cur = nxt
	}
	cur[parts[len(parts)-1]] = val
}

func addNestedVar(root map[string]any, key string, deltaRaw string) string {
	curStr := getNestedVarString(root, key)
	curNum, err1 := strconv.ParseFloat(strings.TrimSpace(curStr), 64)
	deltaNum, err2 := strconv.ParseFloat(strings.TrimSpace(deltaRaw), 64)
	if (curStr == "" || err1 == nil) && err2 == nil {
		sum := curNum + deltaNum
		if sum == float64(int64(sum)) {
			setNestedVar(root, key, int64(sum))
			return strconv.FormatInt(int64(sum), 10)
		}
		setNestedVar(root, key, sum)
		return strconv.FormatFloat(sum, 'f', -1, 64)
	}
	concat := curStr + deltaRaw
	setNestedVar(root, key, concat)
	return concat
}

func parseScalarOrString(s string) any {
	trimmed := strings.TrimSpace(s)
	if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
		return f
	}
	if trimmed == "true" {
		return true
	}
	if trimmed == "false" {
		return false
	}
	return s
}

// SanitizeRegexMacro escapes regex metacharacters for substitute_find_regex.ESCAPED (1:1 with regex/engine.js).
func SanitizeRegexMacro(x string) string {
	var b strings.Builder
	for _, r := range x {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case 0:
			b.WriteString(`\0`)
		case '.', '^', '$', '*', '+', '?', '{', '}', '[', ']', '\\', '/', '|', '(', ')':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
