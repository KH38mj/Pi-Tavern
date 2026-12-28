package store

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
)

// ToolTrace is the shared wire format for streaming, saved turns and swipes.
// A name, a title and even an error string can contain card or model input.
type ToolTrace struct {
	ToolName string `json:"toolName"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

var traceLabels = map[string]string{
	"card_lore": "查阅世界书", "update_vars": "更新状态变量", "memory_store": "长期记忆操作", "recall_history": "翻阅历史楼层",
	"workspace_list": "浏览只读工作区", "workspace_read": "读取只读工作区文档", "workspace_search": "检索只读工作区",
	"worldinfo_auto": "世界书自动激活", "worldinfo_depth": "世界书深度注入", "memory_flashback": "远古原文闪回", "long_term_recall": "长期记忆自动召回",
	"mvu_settle": "MVU 脚本变量自动结算", "context_prefix": "宿主前缀变化", "context_reduce": "缩减可选上下文",
	"preset_tool_binding": "预设工具绑定未装载 · 已跳过", "preset_chat_squash": "预设历史压缩", "preset_message_injections": "预设消息注入",
	"preset_request_script": "预设请求改写", "preset_tool_formatter": "预设工具调用格式化", "preset_tavern_helper": "TavernHelper 请求事件钩子", "preset_output_script": "预输出脚本",
	"declarative_hooks": "声明式钩子",
	"protocol_param_compat": "协议参数兼容处理",
	"pi_skill_read": "Pi 技能读取", "pi_preset_tool": "Pi 预设工具", "pi_mcp": "Pi MCP 工具", "pi_external": "Pi 扩展工具", "other": "其他工具",
}

// Only bounded, host-defined formats survive. No arbitrary prefixes/suffixes.
var safeTraceTitles = map[string]*regexp.Regexp{
	"preset_tavern_helper":  regexp.MustCompile(`^TavernHelper 请求事件钩子已执行 · [0-9]{1,6} 个脚本，[0-9]{1,6} 个跳过$`),
	"preset_chat_squash":    regexp.MustCompile(`^ChatSquash (对话压缩已执行 · 合并 [0-9]{1,6} 条历史|执行失败 · 已保留原历史|已跳过 · 历史含图片以保留多模态附件)$`),
	"preset_request_script": regexp.MustCompile(`^请求改写脚本(已执行 · 已更新本次请求|(编译|执行)失败 · 已回退原请求)$`),
	"context_reduce":        regexp.MustCompile(`^(本地预算不足，(保留前 [0-9]{1,6} 条召回|先移除可选声明式钩子上下文|先移除可选闪回，保留自动召回|移除剩余可选内容)|上游超窗，按授权移除可选闪回和自动召回后重试一次)$`),
	"declarative_hooks":     regexp.MustCompile(`^(声明式钩子（(pre_send|after_response)） · (文件 [0-9]{1,4} 个|规则 [0-9]{1,4} 条|[0-9]{1,7} 字节|跳过 [0-9]{1,4}|拒绝 [0-9]{1,4}|命中 [0-9]{1,4} 条规则)(，(文件 [0-9]{1,4} 个|规则 [0-9]{1,4} 条|[0-9]{1,7} 字节|跳过 [0-9]{1,4}|拒绝 [0-9]{1,4})){0,5}|声明式钩子校验失败 · 已拒绝加载(工作区|预设) hooks\.json)$`),
	"protocol_param_compat": regexp.MustCompile(`^协议参数兼容处理 · (映射 [0-9]{1,2} 项|忽略 [0-9]{1,2} 项|截断 [0-9]{1,2} 项)(，(映射 [0-9]{1,2} 项|忽略 [0-9]{1,2} 项|截断 [0-9]{1,2} 项)){0,2}$`),
}
var safePrefixDetail = regexp.MustCompile(`^(模型或路径|工具声明|系统段（含宏、设定与章节）|既有历史或附件)(、(模型或路径|工具声明|系统段（含宏、设定与章节）|既有历史或附件)){0,3}。保留本轮实际值；不代表上游缓存命中情况。$`)
var safeParamCompatDetail = regexp.MustCompile(`^(openai-completions|openai-responses|openai-codex-responses|anthropic-messages|google-generative-ai|mistral-conversations|unknown)：((temperature|top_p|top_k|frequency_penalty|presence_penalty|max_tokens|stop|seed|reasoningEffort|thinkingConfig|providerParams)( -> (max_tokens|max_completion_tokens|max_output_tokens|maxOutputTokens|maxTokens|stop_sequences|stopSequences|random_seed|randomSeed))?（(已映射|已截断：超过模型上限|已忽略：(协议不支持|模型不支持|协议未确认|与原生思考冲突|不超过思考预算|缺少配置段))）)(；((temperature|top_p|top_k|frequency_penalty|presence_penalty|max_tokens|stop|seed|reasoningEffort|thinkingConfig|providerParams)( -> (max_tokens|max_completion_tokens|max_output_tokens|maxOutputTokens|maxTokens|stop_sequences|stopSequences|random_seed|randomSeed))?（(已映射|已截断：超过模型上限|已忽略：(协议不支持|模型不支持|协议未确认|与原生思考冲突|不超过思考预算|缺少配置段))）)){0,15}$`)

func (tr ToolTrace) Public() ToolTrace {
	name := tr.ToolName
	if _, known := traceLabels[name]; !known {
		switch {
		case strings.HasPrefix(name, "pi_mcp__"):
			name = "pi_mcp"
		case strings.HasPrefix(name, "pi_"):
			name = "pi_external"
		default:
			name = "other"
		}
	}
	out := ToolTrace{ToolName: name, Title: traceLabels[name]}
	if re := safeTraceTitles[name]; re != nil && re.MatchString(tr.Title) {
		out.Title = tr.Title
	}
	if name == "context_prefix" && safePrefixDetail.MatchString(tr.Detail) {
		out.Detail = tr.Detail
	}
	if name == "protocol_param_compat" && safeParamCompatDetail.MatchString(tr.Detail) {
		out.Detail = tr.Detail
	}
	switch tr.Title {
	case "暂存变量更新失败", "暂存长期记忆失败", "暂存遗忘长期记忆失败", "检索长期记忆失败", "保存记忆失败", "删除记忆失败", "记忆受保护，未遗忘", "暂存长期记忆（待提交）", "无痕试玩 · 已隔离长期记忆写入", "无痕试玩 · 已隔离长期记忆删除", "预输出脚本编译失败 · 已回退原文", "工具调用格式化失败 · 已回退原工具调用", "工具调用格式化脚本编译失败 · 已回退原工具调用":
		out.Title = tr.Title
	}
	switch {
	case strings.HasPrefix(tr.Title, "工具调用被拒绝 · ") || tr.Detail == "调用被拒绝":
		out.Detail = "调用被拒绝"
	case strings.HasPrefix(tr.Title, "重复工具调用（幂等重放） · ") || tr.Detail == "已复用同一回合结果":
		out.Detail = "已复用同一回合结果"
	}
	if strings.HasPrefix(name, "pi_") {
		switch tr.Detail {
		case "工具已返回", "工具执行失败", "外部结果未知，禁止自动重放", "运行时资源批准已撤销":
			out.Detail = tr.Detail
		}
	}
	return out
}

// Legacy traces may predate redaction. Project only diagnostic fields; the
// player's text, variables and unknown state extensions must round-trip.
func publicTurnState(state string) string {
	if state == "" || (!strings.Contains(state, `\u`) && !strings.Contains(strings.ToLower(state), "traces")) {
		return state
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(state), &obj) != nil || obj == nil {
		return state
	}
	changed := projectTraces(obj)
	for k, v := range obj {
		if !strings.EqualFold(k, "swipes") {
			continue
		}
		var swipes []json.RawMessage
		if json.Unmarshal(v, &swipes) != nil {
			continue
		}
		dirty := false
		for i, item := range swipes {
			var sw map[string]json.RawMessage
			if json.Unmarshal(item, &sw) == nil && projectTraces(sw) {
				swipes[i], _ = json.Marshal(sw)
				dirty = true
			}
		}
		if dirty {
			obj[k], _ = json.Marshal(swipes)
			changed = true
		}
	}
	if !changed {
		return state
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

// A missing typed field (e.g. postVarsJson on a newly selected swipe)
// is an intentional omission, never an invitation to restore the old value.
func stateKeys[T any]() map[string]bool {
	fields := make(map[string]bool)
	for _, field := range reflect.VisibleFields(reflect.TypeFor[T]()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fields[strings.ToLower(name)] = true
	}
	return fields
}

var turnKeys = stateKeys[TurnState]()
var swipeKeys = stateKeys[SwipeCandidate]()

func preserveExtensions(old, next map[string]json.RawMessage, known map[string]bool) {
	for key, value := range old {
		if !known[strings.ToLower(key)] && next[key] == nil {
			next[key] = value
		}
	}
}

// Keep opaque extensions with their original candidate. Only explicit page
// reordering changes the old slot associated with a surviving candidate.
func projectStoredTurnState(prior, next string, order ...int) string {
	var old, updated map[string]json.RawMessage
	if prior == "" || json.Unmarshal([]byte(prior), &old) != nil || old == nil || json.Unmarshal([]byte(next), &updated) != nil || updated == nil {
		return publicTurnState(next)
	}
	preserveExtensions(old, updated, turnKeys)
	var prev struct {
		Swipes []map[string]json.RawMessage `json:"swipes"`
	}
	var slots []map[string]json.RawMessage
	if updated["swipes"] != nil && json.Unmarshal([]byte(prior), &prev) == nil && len(prev.Swipes) > 0 && json.Unmarshal(updated["swipes"], &slots) == nil {
		for i, slot := range slots {
			j := i
			if len(order) > 0 {
				j = order[i]
			}
			if j >= 0 && j < len(prev.Swipes) && slot != nil {
				preserveExtensions(prev.Swipes[j], slot, swipeKeys)
			}
		}
		updated["swipes"], _ = json.Marshal(slots)
	}
	raw, _ := json.Marshal(updated)
	return publicTurnState(string(raw))
}

func projectTraces(obj map[string]json.RawMessage) bool {
	changed := false
	for k, raw := range obj {
		if !strings.EqualFold(k, "traces") {
			continue
		}
		var records []ToolTrace
		changed = true
		if json.Unmarshal(raw, &records) != nil {
			delete(obj, k)
			continue
		}
		for i, tr := range records {
			records[i] = tr.Public()
		}
		obj[k], _ = json.Marshal(records)
	}
	return changed
}

func (t Turn) MarshalJSON() ([]byte, error) {
	type wire Turn
	t.StateJSON = publicTurnState(t.StateJSON)
	return json.Marshal(wire(t))
}
