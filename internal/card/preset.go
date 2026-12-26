package card

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// PresetEntry represents one ordered non-marker prompt block inside a SillyTavern preset.
type PresetEntry struct {
	Identifier        string `json:"identifier"`
	Name              string `json:"name"`
	Role              string `json:"role"`     // "system" | "user" | "assistant"
	Position          string `json:"position"` // "pre" (before chatHistory) | "post" (after chatHistory / in-chat depth)
	Enabled           bool   `json:"enabled"`
	InjectionPosition int    `json:"injectionPosition,omitempty"`
	InjectionDepth    int    `json:"injectionDepth,omitempty"`
	Content           string `json:"content"`
	CharCount         int    `json:"charCount"`
}

// PresetSampling carries the model sampling parameters found in a SillyTavern
// preset. Pointers preserve whether a value was explicitly present so absent
// fields never override the user's own endpoint defaults.
type PresetSampling struct {
	TopP              *float64 `json:"topP,omitempty"`
	TopK              *int     `json:"topK,omitempty"`
	MinP              *float64 `json:"minP,omitempty"`
	MaxTokens         *int     `json:"maxTokens,omitempty"`
	FrequencyPenalty  *float64 `json:"frequencyPenalty,omitempty"`
	PresencePenalty   *float64 `json:"presencePenalty,omitempty"`
	RepetitionPenalty *float64 `json:"repetitionPenalty,omitempty"`
	Stop              []string `json:"stop,omitempty"`
	Seed              *int64   `json:"seed,omitempty"`
}

// PresetCompatibility records honest mapping gaps for a parsed preset so the
// workbench can show what is applied and what has not been ported yet.
type PresetCompatibility struct {
	SamplingMapped           []string           `json:"samplingMapped,omitempty"`
	SamplingWarnings         []string           `json:"samplingWarnings,omitempty"`
	ScriptWarnings           []string           `json:"scriptWarnings,omitempty"`
	ScriptDiagnostics        []ScriptDiagnostic `json:"scriptDiagnostics,omitempty"`
	DeclarativeHooksCount    int                `json:"declarativeHooksCount,omitempty"`
	DeclarativeHooksStatus   string             `json:"declarativeHooksStatus,omitempty"`
	DeclarativeHooksWarnings []string           `json:"declarativeHooksWarnings,omitempty"`
}

