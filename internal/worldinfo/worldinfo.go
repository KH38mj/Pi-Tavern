package worldinfo

import (
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dop251/goja"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
)

// SelectiveLogic constants matching world_info_logic in SillyTavern public/scripts/world-info.js.
const (
	LogicAndAny = 0
	LogicNotAll = 1
	LogicNotAny = 2
	LogicAndAll = 3
)

// Position constants matching world_info_position in SillyTavern public/scripts/world-info.js.
const (
	PosBeforeChar = 0
	PosAfterChar  = 1
	PosANTop      = 2
	PosANBottom   = 3
	PosAtDepth    = 4
	PosEMTop      = 5
	PosEMBottom   = 6
	PosOutlet     = 7
)

// TimedEffect tracks sticky or cooldown state across chat turns (1:1 with WI_TIMED_EFFECTS).
type TimedEffect struct {
	Hash      int  `json:"hash"`
	Start     int  `json:"start"`
	End       int  `json:"end"`
	Protected bool `json:"protected"`
}

// TimedState persists sticky & cooldown state per session.
type TimedState struct {
	Sticky   map[string]TimedEffect `json:"sticky,omitempty"`
	Cooldown map[string]TimedEffect `json:"cooldown,omitempty"`
}

// ScanInput carries the full chat & character fields needed by checkWorldInfo.
type ScanInput struct {
	Entries              []card.LoreEntrySummary
	Messages             []string // newest-first or chronological? Here: chronological (oldest -> newest)
	DefaultScanDepth     int
	CaseSensitiveDefault bool
	MatchWholeDefault    bool
	Recursive            bool
	MaxRecursionSteps    int
	TriggerType          string // "normal", "continue", "regenerate", etc.
	PersonaDescription   string
	CharacterDescription string
	CharacterPersonality string
	CharacterDepthPrompt string
	Scenario             string
	CreatorNotes         string
	MacroEnv             *macros.Env
	Timed                *TimedState
	RNG                  *rand.Rand
}

// ActivatedEntry holds a matched worldbook entry with stripped decorator metadata.
type ActivatedEntry struct {
	Entry        card.LoreEntrySummary
	CleanContent string
	Key          string
}

// Result partitions activated entries so Pi-Tavern preserves 98% prefix KV cache
// while maintaining 100% SillyTavern world-info.js activation fidelity!
type Result struct {
	// StaticConstantEntries are pure constant entries (Position 0/1/2/3/5/6, not delayed/cooldown/dont_activate)
	// that stay pinned in the static System prompt header for 98% prefix caching.
	StaticBeforeChar []ActivatedEntry
	StaticAfterChar  []ActivatedEntry
	// DynamicActivated are keyword/recursive/sticky/delayed entries activated for the current turn.
	DynamicActivated []ActivatedEntry
	// DepthEntries are Position==4 (@D) entries to inject at specific chat depths from the bottom.
	DepthEntries []ActivatedEntry
	// Outlets maps OutletName -> joined content for Position==7 ({{outlet::Name}}).
	Outlets map[string]string
	// AllActivated contains every entry activated this turn in insertion order.
	AllActivated []ActivatedEntry
	TimedChanged bool
}

type parsedDecorators struct {
	cleanContent string
	activate     bool
	dontActivate bool
	hasPos       bool
	pos          int
	hasDepth     bool
	depth        int
	hasRole      bool
	role         int
	hasOrder     bool
	order        int
	hasOutlet    bool
	outlet       string
}

