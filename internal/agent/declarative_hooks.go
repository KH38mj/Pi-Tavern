package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

type hookEvalInput struct {
	SessionID    string
	CardID       string
	WorkspaceDir string
	RuntimeMode  string // "direct" | "pi_rpc"
	TurnDepth    int
	LastUserMsg  string
	Vars         map[string]any
	MacroEnv     *macros.Env
	PriorTurns   []store.Turn
	Ephemeral    bool
	Scratch      bool
	StrictView   bool
	SingleBatch  bool
}

type hookEvalResult struct {
	TailRequired         []string
	TailOptional         []string
	MaxTokens            *int
	Stop                 []string
	AppliedFiles         []string
	AppliedRules         []string
	OptionalAppliedRules []string
	Skipped              []string
	Rejected             []string
	TotalBytes           int
	CappedEntries        int
}

// dropOptionalAppliedRules forgets optional-injection rule history when budget
// reduction or request rewriting drops that optional tail from the request.
func (r *hookEvalResult) dropOptionalAppliedRules() {
	if len(r.OptionalAppliedRules) == 0 {
		return
	}
	drop := make(map[string]struct{}, len(r.OptionalAppliedRules))
	for _, id := range r.OptionalAppliedRules {
		drop[id] = struct{}{}
	}
	kept := r.AppliedRules[:0]
	for _, id := range r.AppliedRules {
		if _, ok := drop[id]; !ok {
			kept = append(kept, id)
		}
	}
	r.AppliedRules = kept
	r.OptionalAppliedRules = nil
}

func (r *hookEvalResult) hasActivity() bool {
	return len(r.AppliedFiles) > 0 || len(r.AppliedRules) > 0 || len(r.Skipped) > 0 || len(r.Rejected) > 0
}

func (r *hookEvalResult) buildTrace(phase string) TraceRecord {
	var parts []string
	if len(r.AppliedFiles) > 0 {
		parts = append(parts, fmt.Sprintf("文件 %d 个", len(r.AppliedFiles)))
	}
	if len(r.AppliedRules) > 0 {
		parts = append(parts, fmt.Sprintf("规则 %d 条", len(r.AppliedRules)))
	}
	if r.TotalBytes > 0 {
		parts = append(parts, fmt.Sprintf("%d 字节", r.TotalBytes))
	}
	if len(r.Skipped) > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d", len(r.Skipped)))
	}
	if len(r.Rejected) > 0 {
		parts = append(parts, fmt.Sprintf("拒绝 %d", len(r.Rejected)))
	}
	title := "声明式钩子"
	if phase != "" {
		title += "（" + phase + "）"
	}
	if len(parts) > 0 {
		title += " · " + strings.Join(parts, "，")
	}
	var detail strings.Builder
	if len(r.AppliedFiles) > 0 {
		fmt.Fprintf(&detail, "applied_files: %s\n", strings.Join(r.AppliedFiles, ", "))
	}
	if len(r.AppliedRules) > 0 {
		fmt.Fprintf(&detail, "applied_rules: %s\n", strings.Join(r.AppliedRules, ", "))
	}
	if r.MaxTokens != nil {
		fmt.Fprintf(&detail, "sampling.maxTokens: %d\n", *r.MaxTokens)
	}
	if len(r.Stop) > 0 {
		fmt.Fprintf(&detail, "sampling.stop: %s\n", strings.Join(r.Stop, ", "))
	}
	if len(r.Skipped) > 0 {
		fmt.Fprintf(&detail, "skipped: %s\n", strings.Join(r.Skipped, "; "))
	}
	if len(r.Rejected) > 0 {
		fmt.Fprintf(&detail, "rejected: %s\n", strings.Join(r.Rejected, "; "))
	}
	fmt.Fprintf(&detail, "injected_bytes: %d", r.TotalBytes)
	return TraceRecord{
		ToolName: "declarative_hooks",
		Title:    title,
		Detail:   strings.TrimSpace(detail.String()),
	}
}