// ParsedPreset holds the full topology of a SillyTavern Chat Completion preset:
// - active slot `character_id == 100001` order,
// - pre-history static blocks vs post-history role-preserving blocks (prefill / jailbreak tail),
// - dual-channel preset regex scripts (`extensions.regex_scripts` + `extensions.SPreset.RegexBinding.regexes`),
// - request-script detection badge (`SPreset.FinalRequestProcessing`, `tavern_helper`, `LittleWhiteBox`).
// PresetScripts holds executable preset script bodies extracted from extensions.SPreset.
type PresetToolBinding struct {
	UUID        string `json:"uuid,omitempty"`
	Name        string `json:"name,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	Code        string `json:"code"`
}

type PresetChatSquash struct {
	Enabled                  bool   `json:"enabled"`
	SeparateChatHistory      bool   `json:"separateChatHistory,omitempty"`
	ParseClewd               bool   `json:"parseClewd,omitempty"`
	Role                     string `json:"role,omitempty"`
	StopString               string `json:"stopString,omitempty"`
	UserPrefix               string `json:"userPrefix,omitempty"`
	UserSuffix               string `json:"userSuffix,omitempty"`
	CharPrefix               string `json:"charPrefix,omitempty"`
	CharSuffix               string `json:"charSuffix,omitempty"`
	PrefixSystem             string `json:"prefixSystem,omitempty"`
	SuffixSystem             string `json:"suffixSystem,omitempty"`
	EnableSquashedSeparator  bool   `json:"enableSquashedSeparator,omitempty"`
	SquashedSeparatorRegex   bool   `json:"squashedSeparatorRegex,omitempty"`
	SquashedSeparatorString  string `json:"squashedSeparatorString,omitempty"`
	SquashedPostScriptEnable bool   `json:"squashedPostScriptEnable,omitempty"`
	SquashedPostScript       string `json:"squashedPostScript,omitempty"`
	UserRoleSystem           bool   `json:"userRoleSystem,omitempty"`
	EnableStopString         bool   `json:"enableStopString,omitempty"`
}

type PresetInjectedToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type PresetInjectedToolResult struct {
	ToolCallID string `json:"toolCallId"`
	Name       string `json:"name,omitempty"`
	Content    string `json:"content,omitempty"`
	IsError    bool   `json:"isError,omitempty"`
}

type PresetMessageInjection struct {
	Enabled     bool                       `json:"enabled"`
	Reasoning   string                     `json:"reasoning,omitempty"`
	ToolCalls   []PresetInjectedToolCall   `json:"toolCalls,omitempty"`
	ToolResults []PresetInjectedToolResult `json:"toolResults,omitempty"`
}

type PresetScripts struct {
	OutputPreprocessing     string                     `json:"outputPreprocessing,omitempty"`
	OutputToolCallFormatter string                     `json:"outputToolCallFormatter,omitempty"`
	ConsumeToolCalls        bool                       `json:"consumeToolCalls,omitempty"`
	FinalRequestProcessing  string                     `json:"finalRequestProcessing,omitempty"`
	ToolBindings            []PresetToolBinding        `json:"toolBindings,omitempty"`
	ChatSquash              *PresetChatSquash          `json:"chatSquash,omitempty"`
	MessageInjections       []PresetMessageInjection   `json:"messageInjections,omitempty"`
	TavernHelperScripts     []PresetTavernHelperScript `json:"tavernHelperScripts,omitempty"`
	DeclarativeHooks        *HooksConfig               `json:"declarativeHooks,omitempty"`
}

type PresetTavernHelperScript struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Enabled bool   `json:"enabled"`
	Content string `json:"content,omitempty"`
}

type ParsedPreset struct {
	Name             string              `json:"name"`
	Builtin          bool                `json:"builtin,omitempty"`
	Description      string              `json:"description,omitempty"`
	Temperature      float64             `json:"temperature"`
	StylePrompt      string              `json:"stylePrompt"` // Rendered Pre-History enabled blocks for backward compatibility
	Entries          []PresetEntry       `json:"entries"`
	RegexScripts     []RegexRule         `json:"regexScripts,omitempty"`
	HasRequestScript bool                `json:"hasRequestScript,omitempty"`
	ScriptHint       string              `json:"scriptHint,omitempty"`
	Sampling         PresetSampling      `json:"sampling,omitempty"`
	Compatibility    PresetCompatibility `json:"compatibility,omitempty"`
	Scripts          PresetScripts       `json:"scripts,omitempty"`
	Hooks            *HooksConfig        `json:"hooks,omitempty"`
	PromptCount      int                 `json:"promptCount"`
}

var presetBuiltinMarkers = map[string]bool{
	"main":               true,
	"nsfw":               true,
	"jailbreak":          true,
	"enhanceDefinitions": true,
	"worldInfoBefore":    true,
	"worldInfoAfter":     true,
	"charDescription":    true,
	"charPersonality":    true,
	"scenario":           true,
	"personaDescription": true,
	"dialogueExamples":   true,
	"chatHistory":        true,
	"agentSystemPrompt":  true,
	"agentTask":          true,
	"agentResults":       true,
}

type rawSTPresetPrompt struct {
	Identifier        string `json:"identifier"`
	Name              string `json:"name"`
	Role              string `json:"role"`
	Content           string `json:"content"`
	Marker            bool   `json:"marker"`
	SystemPrompt      bool   `json:"system_prompt"`
	Enabled           *bool  `json:"enabled"`
	InjectionPosition int    `json:"injection_position"`
	InjectionDepth    int    `json:"injection_depth"`
}

// ParsePresetBytes parses a SillyTavern OpenAI/Claude/Gemini Chat Completion preset JSON
// without destructive keyword guessing, preserving exact `100001` order, Pre/Post chatHistory split,
// role-preserving post-history blocks, and dual-channel preset regex scripts.
func ParsePresetBytes(raw []byte, fallbackName string) (*ParsedPreset, error) {
	var top any
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	obj, ok := top.(map[string]any)
	if !ok {
		return nil, errors.New("该 JSON 是数组格式（可能是导出的正则列表），不是酒馆预设文件")
	}
	if _, hasEntries := obj["entries"]; hasEntries && obj["prompts"] == nil {
		return nil, errors.New("该文件是独立世界书 (.json)，请通过角色卡/世界书入口导入")
	}
	if _, hasFindRegex := obj["findRegex"]; hasFindRegex && obj["prompts"] == nil {
		return nil, errors.New("该文件是单条正则脚本 (.json)，不是酒馆预设")
	}
	if _, hasTables := obj["tableStructure"]; hasTables || obj["isAiWriteTable"] != nil || obj["tables"] != nil {
		return nil, errors.New("该文件是记忆表格插件配置 (.json)，不是酒馆对话预设")
	}

	var decoded struct {
		Temperature float64             `json:"temperature"`
		Prompts     []rawSTPresetPrompt `json:"prompts"`
		PromptOrder []struct {
			CharacterID any `json:"character_id"`
			Order       []struct {
				Identifier string `json:"identifier"`
				Enabled    bool   `json:"enabled"`
			} `json:"order"`
		} `json:"prompt_order"`
		Extensions map[string]json.RawMessage `json:"extensions"`
		Hooks      json.RawMessage            `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	if len(decoded.Prompts) == 0 {
		return nil, errors.New("未找到有效的酒馆预设 prompts 列表")
	}

	byID := make(map[string]rawSTPresetPrompt, len(decoded.Prompts))
	for _, p := range decoded.Prompts {
		if p.Identifier != "" {
			byID[p.Identifier] = p
		}
	}

	type orderedRef struct {
		id      string
		enabled bool
	}
	var ordered []orderedRef

	if len(decoded.PromptOrder) > 0 {
		// SillyTavern stores active global preset order in character_id == 100001 (while 100000 is legacy default).
		chosenIdx := -1
		for i, slot := range decoded.PromptOrder {
			switch v := slot.CharacterID.(type) {
			case float64:
				if int(v) == 100001 {
					chosenIdx = i
				}
			case string:
				if v == "100001" {
					chosenIdx = i
				}
			}
		}
		if chosenIdx < 0 {
			chosenIdx = len(decoded.PromptOrder) - 1
		}
		seen := make(map[string]bool, len(decoded.Prompts))
		for _, item := range decoded.PromptOrder[chosenIdx].Order {
			if item.Identifier == "" || seen[item.Identifier] {
				continue
			}
			seen[item.Identifier] = true
			ordered = append(ordered, orderedRef{id: item.Identifier, enabled: item.Enabled})
		}
		// Append any orphan prompts not listed in prompt_order as disabled so user can still toggle them in UI
		for _, p := range decoded.Prompts {
			if p.Identifier == "" || seen[p.Identifier] {
				continue
			}
			en := false
			if p.Enabled != nil {
				en = *p.Enabled
			}
			ordered = append(ordered, orderedRef{id: p.Identifier, enabled: en})
		}
	} else {
		for _, p := range decoded.Prompts {
			en := true
			if p.Enabled != nil {
				en = *p.Enabled
			}
			ordered = append(ordered, orderedRef{id: p.Identifier, enabled: en})
		}
	}

	// Locate chatHistory anchor to split Pre-History vs Post-History accurately
	hasChatHistoryMarker := false
	for _, ref := range ordered {
		if ref.id == "chatHistory" {
			hasChatHistoryMarker = true
			break
		}
	}

	afterHistory := false
	entries := make([]PresetEntry, 0, len(ordered))
	enabledCount := 0

	for _, ref := range ordered {
		if ref.id == "chatHistory" {
			afterHistory = true
			continue
		}
		p, ok := byID[ref.id]
		if !ok {
			continue
		}
		txt := strings.TrimSpace(p.Content)
		// Pure placeholder markers (empty content + marker/builtin slot) are handled natively by Engine
		if p.Marker && txt == "" {
			continue
		}
		if presetBuiltinMarkers[p.Identifier] && txt == "" {
			continue
		}
		if txt == "" {
			continue
		}

		role := strings.ToLower(strings.TrimSpace(p.Role))
		if role != "user" && role != "assistant" && role != "system" {
			role = "system"
		}

		pos := "pre"
		if hasChatHistoryMarker && afterHistory {
			pos = "post"
		} else if p.InjectionPosition == 1 {
			pos = "post"
		}

		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = p.Identifier
		}

		entry := PresetEntry{
			Identifier:        p.Identifier,
			Name:              name,
			Role:              role,
			Position:          pos,
			Enabled:           ref.enabled,
			InjectionPosition: p.InjectionPosition,
			InjectionDepth:    p.InjectionDepth,
			Content:           txt,
			CharCount:         len([]rune(txt)),
		}
		entries = append(entries, entry)
		if entry.Enabled {
			enabledCount++
		}
	}

	if len(entries) == 0 {
		return nil, errors.New("预设中未包含可提取的非空提示词条目")
	}

	regexRules := extractPresetRegexRules(decoded.Extensions)
	hasScript, scriptHint := detectPresetRequestScripts(decoded.Extensions)
	parsedHooks, hooksErr := extractPresetHooks(decoded.Hooks, decoded.Extensions)

	temp := decoded.Temperature
	if temp <= 0 || temp > 2 {
		temp = 0.85
	}
	if strings.TrimSpace(fallbackName) == "" {
		fallbackName = "导入预设"
	}

	compat := buildPresetCompatibility(obj, decoded.Extensions)
	applyDeclarativeHooksCompatibility(&compat, parsedHooks, hooksErr)

	scripts := extractPresetScripts(decoded.Extensions)
	scripts.DeclarativeHooks = parsedHooks

	out := &ParsedPreset{
		Name:             fallbackName,
		Temperature:      temp,
		Entries:          entries,
		RegexScripts:     regexRules,
		HasRequestScript: hasScript,
		ScriptHint:       scriptHint,
		Sampling:         parsePresetSampling(obj),
		Compatibility:    compat,
		Scripts:          scripts,
		Hooks:            parsedHooks,
		PromptCount:      enabledCount,
	}
	out.StylePrompt = RenderPreHistoryPrompt(entries)
	return out, nil
}