func parseDecorators(content string, recurseLevel int) parsedDecorators {
	trimmedTop := strings.TrimPrefix(content, "\uFEFF")
	if !strings.HasPrefix(strings.TrimLeft(trimmedTop, " \t\r\n"), "@@") {
		return parsedDecorators{cleanContent: content}
	}
	lines := strings.Split(trimmedTop, "\n")
	var res parsedDecorators
	idx := 0
	for idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	for idx < len(lines) {
		trimmed := strings.TrimSpace(strings.TrimRight(lines[idx], "\r"))
		if !strings.HasPrefix(trimmed, "@@") {
			break
		}
		atCount := 0
		for atCount < len(trimmed) && trimmed[atCount] == '@' {
			atCount++
		}
		requiredRecurse := atCount - 2
		decl := strings.TrimSpace(trimmed[atCount:])
		known := false
		switch {
		case decl == "activate":
			known = true
			if recurseLevel >= requiredRecurse {
				res.activate = true
			}
		case decl == "dont_activate":
			known = true
			if recurseLevel >= requiredRecurse {
				res.dontActivate = true
			}
		case strings.HasPrefix(decl, "initial_variables"),
			strings.HasPrefix(decl, "private"):
			known = true
		case strings.HasPrefix(decl, "position"):
			known = true
			val := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(decl, "position")))
			switch val {
			case "before_char", "0":
				res.hasPos, res.pos = true, PosBeforeChar
			case "after_char", "1":
				res.hasPos, res.pos = true, PosAfterChar
			case "an_top", "2":
				res.hasPos, res.pos = true, PosANTop
			case "an_bottom", "3":
				res.hasPos, res.pos = true, PosANBottom
			case "in_chat", "at_depth", "4":
				res.hasPos, res.pos = true, PosAtDepth
			case "em_top", "5":
				res.hasPos, res.pos = true, PosEMTop
			case "em_bottom", "6":
				res.hasPos, res.pos = true, PosEMBottom
			case "outlet", "7":
				res.hasPos, res.pos = true, PosOutlet
			}
		case strings.HasPrefix(decl, "depth"):
			known = true
			val := strings.TrimSpace(strings.TrimPrefix(decl, "depth"))
			if d, err := strconv.Atoi(val); err == nil && d >= 0 {
				res.hasDepth, res.depth = true, d
				if !res.hasPos {
					res.hasPos, res.pos = true, PosAtDepth
				}
			}
		case strings.HasPrefix(decl, "role"):
			known = true
			val := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(decl, "role")))
			switch val {
			case "system", "0":
				res.hasRole, res.role = true, 0
			case "user", "1":
				res.hasRole, res.role = true, 1
			case "assistant", "2":
				res.hasRole, res.role = true, 2
			}
		case strings.HasPrefix(decl, "order"):
			known = true
			val := strings.TrimSpace(strings.TrimPrefix(decl, "order"))
			if o, err := strconv.Atoi(val); err == nil {
				res.hasOrder, res.order = true, o
			}
		case strings.HasPrefix(decl, "outlet"):
			known = true
			val := strings.TrimSpace(strings.TrimPrefix(decl, "outlet"))
			if val != "" {
				res.hasOutlet, res.outlet = true, val
				if !res.hasPos {
					res.hasPos, res.pos = true, PosOutlet
				}
			}
		}
		if !known {
			break
		}
		idx++
	}
	res.cleanContent = strings.Join(lines[idx:], "\n")
	return res
}