// loadCardWorkspaceHooks loads data/cards/<cardId>/workspace/hooks.json safely.
// Returns (workspaceDir, config, loadErr). If no hooks.json exists, returns (dir, nil, nil).
func loadCardWorkspaceHooks(dataDir, cardID string) (string, *card.HooksConfig, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(cardID) == "" || cardID == store.ScratchCardID {
		return "", nil, nil
	}
	workspaceDir, _, err := workspace.CardWorkspaceRoot(dataDir, cardID)
	if err != nil {
		return "", nil, err
	}
	cfg, err := card.LoadHooksManifest(workspaceDir, "hooks.json", card.HookSourceWorkspace)
	if err != nil {
		return workspaceDir, nil, err
	}
	return workspaceDir, cfg, nil
}

// evaluatePreSendHooks evaluates card workspace hooks and preset hooks across the
// three pre-send lifecycle points (before_prompt_assemble, after_worldinfo, before_send)
// in deterministic order so Direct HTTP and Pi RPC consume identical tail context
// and sampling overrides.
func evaluatePreSendHooks(in hookEvalInput, wsHooks *card.HooksConfig, presetHooks *card.HooksConfig) hookEvalResult {
	var res hookEvalResult
	if in.StrictView || in.SingleBatch || in.Scratch {
		return res
	}
	if wsHooks == nil && presetHooks == nil {
		return res
	}

	budgetRemaining := card.HardMaxTotalInjectBytes
	history := extractHookRuleHistory(in.PriorTurns)
	currentAssistantIdx := countAssistantTurns(in.PriorTurns)

	// 1. Static sessionStart workspace injections (before_prompt_assemble).
	if wsHooks != nil && wsHooks.SessionStart != nil && strings.TrimSpace(in.WorkspaceDir) != "" {
		policy := wsHooks.EffectiveWorkspacePolicy()
		for _, relPath := range wsHooks.SessionStart.InjectFiles {
			content, truncated, err := card.ReadWorkspaceFile(in.WorkspaceDir, relPath, policy)
			if err != nil {
				res.Rejected = append(res.Rejected, fmt.Sprintf("sessionStart.injectFiles(%s): %v", relPath, err))
				continue
			}
			block := formatWorkspaceHookBlock(relPath, content, truncated)
			if block == "" {
				res.Skipped = append(res.Skipped, fmt.Sprintf("sessionStart.injectFiles(%s): empty", relPath))
				continue
			}
			clipped, ok := consumeHookBudget(&budgetRemaining, block)
			if !ok {
				res.CappedEntries++
				res.Skipped = append(res.Skipped, fmt.Sprintf("sessionStart.injectFiles(%s): over total byte budget", relPath))
				continue
			}
			if len(clipped) < len(block) {
				res.CappedEntries++
			}
			res.TailRequired = append(res.TailRequired, clipped)
			res.AppliedFiles = append(res.AppliedFiles, relPath)
			res.TotalBytes += len(clipped)
		}
		for _, spec := range wsHooks.SessionStart.InjectTailLines {
			content, truncated, err := card.ReadWorkspaceTailLines(in.WorkspaceDir, spec.Path, spec.Lines, policy)
			if err != nil {
				res.Rejected = append(res.Rejected, fmt.Sprintf("sessionStart.injectTailLines(%s): %v", spec.Path, err))
				continue
			}
			block := formatWorkspaceHookBlock(fmt.Sprintf("%s (tail %d)", spec.Path, spec.Lines), content, truncated)
			if block == "" {
				res.Skipped = append(res.Skipped, fmt.Sprintf("sessionStart.injectTailLines(%s): empty", spec.Path))
				continue
			}
			clipped, ok := consumeHookBudget(&budgetRemaining, block)
			if !ok {
				res.CappedEntries++
				res.Skipped = append(res.Skipped, fmt.Sprintf("sessionStart.injectTailLines(%s): over total byte budget", spec.Path))
				continue
			}
			if len(clipped) < len(block) {
				res.CappedEntries++
			}
			res.TailOptional = append(res.TailOptional, clipped)
			res.AppliedFiles = append(res.AppliedFiles, fmt.Sprintf("%s#tail:%d", spec.Path, spec.Lines))
			res.TotalBytes += len(clipped)
		}
	}

	// 2. Conditional declarative rules in deterministic lifecycle order.
	lifecycles := []string{
		card.HookLifecycleBeforePromptAssemble,
		card.HookLifecycleAfterWorldInfo,
		card.HookLifecycleBeforeSend,
	}
	evalSource := func(prefix string, cfg *card.HooksConfig, allowWorkspaceFiles bool, lifecycle string) {
		if cfg == nil || len(cfg.Rules) == 0 {
			return
		}
		policy := cfg.EffectiveWorkspacePolicy()
		for idx, rule := range cfg.Rules {
			if rule.EffectiveLifecycle() != lifecycle {
				continue
			}
			ruleID := prefix + ":" + rule.EffectiveID(idx)
			if !rule.IsEnabled() {
				res.Skipped = append(res.Skipped, ruleID+": disabled")
				continue
			}
			matched, skipReason := matchHookCondition(rule.When, ruleID, in, history, currentAssistantIdx)
			if !matched {
				if skipReason != "" {
					res.Skipped = append(res.Skipped, ruleID+": "+skipReason)
				}
				continue
			}
			if rule.Inject != nil {
				var rendered string
				if strings.TrimSpace(rule.Inject.File) != "" {
					if !allowWorkspaceFiles || strings.TrimSpace(in.WorkspaceDir) == "" {
						res.Rejected = append(res.Rejected, ruleID+": filesystem reads forbidden for preset hooks")
						continue
					}
					var (
						content   string
						truncated bool
						err       error
					)
					if rule.Inject.TailLines > 0 {
						content, truncated, err = card.ReadWorkspaceTailLines(in.WorkspaceDir, rule.Inject.File, rule.Inject.TailLines, policy)
					} else {
						content, truncated, err = card.ReadWorkspaceFile(in.WorkspaceDir, rule.Inject.File, policy)
					}
					if err != nil {
						res.Rejected = append(res.Rejected, fmt.Sprintf("%s(%s): %v", ruleID, rule.Inject.File, err))
						continue
					}
					rendered = formatWorkspaceHookBlock(rule.Inject.File, content, truncated)
					if rendered != "" {
						res.AppliedFiles = append(res.AppliedFiles, rule.Inject.File)
					}
				} else {
					rendered = renderHookTemplate(rule.Inject.Content, in.MacroEnv)
				}
				rendered = strings.TrimSpace(rendered)
				if rendered != "" {
					clipped, ok := consumeHookBudget(&budgetRemaining, rendered)
					if !ok {
						res.CappedEntries++
						res.Skipped = append(res.Skipped, ruleID+": over total byte budget")
						continue
					}
					optionalTruncated := false
					if len(clipped) < len(rendered) {
						res.CappedEntries++
						optionalTruncated = rule.Inject.Slot == card.HookSlotTailOptional
					}
					switch rule.Inject.Slot {
					case card.HookSlotTailRequired:
						res.TailRequired = append(res.TailRequired, clipped)
					case card.HookSlotTailOptional:
						res.TailOptional = append(res.TailOptional, clipped)
					default:
						res.Rejected = append(res.Rejected, ruleID+": unsupported slot "+rule.Inject.Slot)
						continue
					}
					res.TotalBytes += len(clipped)
					if optionalTruncated {
						// A clipped optional injection never consumes once/cooldown history.
						if rule.Sampling != nil {
							applyHookSamplingRule(rule.Sampling, &res)
						}
						continue
					}
				}
			}
			if rule.Sampling != nil {
				applyHookSamplingRule(rule.Sampling, &res)
			}
			res.AppliedRules = append(res.AppliedRules, ruleID)
			if rule.Inject != nil && rule.Inject.Slot == card.HookSlotTailOptional {
				res.OptionalAppliedRules = append(res.OptionalAppliedRules, ruleID)
			}
		}
	}

	for _, lc := range lifecycles {
		evalSource("workspace", wsHooks, true, lc)
		evalSource("preset", presetHooks, false, lc)
	}
	return res
}