func samplingFloat(m map[string]any, keys ...string) *float64 {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return &v
		case int:
			f := float64(v)
			return &f
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return &f
			}
		case string:
			var f float64
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%f", &f); err == nil {
				return &f
			}
		}
	}
	return nil
}

func samplingInt(m map[string]any, keys ...string) *int {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if v == math.Trunc(v) {
				n := int(v)
				return &n
			}
		case int:
			n := v
			return &n
		case string:
			var n int
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil {
				return &n
			}
		}
	}
	return nil
}

func samplingInt64(m map[string]any, keys ...string) *int64 {
	n := samplingInt(m, keys...)
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}

func samplingStrings(m map[string]any, keys ...string) []string {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch list := raw.(type) {
		case []any:
			out := make([]string, 0, len(list))
			for _, item := range list {
				if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
					out = append(out, str)
				}
			}
			if len(out) > 0 {
				return out
			}
		case string:
			if strings.TrimSpace(list) != "" {
				return []string{list}
			}
		}
	}
	return nil
}

// parsePresetSampling reads the common SillyTavern Chat Completion sampling keys
// (covering both legacy and newer aliases) without inventing values for absent keys.
func parsePresetSampling(m map[string]any) PresetSampling {
	if len(m) == 0 {
		return PresetSampling{}
	}
	return PresetSampling{
		TopP:              samplingFloat(m, "top_p", "topP"),
		TopK:              samplingInt(m, "top_k", "topK"),
		MinP:              samplingFloat(m, "min_p", "minP"),
		MaxTokens:         samplingInt(m, "openai_max_tokens", "max_tokens", "maxTokens", "max_new_tokens"),
		FrequencyPenalty:  samplingFloat(m, "frequency_penalty", "freq_pen", "frequencyPenalty"),
		PresencePenalty:   samplingFloat(m, "presence_penalty", "presence_pen", "presencePenalty"),
		RepetitionPenalty: samplingFloat(m, "repetition_penalty", "rep_pen", "repetitionPenalty"),
		Stop:              samplingStrings(m, "stop", "stop_sequences", "stopSequences"),
		Seed:              samplingInt64(m, "seed"),
	}
}