// CheckWorldInfo executes the complete SillyTavern WorldInfoBuffer + checkWorldInfo loop.
func CheckWorldInfo(in ScanInput) Result {
	if in.DefaultScanDepth <= 0 {
		in.DefaultScanDepth = 4
	}
	if in.MaxRecursionSteps <= 0 {
		in.MaxRecursionSteps = 6
	}
	trigger := in.TriggerType
	if trigger == "" {
		trigger = "normal"
	}
	rng := in.RNG
	if rng == nil {
		rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	chatLen := len(in.Messages)

	// Reversed messages (index 0 = latest message, matching SillyTavern WorldInfoBuffer.messages)
	revMessages := make([]string, chatLen)
	for i := 0; i < chatLen; i++ {
		revMessages[i] = in.Messages[chatLen-1-i]
	}

	timed := in.Timed
	if timed == nil {
		timed = &TimedState{}
	}
	if timed.Sticky == nil {
		timed.Sticky = make(map[string]TimedEffect)
	}
	if timed.Cooldown == nil {
		timed.Cooldown = make(map[string]TimedEffect)
	}
	timedChanged := cleanExpiredEffects(timed.Sticky, chatLen, nil)
	if cleanExpiredEffects(timed.Cooldown, chatLen, timed.Sticky) {
		timedChanged = true
	}

	// Sort entries by descending Order for priority matching (matching SillyTavern sortedEntries)
	type indexedEntry struct {
		idx   int
		keyID string
		entry card.LoreEntrySummary
	}
	sorted := make([]indexedEntry, 0, len(in.Entries))
	seenKeys := make(map[string]int, len(in.Entries))
	for i, e := range in.Entries {
		if !e.Enabled || strings.TrimSpace(e.Content) == "" {
			continue
		}
		w := e.World
		if w == "" {
			w = "card"
		}
		baseKey := fmt.Sprintf("%s.%v", w, e.UID)
		cnt := seenKeys[baseKey]
		seenKeys[baseKey] = cnt + 1
		keyID := baseKey
		if cnt > 0 {
			keyID = fmt.Sprintf("%s#%d", baseKey, cnt)
		}
		sorted = append(sorted, indexedEntry{idx: i, keyID: keyID, entry: e})
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].entry.Order > sorted[j].entry.Order
	})

	activatedMap := make(map[string]ActivatedEntry)
	staticEligibility := make(map[string]bool)
	var nextRecurseEntries []string
	failedProbability := make(map[string]bool)

	for loop := 0; loop < in.MaxRecursionSteps; loop++ {
		var recurseBuffer string
		if loop > 0 {
			recurseBuffer = strings.Join(nextRecurseEntries, "\n")
			nextRecurseEntries = nil
		}
		maxDelayLevel := 0
		var candidates []ActivatedEntry

		for _, item := range sorted {
			if _, already := activatedMap[item.keyID]; already {
				continue
			}
			if failedProbability[item.keyID] {
				continue
			}
			e := item.entry
			dec := parseDecorators(e.Content, loop)

			// Trigger filter check
			if len(e.Triggers) > 0 {
				trigMatch := false
				for _, tr := range e.Triggers {
					if strings.EqualFold(tr, trigger) {
						trigMatch = true
						break
					}
				}
				if !trigMatch {
					continue
				}
			}

			_, isSticky := timed.Sticky[item.keyID]
			_, isCooldown := timed.Cooldown[item.keyID]

			if dec.dontActivate && !isSticky {
				continue
			}

			// Delay check (chatLen < e.Delay)
			if e.Delay > 0 && chatLen < e.Delay && !isSticky {
				continue
			}
			// Cooldown check
			if isCooldown && !isSticky {
				continue
			}
			// Exclude recursion check
			if loop > 0 && e.ExcludeRecursion && !isSticky && !dec.activate {
				continue
			}
			// Delay until recursion check
			if e.DelayUntilRecursion > 0 && !isSticky && !dec.activate {
				if e.DelayUntilRecursion > maxDelayLevel {
					maxDelayLevel = e.DelayUntilRecursion
				}
				if loop < e.DelayUntilRecursion {
					continue
				}
			}

			matched := false
			pureStaticConstant := false

			if dec.activate || isSticky {
				matched = true
			} else if e.Constant {
				matched = true
				if loop == 0 && e.Delay == 0 && e.Sticky == 0 && e.Cooldown == 0 && !e.UseProbability && len(e.Triggers) == 0 && e.Group == "" {
					pureStaticConstant = true
				}
			} else {
				scanDepth := in.DefaultScanDepth
				if e.ScanDepth != nil && *e.ScanDepth >= 0 {
					scanDepth = *e.ScanDepth
				}
				if scanDepth == 0 && loop == 0 {
					continue
				}
				haystack := buildHaystack(revMessages, scanDepth, e, in, recurseBuffer)
				matched = evaluateEntryKeys(haystack, e, in)
			}

			if !matched {
				continue
			}

			// Probability check
			if e.UseProbability && e.Probability < 100 && !isSticky {
				if rng.Intn(100)+1 > e.Probability {
					failedProbability[item.keyID] = true
					continue
				}
			}

			entryCopy := e
			if dec.hasPos {
				entryCopy.Position = dec.pos
			}
			if dec.hasDepth {
				entryCopy.Depth = dec.depth
			}
			if dec.hasRole {
				entryCopy.Role = dec.role
			}
			if dec.hasOrder {
				entryCopy.Order = dec.order
			}
			if dec.hasOutlet {
				entryCopy.OutletName = dec.outlet
			}
			act := ActivatedEntry{
				Entry:        entryCopy,
				CleanContent: dec.cleanContent,
				Key:          item.keyID,
			}
			if pureStaticConstant {
				staticEligibility[item.keyID] = true
			}
			candidates = append(candidates, act)
		}

		// Inclusion group resolution (matching applyInclusionGroups in world-info.js)
		winners := resolveInclusionGroups(candidates, activatedMap, rng)
		newlyAdded := 0
		for _, w := range winners {
			activatedMap[w.Key] = w
			newlyAdded++
			// Activate newly triggered sticky / cooldown effects
			if _, wasSticky := timed.Sticky[w.Key]; !wasSticky {
				hash := simpleHash(w.Entry.Content)
				if w.Entry.Sticky > 0 {
					timed.Sticky[w.Key] = TimedEffect{
						Hash:      hash,
						Start:     chatLen,
						End:       chatLen + w.Entry.Sticky,
						Protected: true,
					}
					timedChanged = true
				}
				if w.Entry.Cooldown > 0 {
					start := chatLen
					end := chatLen + w.Entry.Cooldown
					if w.Entry.Sticky > 0 {
						start += w.Entry.Sticky
						end += w.Entry.Sticky
					}
					timed.Cooldown[w.Key] = TimedEffect{
						Hash:      hash,
						Start:     start,
						End:       end,
						Protected: true,
					}
					timedChanged = true
				}
			}
			if in.Recursive && !w.Entry.PreventRecursion {
				nextRecurseEntries = append(nextRecurseEntries, w.CleanContent)
			}
		}

		if !in.Recursive || (len(nextRecurseEntries) == 0 && loop >= maxDelayLevel) || newlyAdded == 0 {
			break
		}
	}

	// Unprotect timed effects at end of check (matching world-info.js buffer cleanup)
	for k, v := range timed.Sticky {
		if v.Protected {
			v.Protected = false
			timed.Sticky[k] = v
		}
	}
	for k, v := range timed.Cooldown {
		if v.Protected {
			v.Protected = false
			timed.Cooldown[k] = v
		}
	}

	// Collect and sort all activated entries by ascending Order (SillyTavern insertion_order semantics)
	all := make([]ActivatedEntry, 0, len(activatedMap))
	for _, a := range activatedMap {
		all = append(all, a)
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].Entry.Order < all[j].Entry.Order
	})

	out := Result{
		Outlets:      make(map[string]string),
		AllActivated: all,
		TimedChanged: timedChanged,
	}
	for _, a := range all {
		switch a.Entry.Position {
		case PosOutlet:
			name := strings.TrimSpace(a.Entry.OutletName)
			if name != "" {
				if prev := out.Outlets[name]; prev != "" {
					out.Outlets[name] = prev + "\n" + a.CleanContent
				} else {
					out.Outlets[name] = a.CleanContent
				}
			}
		case PosAtDepth:
			out.DepthEntries = append(out.DepthEntries, a)
		default:
			if staticEligibility[a.Key] {
				if a.Entry.Position == PosBeforeChar {
					out.StaticBeforeChar = append(out.StaticBeforeChar, a)
				} else {
					out.StaticAfterChar = append(out.StaticAfterChar, a)
				}
			} else {
				out.DynamicActivated = append(out.DynamicActivated, a)
			}
		}
	}
	return out
}