// evaluateAfterResponseHooks runs pure read-only after_response declarative rules
// and returns diagnostic traces plus fired rule IDs so once/cooldown history stays
// consistent on later turns without mutating session state directly.
func evaluateAfterResponseHooks(in hookEvalInput, wsHooks *card.HooksConfig, presetHooks *card.HooksConfig, finalText string) ([]TraceRecord, []string) {
	if in.StrictView || in.SingleBatch || in.Scratch {
		return nil, nil
	}
	if wsHooks == nil && presetHooks == nil {
		return nil, nil
	}
	history := extractHookRuleHistory(in.PriorTurns)
	currentAssistantIdx := countAssistantTurns(in.PriorTurns)
	var notes []string
	var applied []string

	evalSource := func(prefix string, cfg *card.HooksConfig) {
		if cfg == nil {
			return
		}
		for idx, rule := range cfg.Rules {
			if rule.EffectiveLifecycle() != card.HookLifecycleAfterResponse {
				continue
			}
			ruleID := prefix + ":" + rule.EffectiveID(idx)
			if !rule.IsEnabled() {
				continue
			}
			matched, _ := matchHookCondition(rule.When, ruleID, in, history, currentAssistantIdx)
			if !matched {
				continue
			}
			// A rule with no rendered action (empty or blank traceNote) is a no-op:
			// it must not emit a trace, count as fired, or burn once/cooldown history.
			if rule.AfterResponse == nil || strings.TrimSpace(rule.AfterResponse.TraceNote) == "" {
				continue
			}
			note := strings.TrimSpace(renderHookTemplate(rule.AfterResponse.TraceNote, in.MacroEnv))
			if note == "" {
				continue
			}
			if len(note) > card.HardMaxTraceNoteBytes {
				note = truncateUTF8(note, card.HardMaxTraceNoteBytes)
			}
			applied = append(applied, ruleID)
			notes = append(notes, ruleID+": "+note)
		}
	}
	evalSource("workspace", wsHooks)
	evalSource("preset", presetHooks)
	if len(applied) == 0 {
		return nil, nil
	}
	var det strings.Builder
	fmt.Fprintf(&det, "applied_rules: %s\nresponse_bytes: %d", strings.Join(applied, ", "), len(finalText))
	if len(notes) > 0 {
		fmt.Fprintf(&det, "\nnotes:\n- %s", strings.Join(notes, "\n- "))
	}
	return []TraceRecord{{
		ToolName: "declarative_hooks",
		Title:    fmt.Sprintf("声明式钩子（after_response） · 命中 %d 条规则", len(applied)),
		Detail:   det.String(),
	}}, applied
}