// RenderPreHistoryPrompt joins enabled "pre" entries into a clean static system style block.
func RenderPreHistoryPrompt(entries []PresetEntry) string {
	var blocks []string
	for _, e := range entries {
		if !e.Enabled || e.Position != "pre" {
			continue
		}
		if txt := strings.TrimSpace(e.Content); txt != "" {
			blocks = append(blocks, txt)
		}
	}
	return strings.Join(blocks, "\n\n")
}

// EnabledPostEntries returns enabled "post" entries in exact preset order (preserving user/assistant prefill roles).
func EnabledPostEntries(entries []PresetEntry) []PresetEntry {
	var out []PresetEntry
	for _, e := range entries {
		if e.Enabled && e.Position == "post" && strings.TrimSpace(e.Content) != "" {
			out = append(out, e)
		}
	}
	return out
}

func extractPresetRegexRules(exts map[string]json.RawMessage) []RegexRule {
	if len(exts) == 0 {
		return nil
	}
	var merged []RegexRule
	seenKey := make(map[string]bool)

	addRules := func(list []RegexRule) {
		for _, r := range list {
			if strings.TrimSpace(r.FindRegex) == "" {
				continue
			}
			key := r.ID
			if key == "" {
				key = r.ScriptName + "|" + r.FindRegex + "|" + r.ReplaceString
			}
			if seenKey[key] {
				continue
			}
			seenKey[key] = true
			merged = append(merged, r)
		}
	}

	if rawRS, ok := exts["regex_scripts"]; ok && len(rawRS) > 0 {
		var list []RegexRule
		if json.Unmarshal(rawRS, &list) == nil {
			addRules(list)
		}
	}
	if rawSP, ok := exts["SPreset"]; ok && len(rawSP) > 0 {
		var sp struct {
			RegexBinding struct {
				Regexes []RegexRule `json:"regexes"`
			} `json:"RegexBinding"`
		}
		if json.Unmarshal(rawSP, &sp) == nil {
			addRules(sp.RegexBinding.Regexes)
		}
	}
	return merged
}

func buildPresetCompatibility(obj map[string]any, exts map[string]json.RawMessage) PresetCompatibility {
	var report PresetCompatibility
	if obj != nil {
		if samplingFloat(obj, "top_p", "topP") != nil {
			report.SamplingMapped = append(report.SamplingMapped, "top_p")
		}
		if v := samplingFloat(obj, "frequency_penalty", "freq_pen", "frequencyPenalty"); v != nil {
			report.SamplingMapped = append(report.SamplingMapped, "frequency_penalty")
		}
		if v := samplingFloat(obj, "presence_penalty", "presence_pen", "presencePenalty"); v != nil {
			report.SamplingMapped = append(report.SamplingMapped, "presence_penalty")
		}
		if samplingInt(obj, "openai_max_tokens", "max_tokens", "maxTokens", "max_new_tokens") != nil {
			report.SamplingMapped = append(report.SamplingMapped, "max_tokens")
		}
		if samplingStrings(obj, "stop", "stop_sequences", "stopSequences") != nil {
			report.SamplingMapped = append(report.SamplingMapped, "stop")
		}
		if samplingInt64(obj, "seed") != nil {
			report.SamplingMapped = append(report.SamplingMapped, "seed")
		}
		if v := samplingInt(obj, "top_k", "topK"); v != nil && *v > 0 {
			report.SamplingWarnings = append(report.SamplingWarnings, fmt.Sprintf("top_k=%d 仅在 Gemini 协议生效；OpenAI 兼容端点未发送，避免严格接口报 400", *v))
		}
		if v := samplingFloat(obj, "min_p", "minP"); v != nil && *v > 0 {
			report.SamplingWarnings = append(report.SamplingWarnings, fmt.Sprintf("min_p=%g 当前未映射到上游请求", *v))
		}
		if v := samplingFloat(obj, "repetition_penalty", "rep_pen", "repetitionPenalty"); v != nil && *v != 1 {
			report.SamplingWarnings = append(report.SamplingWarnings, fmt.Sprintf("repetition_penalty=%g 当前未映射到上游请求", *v))
		}
		if v := samplingFloat(obj, "top_a"); v != nil && *v > 0 {
			report.SamplingWarnings = append(report.SamplingWarnings, fmt.Sprintf("top_a=%g 当前未映射到上游请求", *v))
		}
		for _, key := range []string{"tfs", "typical_p", "typical"} {
			if v := samplingFloat(obj, key); v != nil && *v > 0 {
				report.SamplingWarnings = append(report.SamplingWarnings, fmt.Sprintf("%s=%g 当前未映射到上游请求", key, *v))
			}
		}
	}
	frp := spResetFinalRequestState(exts)
	if frp.Executable {
		report.ScriptWarnings = append(report.ScriptWarnings, "SPreset FinalRequestProcessing 请求改写脚本（已启用）：由后端 goja 在直连与 Pi 路径执行，编译失败或依赖浏览器宿主时回退原请求")
	} else if frp.Active {
		report.ScriptWarnings = append(report.ScriptWarnings, "SPreset FinalRequestProcessing 请求改写脚本（已启用）：旧格式或非 script 字段未接入后端执行，当前不生效")
	}
	if rawTH, ok := exts["tavern_helper"]; ok && len(rawTH) > 0 {
		if n, ok := activeTavernHelperScripts(rawTH); ok && n > 0 {
			report.ScriptWarnings = append(report.ScriptWarnings, fmt.Sprintf("TavernHelper 预设脚本（%d 个已启用）：CHAT_COMPLETION_SETTINGS_READY 设置钩子仅在直连路径执行，Pi 路径不执行；浏览器 DOM/UI 扩展不在后端执行", n))
		}
	}
	if hasLittleWhiteBoxScript(exts) {
		report.ScriptWarnings = append(report.ScriptWarnings, "小白X 任务脚本：依赖浏览器 DOM 宿主，直连与 Pi 路径均不执行")
	}
	report.ScriptDiagnostics = DiagnosePresetScripts(exts)
	return report
}

