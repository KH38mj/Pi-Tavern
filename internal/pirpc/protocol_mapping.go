package pirpc

import (
	"fmt"
	"math"
	"strings"
)

// Canonical Pi API identifiers (matching @earendil-works/pi-ai Model.api).
const (
	APIOpenAICompletions    = "openai-completions"
	APIOpenAIResponses      = "openai-responses"
	APIOpenAICodexResponses = "openai-codex-responses"
	APIAnthropicMessages    = "anthropic-messages"
	APIGoogleGenerativeAI   = "google-generative-ai"
	APIMistralConversations = "mistral-conversations"
)

// TurnModelMeta captures the active turn's resolved Pi model identity and
// capabilities returned by `get_state`. Mapping decisions use this actual turn
// API and capability metadata — never provider brand, URL, or "non-Gemini => Chat".
type TurnModelMeta struct {
	Provider      string         `json:"provider,omitempty"`
	ModelID       string         `json:"modelId,omitempty"`
	API           string         `json:"api,omitempty"`
	Reasoning     bool           `json:"reasoning,omitempty"`
	MaxTokens     int            `json:"maxTokens,omitempty"`
	ContextWindow int            `json:"contextWindow,omitempty"`
	Input         []string       `json:"input,omitempty"`
	Compat        map[string]any `json:"compat,omitempty"`
}

// ParamCompatNote describes how one preset/turn sampling parameter was handled
// for the actual turn API (mapped to a protocol-specific key, clamped by a hard
// cap, or omitted because the target protocol/capability does not support it).
type ParamCompatNote struct {
	API    string `json:"api"`
	Param  string `json:"param"`
	Action string `json:"action"` // "mapped" | "omitted" | "clamped"
	Target string `json:"target,omitempty"`
	Reason string `json:"reason"`
}