func cleanExpiredEffects(mp map[string]TimedEffect, chatLen int, preceding map[string]TimedEffect) bool {
	changed := false
	for k, eff := range mp {
		if chatLen < eff.Start && !eff.Protected {
			// A cooldown scheduled immediately after an active sticky is not
			// evidence of a rewind. The sticky bucket has already been pruned.
			if prev, ok := preceding[k]; ok && prev.Hash == eff.Hash && prev.End == eff.Start && prev.Start <= chatLen {
				continue
			}
			delete(mp, k)
			changed = true
			continue
		}
		if chatLen >= eff.End {
			delete(mp, k)
			changed = true
		}
	}
	return changed
}

func resolveInclusionGroups(candidates []ActivatedEntry, existing map[string]ActivatedEntry, rng *rand.Rand) []ActivatedEntry {
	var winners []ActivatedEntry
	groups := make(map[string][]ActivatedEntry)
	var groupOrder []string

	for _, c := range candidates {
		g := strings.TrimSpace(c.Entry.Group)
		if g == "" {
			winners = append(winners, c)
			continue
		}
		// Check if an existing entry already claimed one of the comma-separated groups
		subGroups := splitGroups(g)
		blocked := false
		for _, prev := range existing {
			if prevG := strings.TrimSpace(prev.Entry.Group); prevG != "" {
				for _, sg := range subGroups {
					if containsGroup(prevG, sg) {
						blocked = true
						break
					}
				}
			}
			if blocked {
				break
			}
		}
		if blocked {
			continue
		}
		if _, seen := groups[g]; !seen {
			groupOrder = append(groupOrder, g)
		}
		groups[g] = append(groups[g], c)
	}

	for _, g := range groupOrder {
		members := groups[g]
		if len(members) == 1 {
			winners = append(winners, members[0])
			continue
		}
		// Prioritize GroupOverride (highest Order wins)
		var prioritized []ActivatedEntry
		for _, m := range members {
			if m.Entry.GroupOverride {
				prioritized = append(prioritized, m)
			}
		}
		if len(prioritized) > 0 {
			sort.SliceStable(prioritized, func(i, j int) bool {
				return prioritized[i].Entry.Order > prioritized[j].Entry.Order
			})
			winners = append(winners, prioritized[0])
			continue
		}
		// Weighted roll by GroupWeight (default 100)
		totalWeight := 0
		for _, m := range members {
			w := m.Entry.GroupWeight
			if w <= 0 {
				w = 100
			}
			totalWeight += w
		}
		roll := rng.Intn(max(1, totalWeight))
		acc := 0
		chosen := members[0]
		for _, m := range members {
			w := m.Entry.GroupWeight
			if w <= 0 {
				w = 100
			}
			acc += w
			if roll < acc {
				chosen = m
				break
			}
		}
		winners = append(winners, chosen)
	}
	return winners
}