func extractPresetHooks(topRaw json.RawMessage, exts map[string]json.RawMessage) (*HooksConfig, error) {
	raw := topRaw
	if len(bytesTrimSpace(raw)) == 0 || string(bytesTrimSpace(raw)) == "null" {
		if exts != nil {
			raw = exts["hooks"]
		}
	}
	trimmed := bytesTrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	return ParseHooksJSON(trimmed, HookSourcePreset)
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func applyDeclarativeHooksCompatibility(report *PresetCompatibility, hooks *HooksConfig, hooksErr error) {
	if report == nil {
		return
	}
	if hooksErr != nil {
		report.DeclarativeHooksStatus = "invalid"
		report.DeclarativeHooksWarnings = append(report.DeclarativeHooksWarnings, "声明式 hooks.json 校验失败（已拒绝加载）："+hooksErr.Error())
		return
	}
	if hooks != nil {
		enabled := 0
		for _, r := range hooks.Rules {
			if r.IsEnabled() {
				enabled++
			}
		}
		report.DeclarativeHooksCount = enabled
		if enabled > 0 {
			report.DeclarativeHooksStatus = "active"
		} else {
			report.DeclarativeHooksStatus = "disabled"
		}
	}
}

type presetFinalRequestState struct {
	Active     bool
	Executable bool
}

// spResetFinalRequestState reports whether SPreset.FinalRequestProcessing has an
// enabled non-empty handler, and whether its shape is one the backend actually
// extracts and executes ({enabled:true, script:"..."}). A non-empty legacy shape
// still counts as active for the badge, but stays non-executable and is reported
// as such so the workbench never implies support that is not wired up.
func spResetFinalRequestState(exts map[string]json.RawMessage) presetFinalRequestState {
	rawSP, ok := exts["SPreset"]
	if !ok || len(strings.TrimSpace(string(rawSP))) == 0 {
		return presetFinalRequestState{}
	}
	var sp map[string]json.RawMessage
	if json.Unmarshal(rawSP, &sp) == nil {
		raw := sp["FinalRequestProcessing"]
		if !featureEnabled(raw) {
			return presetFinalRequestState{}
		}
		var frp struct {
			Enabled bool   `json:"enabled"`
			Script  string `json:"script"`
		}
		if json.Unmarshal(raw, &frp) == nil && frp.Enabled && strings.TrimSpace(frp.Script) != "" {
			return presetFinalRequestState{Active: true, Executable: true}
		}
		return presetFinalRequestState{Active: true}
	}
	// Legacy shape where SPreset itself is stored as raw JS source text.
	raw := strings.TrimSpace(string(rawSP))
	if strings.Contains(raw, "FinalRequestProcessing") {
		return presetFinalRequestState{Active: true}
	}
	return presetFinalRequestState{}
}

func hasLittleWhiteBoxScript(exts map[string]json.RawMessage) bool {
	rawLWB, ok := exts["LittleWhiteBox"]
	return ok && len(rawLWB) > 256
}

func objectEnabled(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var obj struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(raw, &obj) == nil && obj.Enabled
}

func activeMessageInjectionCount(raw json.RawMessage) int {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return 0
	}
	var items map[string]struct {
		Enabled     bool              `json:"enabled"`
		ToolCalls   []json.RawMessage `json:"toolCalls"`
		ToolResults []json.RawMessage `json:"toolResults"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return 0
	}
	count := 0
	for _, it := range items {
		if it.Enabled && (len(it.ToolCalls) > 0 || len(it.ToolResults) > 0) {
			count++
		}
	}
	return count
}

func featureEnabled(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "false" || trimmed == "{}" || trimmed == "[]" {
		return false
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return false
		}
		return strings.TrimSpace(s) != ""
	}
	var obj struct {
		Enabled            bool   `json:"enabled"`
		ConditionalEnabled bool   `json:"conditional_enabled"`
		Script             string `json:"script"`
		Code               string `json:"code"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if !obj.Enabled && !obj.ConditionalEnabled {
			return false
		}
		return strings.TrimSpace(obj.Script) != "" || strings.TrimSpace(obj.Code) != ""
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		for _, item := range arr {
			if featureEnabled(item) {
				return true
			}
		}
	}
	return false
}