func applyHookSamplingRule(s *card.HookSamplingOverride, res *hookEvalResult) {
	if s == nil || res == nil {
		return
	}
	if s.MaxTokens != nil && *s.MaxTokens > 0 {
		v := min(*s.MaxTokens, card.HardMaxSamplingTokens)
		res.MaxTokens = &v
	}
	for _, stop := range s.Stop {
		if strings.TrimSpace(stop) == "" || slices.Contains(res.Stop, stop) {
			continue
		}
		if len(res.Stop) < card.HardMaxStopStrings {
			res.Stop = append(res.Stop, stop)
		}
	}
}

func applyHookSamplingOverrides(cfg *store.AppSettings, res hookEvalResult) {
	if cfg == nil || (res.MaxTokens == nil && len(res.Stop) == 0) {
		return
	}
	var samplingCopy card.PresetSampling
	if cfg.Sampling != nil {
		samplingCopy = *cfg.Sampling
		samplingCopy.Stop = append([]string(nil), cfg.Sampling.Stop...)
	}
	if res.MaxTokens != nil && *res.MaxTokens > 0 {
		v := *res.MaxTokens
		samplingCopy.MaxTokens = &v
	}
	for _, s := range res.Stop {
		if strings.TrimSpace(s) != "" && !slices.Contains(samplingCopy.Stop, s) {
			samplingCopy.Stop = append(samplingCopy.Stop, s)
		}
	}
	cfg.Sampling = &samplingCopy
}