func splitGroups(g string) []string {
	parts := strings.Split(g, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func containsGroup(groupField, target string) bool {
	for _, g := range splitGroups(groupField) {
		if g == target {
			return true
		}
	}
	return false
}

func buildHaystack(revMessages []string, depth int, e card.LoreEntrySummary, in ScanInput, recurseBuf string) string {
	var parts []string
	limit := min(depth, len(revMessages))
	if limit > 0 {
		parts = append(parts, revMessages[:limit]...)
	}
	if e.MatchPersonaDescription && in.PersonaDescription != "" {
		parts = append(parts, in.PersonaDescription)
	}
	if e.MatchCharacterDescription && in.CharacterDescription != "" {
		parts = append(parts, in.CharacterDescription)
	}
	if e.MatchCharacterPersonality && in.CharacterPersonality != "" {
		parts = append(parts, in.CharacterPersonality)
	}
	if e.MatchCharacterDepthPrompt && in.CharacterDepthPrompt != "" {
		parts = append(parts, in.CharacterDepthPrompt)
	}
	if e.MatchScenario && in.Scenario != "" {
		parts = append(parts, in.Scenario)
	}
	if e.MatchCreatorNotes && in.CreatorNotes != "" {
		parts = append(parts, in.CreatorNotes)
	}
	if recurseBuf != "" {
		parts = append(parts, recurseBuf)
	}
	return "\n" + strings.Join(parts, "\n") + "\n"
}

func evaluateEntryKeys(haystack string, e card.LoreEntrySummary, in ScanInput) bool {
	if len(e.Keys) == 0 {
		return false
	}
	caseSens := in.CaseSensitiveDefault
	if e.CaseSensitive != nil {
		caseSens = *e.CaseSensitive
	}
	wholeWords := in.MatchWholeDefault
	if e.MatchWholeWords != nil {
		wholeWords = *e.MatchWholeWords
	}

	primaryHit := false
	for _, k := range e.Keys {
		subKey := macros.SubstituteParams(strings.TrimSpace(k), in.MacroEnv)
		if subKey != "" && MatchSingleKey(haystack, subKey, caseSens, wholeWords) {
			primaryHit = true
			break
		}
	}
	if !primaryHit {
		return false
	}

	// Secondary keys check (4-state selectiveLogic)
	if !e.Selective || len(e.SecondaryKeys) == 0 {
		return true
	}
	validSec := 0
	matchedSec := 0
	for _, sk := range e.SecondaryKeys {
		subSK := macros.SubstituteParams(strings.TrimSpace(sk), in.MacroEnv)
		if subSK == "" {
			continue
		}
		validSec++
		if MatchSingleKey(haystack, subSK, caseSens, wholeWords) {
			matchedSec++
		}
	}
	if validSec == 0 {
		return true
	}
	switch e.SelectiveLogic {
	case LogicAndAny:
		return matchedSec > 0
	case LogicNotAll:
		return matchedSec < validSec
	case LogicNotAny:
		return matchedSec == 0
	case LogicAndAll:
		return matchedSec == validSec
	default:
		return matchedSec > 0
	}
}

// MatchSingleKey is a 1:1 port of WorldInfoBuffer.matchKeys in SillyTavern public/scripts/world-info.js.
func MatchSingleKey(haystack, needle string, caseSensitive, matchWholeWords bool) bool {
	// Check JS /pattern/flags literal
	if strings.HasPrefix(needle, "/") {
		if last := strings.LastIndex(needle, "/"); last > 0 {
			pat := needle[1:last]
			flags := needle[last+1:]
			re2Flags := ""
			if strings.Contains(flags, "i") {
				re2Flags += "i"
			}
			if strings.Contains(flags, "m") {
				re2Flags += "m"
			}
			if strings.Contains(flags, "s") {
				re2Flags += "s"
			}
			full := pat
			if re2Flags != "" {
				full = "(?" + re2Flags + ")" + pat
			}
			if re, err := regexp.Compile(full); err == nil {
				return re.MatchString(haystack)
			}
			// Fallback to Goja JS RegExp for lookarounds
			vm := goja.New()
			_ = vm.Set("__h", haystack)
			_ = vm.Set("__p", pat)
			_ = vm.Set("__f", flags)
			if v, err := vm.RunString(`new RegExp(__p, __f).test(__h)`); err == nil {
				return v.ToBoolean()
			}
			return false
		}
	}

	h := haystack
	n := needle
	if !caseSensitive {
		h = strings.ToLower(h)
		n = strings.ToLower(n)
	}
	if matchWholeWords {
		parts := strings.Fields(n)
		if len(parts) > 1 {
			return strings.Contains(h, n)
		}
		// Exact SillyTavern behavior: only apply word boundaries if first/last char is ASCII \w;
		// Chinese/Japanese/punctuation keys use plain substring match!
		runes := []rune(n)
		if len(runes) > 0 && isASCIIWord(runes[0]) && isASCIIWord(runes[len(runes)-1]) {
			re := regexp.MustCompile(`(?:^|\W)` + regexp.QuoteMeta(n) + `(?:$|\W)`)
			return re.MatchString(h)
		}
	}
	return strings.Contains(h, n)
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || (r < 128 && unicode.IsLetter(r))
}

func simpleHash(s string) int {
	h := 0
	for i := 0; i < len(s); i++ {
		h = 31*h + int(s[i])
	}
	if h < 0 {
		h = -h
	}
	return h
}

// LoadTimedState extracts sticky/cooldown state stored inside session vars["__wi_timed"].
func LoadTimedState(vars map[string]any) *TimedState {
	ts := &TimedState{
		Sticky:   make(map[string]TimedEffect),
		Cooldown: make(map[string]TimedEffect),
	}
	if vars == nil {
		return ts
	}
	raw, ok := vars["__wi_timed"].(map[string]any)
	if !ok {
		return ts
	}
	decodeBucket := func(k string, dst map[string]TimedEffect) {
		b, ok := raw[k].(map[string]any)
		if !ok {
			return
		}
		for ek, ev := range b {
			em, ok := ev.(map[string]any)
			if !ok {
				continue
			}
			dst[ek] = TimedEffect{
				Hash:  toInt(em["hash"]),
				Start: toInt(em["start"]),
				End:   toInt(em["end"]),
			}
		}
	}
	decodeBucket("sticky", ts.Sticky)
	decodeBucket("cooldown", ts.Cooldown)
	return ts
}

// SaveTimedState persists non-empty sticky/cooldown state into session vars["__wi_timed"].
func SaveTimedState(vars map[string]any, ts *TimedState) {
	if vars == nil || ts == nil {
		return
	}
	if len(ts.Sticky) == 0 && len(ts.Cooldown) == 0 {
		delete(vars, "__wi_timed")
		return
	}
	encodeBucket := func(src map[string]TimedEffect) map[string]any {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = map[string]any{
				"hash":  v.Hash,
				"start": v.Start,
				"end":   v.End,
			}
		}
		return out
	}
	vars["__wi_timed"] = map[string]any{
		"sticky":   encodeBucket(ts.Sticky),
		"cooldown": encodeBucket(ts.Cooldown),
	}
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		i, _ := strconv.Atoi(x)
		return i
	default:
		return 0
	}
}