func activeToolBindingCount(raw json.RawMessage) int {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return 0
	}
	var bindings map[string]struct {
		Enabled bool            `json:"enabled"`
		Code    string          `json:"code"`
		Form    json.RawMessage `json:"form"`
	}
	if json.Unmarshal(raw, &bindings) != nil {
		return 0
	}
	count := 0
	for _, b := range bindings {
		if b.Enabled && (strings.TrimSpace(b.Code) != "" || len(strings.TrimSpace(string(b.Form))) > 2) {
			count++
		}
	}
	return count
}

func parseTavernHelperScripts(raw json.RawMessage) []PresetTavernHelperScript {
	var list []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
		Content string `json:"content"`
	}
	if json.Unmarshal(raw, &list) != nil {
		var obj struct {
			Scripts json.RawMessage `json:"scripts"`
		}
		if json.Unmarshal(raw, &obj) == nil && len(obj.Scripts) > 0 {
			_ = json.Unmarshal(obj.Scripts, &list)
		}
	}
	out := make([]PresetTavernHelperScript, 0, len(list))
	for _, s := range list {
		if !s.Enabled || strings.TrimSpace(s.Content) == "" {
			continue
		}
		out = append(out, PresetTavernHelperScript{ID: s.ID, Name: s.Name, Enabled: true, Content: s.Content})
	}
	return out
}

func activeTavernHelperScripts(raw json.RawMessage) (int, bool) {
	count := 0
	seen := false
	var list []struct {
		Enabled bool   `json:"enabled"`
		Content string `json:"content"`
	}
	if json.Unmarshal(raw, &list) == nil {
		seen = true
		for _, s := range list {
			if s.Enabled && strings.TrimSpace(s.Content) != "" {
				count++
			}
		}
		return count, seen
	}
	var obj struct {
		Scripts json.RawMessage `json:"scripts"`
	}
	if json.Unmarshal(raw, &obj) == nil && len(obj.Scripts) > 0 {
		seen = true
		if json.Unmarshal(obj.Scripts, &list) == nil {
			for _, s := range list {
				if s.Enabled && strings.TrimSpace(s.Content) != "" {
					count++
				}
			}
		}
	}
	return count, seen
}