func formatWorkspaceHookBlock(label, content string, truncated bool) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	suffix := ""
	if truncated {
		suffix = "\n[truncated by workspace policy]"
	}
	return fmt.Sprintf("<workspace_hook file=%q>\n%s%s\n</workspace_hook>", label, trimmed, suffix)
}

func consumeHookBudget(remaining *int, text string) (string, bool) {
	if *remaining <= 0 {
		return "", false
	}
	if len(text) <= *remaining {
		*remaining -= len(text)
		return text, true
	}
	// Truncate cleanly on a UTF-8 rune boundary when partially exceeding budget.
	cut := truncateUTF8(text, *remaining)
	if strings.TrimSpace(cut) == "" {
		return "", false
	}
	*remaining = 0
	return cut, true
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for cut < len(s) {
		_, size := utf8.DecodeRuneInString(s[cut:])
		if cut+size > maxBytes {
			break
		}
		cut += size
	}
	return s[:cut]
}

func cloneHookVars(vars map[string]any) map[string]any {
	if vars == nil {
		return nil
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		out[k] = cloneHookValue(v)
	}
	return out
}

func cloneHookValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = cloneHookValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = cloneHookValue(vv)
		}
		return out
	default:
		return v
	}
}

func renderHookTemplate(tmpl string, env *macros.Env) string {
	if env == nil {
		return truncateUTF8(tmpl, card.HardMaxTemplateBytes)
	}
	// Clone Env with deep-copied Vars/GlobalVars and an isolated PRNG: macro
	// writes such as {{setvar::stat_data.hp::0}} mutate nested maps in place
	// and {{roll}}/{{random}} must never advance the shared turn RNG.
	envCopy := *env
	envCopy.Vars = cloneHookVars(env.Vars)
	envCopy.GlobalVars = cloneHookVars(env.GlobalVars)
	envCopy.RNG = macros.DeterministicRNG(env.ChatID, env.ModelName, env.CharName, "declarative_hook", tmpl)
	envCopy.VarsChanged = false
	out := macros.SubstituteParams(tmpl, &envCopy)
	if len(out) > card.HardMaxTemplateBytes {
		out = truncateUTF8(out, card.HardMaxTemplateBytes)
	}
	return out
}

type hookRuleHistory struct {
	lastFiredAt map[string]int // ruleID -> 0-based assistant turn index
}

func countAssistantTurns(turns []store.Turn) int {
	n := 0
	for _, t := range turns {
		if t.Role == "assistant" {
			n++
		}
	}
	return n
}

func extractHookRuleHistory(turns []store.Turn) hookRuleHistory {
	h := hookRuleHistory{lastFiredAt: map[string]int{}}
	assistantIdx := 0
	for _, t := range turns {
		if t.Role != "assistant" {
			continue
		}
		if t.StateJSON != "" {
			var st store.TurnState
			if json.Unmarshal([]byte(t.StateJSON), &st) == nil {
				for _, id := range st.AppliedHookRules {
					if trimmed := strings.TrimSpace(id); trimmed != "" {
						h.lastFiredAt[trimmed] = assistantIdx
					}
				}
			}
		}
		assistantIdx++
	}
	return h
}