// NormalizeAPI trims and lowercases a Pi API identifier.
func NormalizeAPI(api string) string {
	return strings.ToLower(strings.TrimSpace(api))
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	c := *v
	return &c
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneStrings(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneCompatMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func compatBoolFalse(compat map[string]any, key string) bool {
	if len(compat) == 0 {
		return false
	}
	v, ok := compat[key]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && !b
}

func compatString(compat map[string]any, key string) string {
	if len(compat) == 0 {
		return ""
	}
	s, _ := compat[key].(string)
	return strings.TrimSpace(s)
}

func providerParamsEmpty(p *ProviderParams) bool {
	if p == nil {
		return true
	}
	return p.ReasoningEffort == "" &&
		len(p.ThinkingConfig) == 0 &&
		p.Temperature == nil &&
		p.TopP == nil &&
		p.TopK == nil &&
		p.FrequencyPenalty == nil &&
		p.PresencePenalty == nil &&
		p.MaxTokens == nil &&
		len(p.Stop) == 0 &&
		p.Seed == nil
}

// ResolveProviderParamsForAPI filters, maps, and clamps ProviderParams strictly
// according to the actual turn API and model capabilities. It never guesses by
// provider brand or URL and never falls back to "non-Gemini => Chat".
//
// Returned notes explicitly record every unsupported/omitted parameter, every
// protocol-specific rename (such as stop -> stop_sequences or seed -> random_seed),
// and every hard-cap clamp.
func ResolveProviderParamsForAPI(api string, meta TurnModelMeta, params *ProviderParams) (*ProviderParams, []ParamCompatNote) {
	if params == nil {
		return nil, nil
	}
	normAPI := NormalizeAPI(api)
	if normAPI == "" {
		normAPI = NormalizeAPI(meta.API)
	}

	var notes []ParamCompatNote
	addNote := func(param, action, target, reason string) {
		notes = append(notes, ParamCompatNote{
			API:    normAPI,
			Param:  param,
			Action: action,
			Target: target,
			Reason: reason,
		})
	}

	out := &ProviderParams{}

	// Helper for max_tokens with model hard-cap enforcement.
	resolveMaxTokens := func(targetField string) {
		if params.MaxTokens == nil || *params.MaxTokens <= 0 {
			return
		}
		v := *params.MaxTokens
		if meta.MaxTokens > 0 && v > meta.MaxTokens {
			v = meta.MaxTokens
			addNote("max_tokens", "clamped", targetField,
				fmt.Sprintf("max_tokens=%d 超过模型硬上限 %d，已截断为 %d", *params.MaxTokens, meta.MaxTokens, v))
		} else if targetField != "max_tokens" {
			addNote("max_tokens", "mapped", targetField,
				fmt.Sprintf("max_tokens 已按协议 %s 映射为 %s", normAPI, targetField))
		}
		out.MaxTokens = &v
	}

	switch normAPI {
	case APIOpenAICompletions:
		if params.ReasoningEffort != "" {
			if compatBoolFalse(meta.Compat, "supportsReasoningEffort") {
				addNote("reasoningEffort", "omitted", "", "当前模型声明不支持 reasoning_effort，已跳过")
			} else {
				out.ReasoningEffort = params.ReasoningEffort
			}
		}
		if len(params.ThinkingConfig) > 0 {
			addNote("thinkingConfig", "omitted", "", "openai-completions 不支持 Gemini thinkingConfig，已忽略")
		}
		out.Temperature = cloneFloatPtr(params.Temperature)
		out.TopP = cloneFloatPtr(params.TopP)
		if params.TopK != nil && *params.TopK > 0 {
			addNote("top_k", "omitted", "", "openai-completions 不支持 top_k，已省略以避免严格上游报 400")
		}
		out.FrequencyPenalty = cloneFloatPtr(params.FrequencyPenalty)
		out.PresencePenalty = cloneFloatPtr(params.PresencePenalty)
		maxField := "max_tokens"
		if compatString(meta.Compat, "maxTokensField") == "max_completion_tokens" {
			maxField = "max_completion_tokens"
		}
		resolveMaxTokens(maxField)
		out.Stop = cloneStrings(params.Stop)
		if params.Seed != nil && *params.Seed >= 0 {
			out.Seed = cloneInt64Ptr(params.Seed)
		}

	case APIOpenAIResponses, APIOpenAICodexResponses:
		if params.ReasoningEffort != "" {
			out.ReasoningEffort = params.ReasoningEffort
		}
		if len(params.ThinkingConfig) > 0 {
			addNote("thinkingConfig", "omitted", "", normAPI+" 不支持 Gemini thinkingConfig，已忽略")
		}
		out.Temperature = cloneFloatPtr(params.Temperature)
		out.TopP = cloneFloatPtr(params.TopP)
		if params.TopK != nil && *params.TopK > 0 {
			addNote("top_k", "omitted", "", normAPI+" 不支持 top_k，已省略")
		}
		if params.FrequencyPenalty != nil {
			addNote("frequency_penalty", "omitted", "", normAPI+" 不支持 frequency_penalty，已省略")
		}
		if params.PresencePenalty != nil {
			addNote("presence_penalty", "omitted", "", normAPI+" 不支持 presence_penalty，已省略")
		}
		resolveMaxTokens("max_output_tokens")
		if len(params.Stop) > 0 {
			addNote("stop", "omitted", "", normAPI+" 不支持 stop 停止序列，已省略")
		}
		if params.Seed != nil && *params.Seed >= 0 {
			addNote("seed", "omitted", "", normAPI+" 不支持 seed，已省略")
		}

	case APIAnthropicMessages:
		if params.ReasoningEffort != "" {
			addNote("reasoningEffort", "omitted", "", "anthropic-messages 复用 Pi 原生 thinking 格式，不发送 reasoning_effort")
		}
		if len(params.ThinkingConfig) > 0 {
			addNote("thinkingConfig", "omitted", "", "anthropic-messages 不支持 Gemini thinkingConfig，已忽略")
		}
		out.Temperature = cloneFloatPtr(params.Temperature)
		out.TopP = cloneFloatPtr(params.TopP)
		if params.TopK != nil && *params.TopK > 0 {
			out.TopK = cloneIntPtr(params.TopK)
		}
		if params.FrequencyPenalty != nil {
			addNote("frequency_penalty", "omitted", "", "anthropic-messages 不支持 frequency_penalty，已省略以避免严格上游报 400")
		}
		if params.PresencePenalty != nil {
			addNote("presence_penalty", "omitted", "", "anthropic-messages 不支持 presence_penalty，已省略以避免严格上游报 400")
		}
		resolveMaxTokens("max_tokens")
		if stops := cloneStrings(params.Stop); len(stops) > 0 {
			out.Stop = stops
			addNote("stop", "mapped", "stop_sequences", "anthropic-messages 已将 stop 映射为 stop_sequences")
		}
		if params.Seed != nil && *params.Seed >= 0 {
			addNote("seed", "omitted", "", "anthropic-messages 不支持 seed，已省略以避免严格上游报 400")
		}

	case APIGoogleGenerativeAI:
		if params.ReasoningEffort != "" {
			addNote("reasoningEffort", "omitted", "", "google-generative-ai 使用 thinkingConfig，不发送 reasoning_effort")
		}
		if len(params.ThinkingConfig) > 0 {
			out.ThinkingConfig = cloneCompatMap(params.ThinkingConfig)
		}
		out.Temperature = cloneFloatPtr(params.Temperature)
		out.TopP = cloneFloatPtr(params.TopP)
		if params.TopK != nil && *params.TopK > 0 {
			out.TopK = cloneIntPtr(params.TopK)
		}
		out.FrequencyPenalty = cloneFloatPtr(params.FrequencyPenalty)
		out.PresencePenalty = cloneFloatPtr(params.PresencePenalty)
		resolveMaxTokens("maxOutputTokens")
		if stops := cloneStrings(params.Stop); len(stops) > 0 {
			out.Stop = stops
			addNote("stop", "mapped", "stopSequences", "google-generative-ai 已将 stop 映射为 generationConfig.stopSequences")
		}
		if params.Seed != nil && *params.Seed >= 0 {
			out.Seed = cloneInt64Ptr(params.Seed)
		}

	case APIMistralConversations:
		if params.ReasoningEffort != "" {
			addNote("reasoningEffort", "omitted", "", "mistral-conversations 复用 Pi 原生格式，不发送 reasoning_effort")
		}
		if len(params.ThinkingConfig) > 0 {
			addNote("thinkingConfig", "omitted", "", "mistral-conversations 不支持 Gemini thinkingConfig，已忽略")
		}
		out.Temperature = cloneFloatPtr(params.Temperature)
		out.TopP = cloneFloatPtr(params.TopP)
		if params.TopK != nil && *params.TopK > 0 {
			addNote("top_k", "omitted", "", "mistral-conversations 不支持 top_k，已省略")
		}
		out.FrequencyPenalty = cloneFloatPtr(params.FrequencyPenalty)
		out.PresencePenalty = cloneFloatPtr(params.PresencePenalty)
		resolveMaxTokens("max_tokens")
		out.Stop = cloneStrings(params.Stop)
		if params.Seed != nil && *params.Seed >= 0 {
			out.Seed = cloneInt64Ptr(params.Seed)
			addNote("seed", "mapped", "random_seed", "mistral-conversations 已将 seed 映射为 random_seed")
		}

	default:
		// Unknown or unset turn API: never fall back to "non-Gemini => Chat".
		// Omit all protocol-specific preset parameters and report explicitly.
		label := normAPI
		if label == "" {
			label = "unknown"
		}
		if params.ReasoningEffort != "" {
			addNote("reasoningEffort", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 reasoningEffort", label))
		}
		if len(params.ThinkingConfig) > 0 {
			addNote("thinkingConfig", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 thinkingConfig", label))
		}
		if params.Temperature != nil {
			addNote("temperature", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 temperature", label))
		}
		if params.TopP != nil {
			addNote("top_p", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 top_p", label))
		}
		if params.TopK != nil && *params.TopK > 0 {
			addNote("top_k", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 top_k", label))
		}
		if params.FrequencyPenalty != nil {
			addNote("frequency_penalty", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 frequency_penalty", label))
		}
		if params.PresencePenalty != nil {
			addNote("presence_penalty", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 presence_penalty", label))
		}
		if params.MaxTokens != nil && *params.MaxTokens > 0 {
			addNote("max_tokens", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 max_tokens", label))
		}
		if len(params.Stop) > 0 {
			addNote("stop", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 stop", label))
		}
		if params.Seed != nil && *params.Seed >= 0 {
			addNote("seed", "omitted", "", fmt.Sprintf("未知或未确认协议 %s，未透传 seed", label))
		}
		return nil, notes
	}

	if providerParamsEmpty(out) {
		return nil, notes
	}
	return out, notes
}

func mergeCompatNotes(base, extra []ParamCompatNote) []ParamCompatNote {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	out := make([]ParamCompatNote, 0, len(base)+len(extra))
	seen := make(map[string]struct{}, len(base)+len(extra))
	add := func(list []ParamCompatNote) {
		for _, n := range list {
			key := n.API + "|" + n.Param + "|" + n.Action + "|" + n.Target + "|" + n.Reason
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, n)
		}
	}
	add(base)
	add(extra)
	return out
}

// PreSendConflict describes a sanitized, host-validated parameter conflict
// detected after all clamping (model hard cap, explicit preset, window default
// cap) and immediately before an outbound provider request is dispatched.
type PreSendConflict struct {
	Turn           uint64 `json:"turn,omitempty"`
	API            string `json:"api"`
	Code           string `json:"code"` // "thinking_budget_conflict"
	MaxTokens      int    `json:"maxTokens"`
	ThinkingBudget int    `json:"thinkingBudget"`
	Source         string `json:"source"` // "preset" | "model_cap" | "window_default" | "provider_default"
	Window         int    `json:"window,omitempty"`
	ModelMaxTokens int    `json:"modelMaxTokens,omitempty"`
}

// FormatPreSendConflictError converts a sanitized PreSendConflict into an
// accurate, actionable user-facing error. It is intentionally distinct from
// contextbudget.ErrLocal so callers never misclassify parameter conflicts as
// context_length_exceeded or retry by shrinking context.
func FormatPreSendConflictError(c PreSendConflict) error {
	api := NormalizeAPI(c.API)
	maxField := "max_tokens"
	budgetField := "thinking.budget_tokens"
	if api == APIGoogleGenerativeAI {
		maxField = "maxOutputTokens"
		budgetField = "thinkingConfig.thinkingBudget"
	}
	budget := c.ThinkingBudget
	if budget < 0 {
		budget = 0
	}
	maxTok := c.MaxTokens
	if maxTok < 0 {
		maxTok = 0
	}
	minRequired := budget + 1

	switch strings.TrimSpace(c.Source) {
	case "preset":
		return fmt.Errorf("请求参数冲突：预设最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请将预设 %s 调高至 %d 以上，或降低思考强度/关闭思考",
			maxField, maxTok, budgetField, budget, maxField, minRequired)
	case "window_default":
		if c.Window > 0 {
			return fmt.Errorf("请求参数冲突：当前上下文窗口 %d 按默认规则裁剪后的最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请增大上下文窗口、降低思考强度/关闭思考，或在预设中显式设置大于 %d 的 %s",
				c.Window, maxField, maxTok, budgetField, budget, budget, maxField)
		}
		return fmt.Errorf("请求参数冲突：按上下文窗口裁剪后的默认最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请增大上下文窗口、降低思考强度/关闭思考，或在预设中显式设置大于 %d 的 %s",
			maxField, maxTok, budgetField, budget, budget, maxField)
	case "model_cap":
		if c.ModelMaxTokens > 0 {
			return fmt.Errorf("请求参数冲突：按模型硬上限 %d 裁剪后的最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请降低思考强度/关闭思考，或切换支持更大输出上限的模型",
				c.ModelMaxTokens, maxField, maxTok, budgetField, budget)
		}
		return fmt.Errorf("请求参数冲突：按模型硬上限裁剪后的最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请降低思考强度/关闭思考，或切换支持更大输出上限的模型",
			maxField, maxTok, budgetField, budget)
	default:
		return fmt.Errorf("请求参数冲突：最终最大输出上限 %s=%d 必须严格大于思考预算 %s=%d，已在本地拒绝发送。请将最大输出调高至 %d 以上，或降低思考强度/关闭思考",
			maxField, maxTok, budgetField, budget, minRequired)
	}
}