func extractPresetScripts(exts map[string]json.RawMessage) PresetScripts {
	var out PresetScripts
	if rawTH, ok := exts["tavern_helper"]; ok && len(rawTH) > 0 {
		out.TavernHelperScripts = parseTavernHelperScripts(rawTH)
	}
	rawSP, ok := exts["SPreset"]
	if !ok || len(strings.TrimSpace(string(rawSP))) == 0 {
		return out
	}
	var sp map[string]json.RawMessage
	if json.Unmarshal(rawSP, &sp) != nil {
		return out
	}
	var frp struct {
		Enabled bool   `json:"enabled"`
		Script  string `json:"script"`
	}
	if json.Unmarshal(sp["FinalRequestProcessing"], &frp) == nil && frp.Enabled && strings.TrimSpace(frp.Script) != "" {
		out.FinalRequestProcessing = frp.Script
	}
	if cs := parsePresetChatSquashRaw(sp["ChatSquash"]); cs != nil {
		out.ChatSquash = cs
	}
	if rawMI, ok := sp["MessageInjections"]; ok && len(strings.TrimSpace(string(rawMI))) > 0 {
		var miMap map[string]json.RawMessage
		if json.Unmarshal(rawMI, &miMap) == nil {
			keys := make([]string, 0, len(miMap))
			for k := range miMap {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, key := range keys {
				var mi PresetMessageInjection
				if json.Unmarshal(miMap[key], &mi) != nil || !mi.Enabled {
					continue
				}
				if len(mi.ToolCalls) == 0 && len(mi.ToolResults) == 0 {
					continue
				}
				out.MessageInjections = append(out.MessageInjections, mi)
			}
		}
	}
	if rawTB, ok := sp["ToolBindings"]; ok && len(strings.TrimSpace(string(rawTB))) > 0 {
		var bindings map[string]json.RawMessage
		if json.Unmarshal(rawTB, &bindings) == nil {
			keys := make([]string, 0, len(bindings))
			for k := range bindings {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, key := range keys {
				var tb struct {
					Enabled      bool   `json:"enabled"`
					Code         string `json:"code"`
					ResolvedName string `json:"resolvedName"`
					UUID         string `json:"uuid"`
					Form         struct {
						Name        string `json:"name"`
						DisplayName string `json:"displayName"`
						Description string `json:"description"`
					} `json:"form"`
				}
				if json.Unmarshal(bindings[key], &tb) != nil || !tb.Enabled || strings.TrimSpace(tb.Code) == "" {
					continue
				}
				name := strings.TrimSpace(tb.ResolvedName)
				if name == "" {
					name = strings.TrimSpace(tb.Form.Name)
				}
				uuid := strings.TrimSpace(tb.UUID)
				if uuid == "" {
					uuid = key
				}
				out.ToolBindings = append(out.ToolBindings, PresetToolBinding{
					UUID:        uuid,
					Name:        name,
					DisplayName: strings.TrimSpace(tb.Form.DisplayName),
					Description: strings.TrimSpace(tb.Form.Description),
					Code:        tb.Code,
				})
			}
		}
	}
	var op struct {
		Enabled           bool   `json:"enabled"`
		Script            string `json:"script"`
		ConsumeToolCalls  bool   `json:"consumeToolCalls"`
		ToolCallFormatter struct {
			Enabled bool   `json:"enabled"`
			Script  string `json:"script"`
		} `json:"toolCallFormatter"`
	}
	if json.Unmarshal(sp["OutputPreprocessing"], &op) == nil && op.Enabled {
		if strings.TrimSpace(op.Script) != "" {
			out.OutputPreprocessing = op.Script
		}
		if op.ToolCallFormatter.Enabled && strings.TrimSpace(op.ToolCallFormatter.Script) != "" {
			out.OutputToolCallFormatter = op.ToolCallFormatter.Script
			out.ConsumeToolCalls = op.ConsumeToolCalls
		}
	}
	return out
}

func parsePresetChatSquashRaw(raw json.RawMessage) *PresetChatSquash {
	if len(strings.TrimSpace(string(raw))) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	var cs struct {
		Enabled                  bool   `json:"enabled"`
		SeparateChatHistory      bool   `json:"separate_chat_history"`
		ParseClewd               bool   `json:"parse_clewd"`
		Role                     string `json:"role"`
		StopString               string `json:"stop_string"`
		UserPrefix               string `json:"user_prefix"`
		UserSuffix               string `json:"user_suffix"`
		CharPrefix               string `json:"char_prefix"`
		CharSuffix               string `json:"char_suffix"`
		PrefixSystem             string `json:"prefix_system"`
		SuffixSystem             string `json:"suffix_system"`
		EnableSquashedSeparator  bool   `json:"enable_squashed_separator"`
		SquashedSeparatorRegex   bool   `json:"squashed_separator_regex"`
		SquashedSeparatorString  string `json:"squashed_separator_string"`
		SquashedPostScriptEnable bool   `json:"squashed_post_script_enable"`
		SquashedPostScript       string `json:"squashed_post_script"`
		UserRoleSystem           bool   `json:"user_role_system"`
		EnableStopString         bool   `json:"enable_stop_string"`
	}
	if json.Unmarshal(raw, &cs) != nil || !cs.Enabled {
		return nil
	}
	return &PresetChatSquash{
		Enabled: cs.Enabled, SeparateChatHistory: cs.SeparateChatHistory, ParseClewd: cs.ParseClewd,
		Role: cs.Role, StopString: cs.StopString, UserPrefix: cs.UserPrefix, UserSuffix: cs.UserSuffix,
		CharPrefix: cs.CharPrefix, CharSuffix: cs.CharSuffix, PrefixSystem: cs.PrefixSystem, SuffixSystem: cs.SuffixSystem,
		EnableSquashedSeparator: cs.EnableSquashedSeparator, SquashedSeparatorRegex: cs.SquashedSeparatorRegex,
		SquashedSeparatorString: cs.SquashedSeparatorString, SquashedPostScriptEnable: cs.SquashedPostScriptEnable,
		SquashedPostScript: cs.SquashedPostScript, UserRoleSystem: cs.UserRoleSystem, EnableStopString: cs.EnableStopString,
	}
}

func detectPresetRequestScripts(exts map[string]json.RawMessage) (bool, string) {
	if len(exts) == 0 {
		return false, ""
	}
	var kinds []string
	frp := spResetFinalRequestState(exts)
	if frp.Executable {
		kinds = append(kinds, "SPreset 请求改写")
	} else if frp.Active {
		kinds = append(kinds, "SPreset 请求改写（旧格式未接入执行）")
	}
	thCount := 0
	if rawTH, ok := exts["tavern_helper"]; ok && len(rawTH) > 0 {
		if n, ok := activeTavernHelperScripts(rawTH); ok && n > 0 {
			thCount = n
			kinds = append(kinds, fmt.Sprintf("TavernHelper 设置钩子（%d 个）", n))
		}
	}
	lwb := hasLittleWhiteBoxScript(exts)
	if lwb {
		kinds = append(kinds, "小白X 脚本（后端不执行）")
	}
	if len(kinds) == 0 {
		return false, ""
	}
	hint := "检测到原预设附带前端脚本（" + strings.Join(kinds, " / ") + "）：已挂载提示词拓扑与清洗正则"
	if frp.Executable {
		hint += "；FinalRequestProcessing 由后端 goja 在直连与 Pi 路径执行"
	} else if frp.Active {
		hint += "；旧格式 FinalRequestProcessing 未接入执行"
	}
	if thCount > 0 {
		hint += "；TavernHelper 设置钩子仅在直连路径执行，Pi 路径不执行"
	}
	if lwb {
		hint += "；小白X 等浏览器扩展脚本后端不执行"
	}
	return true, hint
}

// BuiltinAgentPresets provides 3 out-of-the-box pure Agent writing presets so collaborators
// without external SillyTavern presets can start immediately.
func BuiltinAgentPresets() []ParsedPreset {
	p1Entries := []PresetEntry{
		{
			Identifier: "agent_cinema_core",
			Name:       "电影镜头与白描叙事",
			Role:       "system",
			Position:   "pre",
			Enabled:    true,
			Content: "【叙事与镜头规范】\n" +
				"1. 以克制、具象的感官白描推进场景：通过人物的微动作、视线落点、器物声响、光影温度与呼吸停顿自然传递情绪，不直接替读者做心理总结。\n" +
				"2. 去套话与去模型腔：严禁出现“眼中闪过一丝不易察觉的…”“嘴角勾起一抹弧度”“空气仿佛凝固了”“像石子投入湖面”等陈旧套话，避免连续堆砌形容词与排比句。\n" +
				"3. 严守主控边界：只描写非玩家角色与环境反馈，绝不抢写、复述或替 {{user}} 做决定与开口说话，将行动权完整留给 {{user}}。",
		},
		{
			Identifier: "agent_cinema_pacing",
			Name:       "起笔节奏与段落呼吸",
			Role:       "system",
			Position:   "post",
			Enabled:    true,
			Content:    "直接从当前场景的具体动作、声响或角色反应切入正文，不写寒暄导语与元评述；长短句错落分段，单句对白可独立成段以保留呼吸感。",
		},
	}
	for i := range p1Entries {
		p1Entries[i].CharCount = len([]rune(p1Entries[i].Content))
	}

	p2Entries := []PresetEntry{
		{
			Identifier: "agent_warm_daily",
			Name:       "鲜活日常与耳畔亲密质感",
			Role:       "system",
			Position:   "pre",
			Enabled:    true,
			Content: "【鲜活互动与升温规范】\n" +
				"1. 日常互动保持轻盈灵动的生活感：捕捉角色的小习惯、口癖、衣物摩擦、小动作与欲言又止的停顿，让对白贴合角色自身性格而非千篇一律的模板情话。\n" +
				"2. 亲密与升温描写注重近距离五感体验：聚焦体温传递、呼吸交错、指尖触感与贴近耳畔的细碎低语，循序渐进推进每个局部互动节点，不在单轮内仓促快进跳过过程。\n" +
				"3. 尊重玩家视角：不代写 {{user}} 的台词与心理决定，停在等待 {{user}} 进一步回应的自然张力处。",
		},
		{
			Identifier: "agent_warm_tail",
			Name:       "沉浸式连贯收束",
			Role:       "system",
			Position:   "post",
			Enabled:    true,
			Content:    "紧接 {{user}} 的最新举动细腻展开，忠实维持角色原有体态特征与说话口吻，保持 900~1500 字左右的自然篇幅。",
		},
	}
	for i := range p2Entries {
		p2Entries[i].CharCount = len([]rune(p2Entries[i].Content))
	}

	p3Entries := []PresetEntry{
		{
			Identifier: "agent_director_core",
			Name:       "主动考据与动态世界推演",
			Role:       "system",
			Position:   "pre",
			Enabled:    true,
			Content: "【Agent 考据与世界导演规范】\n" +
				"1. 原作考据优先：当涉及既有作品角色、特定世界观专有名词而上下文缺少细节时，优先利用可用检索工具核实角色视觉外貌、服饰细节、口癖自称与人际关系后再落笔，严防 OOC。\n" +
				"2. 状态与因果同步：当剧情发生地点转移、时间推进、物品增减或人物关系显著变化时，及时通过变量更新工具同步会话状态，确保世界逻辑前后自洽。\n" +
				"3. 叙事张力：环境与配角并非静止布景，会根据时间流逝与 {{user}} 的选择产生合乎情理的连锁反应与新线索。",
		},
		{
			Identifier: "agent_director_tail",
			Name:       "工具先行与纯正文交付",
			Role:       "system",
			Position:   "post",
			Enabled:    true,
			Content:    "如需检索设定或同步变量请先调用对应工具；工具执行完毕后直接输出沉浸式故事正文，不在正文中暴露工具名称或系统说明。",
		},
	}
	for i := range p3Entries {
		p3Entries[i].CharCount = len([]rune(p3Entries[i].Content))
	}

	return []ParsedPreset{
		{
			Name:        "🎬 [内置] 电影白描 · 去AI味特化",
			Builtin:     true,
			Description: "克制感官白描、去陈腐比喻套话、严禁抢夺主控台词，适合正剧与细腻慢热剧情。",
			Temperature: 0.85,
			StylePrompt: RenderPreHistoryPrompt(p1Entries),
			Entries:     p1Entries,
			PromptCount: len(p1Entries),
		},
		{
			Name:        "🐾 [内置] 轻甜升温 · 亲密呼吸特化",
			Builtin:     true,
			Description: "鲜活日常小动作与近距离五感张力，循序渐进不快进，适合恋爱日常与亲密互动。",
			Temperature: 0.9,
			StylePrompt: RenderPreHistoryPrompt(p2Entries),
			Entries:     p2Entries,
			PromptCount: len(p2Entries),
		},
		{
			Name:        "🧭 [内置] 考据导演 · 动态世界特化",
			Builtin:     true,
			Description: "专为 Pi Agent 打造：遇陌生原作角色主动联网考据外貌口癖，自动联动世界状态演进。",
			Temperature: 0.85,
			StylePrompt: RenderPreHistoryPrompt(p3Entries),
			Entries:     p3Entries,
			PromptCount: len(p3Entries),
		},
	}
}