func matchHookCondition(cond *card.HookCondition, ruleID string, in hookEvalInput, history hookRuleHistory, currentAssistantIdx int) (bool, string) {
	if cond == nil {
		return true, ""
	}
	if cond.MinTurn != nil && in.TurnDepth < *cond.MinTurn {
		return false, fmt.Sprintf("turnDepth %d < minTurn %d", in.TurnDepth, *cond.MinTurn)
	}
	if cond.MaxTurn != nil && in.TurnDepth > *cond.MaxTurn {
		return false, fmt.Sprintf("turnDepth %d > maxTurn %d", in.TurnDepth, *cond.MaxTurn)
	}
	if cond.TurnMod != nil && *cond.TurnMod > 0 && in.TurnDepth%*cond.TurnMod != 0 {
		return false, fmt.Sprintf("turnDepth %d mod %d != 0", in.TurnDepth, *cond.TurnMod)
	}
	if rt := strings.TrimSpace(cond.Runtime); rt != "" && rt != in.RuntimeMode {
		return false, fmt.Sprintf("runtime %q != %q", in.RuntimeMode, rt)
	}
	if cond.Once {
		if _, fired := history.lastFiredAt[ruleID]; fired {
			return false, "already fired (once)"
		}
	}
	if cond.CooldownTurns > 0 {
		if lastIdx, fired := history.lastFiredAt[ruleID]; fired {
			delta := currentAssistantIdx - lastIdx
			if delta <= cond.CooldownTurns {
				return false, fmt.Sprintf("cooldown (%d/%d)", delta, cond.CooldownTurns)
			}
		}
	}
	if cond.UserMessageContains != "" {
		if !strings.Contains(strings.ToLower(in.LastUserMsg), strings.ToLower(cond.UserMessageContains)) {
			return false, "userMessageContains not matched"
		}
	}
	if cond.UserMessageRegex != "" {
		rx, err := regexp.Compile(cond.UserMessageRegex)
		if err != nil || !rx.MatchString(in.LastUserMsg) {
			return false, "userMessageRegex not matched"
		}
	}
	for _, vp := range cond.Vars {
		if !evalVarPredicate(in.Vars, vp) {
			return false, fmt.Sprintf("var %s %s not matched", vp.Key, vp.Op)
		}
	}
	return true, ""
}

func lookupVarPath(vars map[string]any, key string) (any, bool) {
	if vars == nil || key == "" {
		return nil, false
	}
	if val, ok := vars[key]; ok {
		return val, true
	}
	parts := strings.Split(key, ".")
	var cur any = vars
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[p]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func evalVarPredicate(vars map[string]any, vp card.HookVarPredicate) bool {
	val, exists := lookupVarPath(vars, vp.Key)
	switch vp.Op {
	case "exists":
		return exists && val != nil
	case "not_exists":
		return !exists || val == nil
	case "eq":
		if !exists {
			return false
		}
		return valuesEqual(val, vp.Value)
	case "neq":
		if !exists {
			return true
		}
		return !valuesEqual(val, vp.Value)
	case "contains":
		if !exists || val == nil {
			return false
		}
		return strings.Contains(strings.ToLower(fmt.Sprint(val)), strings.ToLower(fmt.Sprint(vp.Value)))
	case "gt", "gte", "lt", "lte":
		if !exists {
			return false
		}
		a, okA := toFloat64(val)
		b, okB := toFloat64(vp.Value)
		if !okA || !okB {
			return false
		}
		switch vp.Op {
		case "gt":
			return a > b
		case "gte":
			return a >= b
		case "lt":
			return a < b
		case "lte":
			return a <= b
		}
	}
	return false
}

func valuesEqual(a, b any) bool {
	if fa, okA := toFloat64(a); okA {
		if fb, okB := toFloat64(b); okB {
			return math.Abs(fa-fb) < 1e-9
		}
	}
	if ba, okA := a.(bool); okA {
		if bb, okB := b.(bool); okB {
			return ba == bb
		}
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
