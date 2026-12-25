// Package toolcontract is the single source of truth for the Tavern host
// tools exposed to the model. Both the direct HTTP kernel and the Pi RPC
// bridge consume these specs so their model-facing definitions cannot drift.
package toolcontract

import (
	"encoding/json"
)

const (
	ToolCardLore      = "card_lore"
	ToolUpdateVars    = "update_vars"
	ToolMemoryStore   = "memory_store"
	ToolRecallHistory = "recall_history"
	ToolPresetTool    = "preset_tool"
	ToolWorkspaceRead = "workspace_read"
)

type Spec struct {
	Name                 string
	Label                string
	Description          string
	Parameters           map[string]any
	ReadOnly             bool
	StrictViewEligible   bool
	StrictViewParameters map[string]any
}

func CanonicalSpecs() []Spec {
	return []Spec{
		{
			Name:               ToolCardLore,
			Label:              "Card Lore",
			Description:        "按关键词检索当前角色卡的世界书（设定、地点、人物、技能、势力、规则）。",
			ReadOnly:           true,
			StrictViewEligible: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索关键词，多个词可用空格分隔"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:               ToolUpdateVars,
			Label:              "Update Variables",
			Description:        "结构化增量更新当前会话的状态栏变量（如好感度、金钱、生命值、位置、物品清单），无需在正文手写变量代码。",
			ReadOnly:           false,
			StrictViewEligible: false,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"patch": map[string]any{"type": "object", "description": "要合并更新的键值对象（设为 null 表示删除该键）"},
				},
				"required": []string{"patch"},
			},
		},
		{
			Name:               ToolMemoryStore,
			Label:              "Memory Store",
			Description:        "检索、保存或遗忘跨回合的重要剧情记忆与事实约定；相同事实不会重复堆积。",
			ReadOnly:           false,
			StrictViewEligible: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": []string{"search", "save", "forget"}},
					"query":      map[string]any{"type": "string", "description": "search 时的查询词"},
					"category":   map[string]any{"type": "string", "description": "save 时的分类，如 promise / event / fact"},
					"content":    map[string]any{"type": "string", "description": "save 时要记住的一句话事实"},
					"importance": map[string]any{"type": "integer", "description": "可选：重要度 1-100（默认 50），影响召回排序"},
					"confidence": map[string]any{"type": "number", "description": "可选：置信度 0-1（默认 0.8）"},
					"id":         map[string]any{"type": "integer", "description": "forget 时要移除的长期记忆编号"},
				},
				"required": []string{"action"},
			},
			StrictViewParameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{"search"}},
					"query":  map[string]any{"type": "string", "description": "search 时的查询词"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:               ToolRecallHistory,
			Label:              "Recall History",
			Description:        "当早先对话已折叠进章节归档时，按楼层区间或关键词翻阅原始逐字对话记录（如核对百楼前的约定台词或细节）。",
			ReadOnly:           true,
			StrictViewEligible: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"start_floor": map[string]any{"type": "integer", "description": "起始楼层号（从 1 开始）"},
					"end_floor":   map[string]any{"type": "integer", "description": "结束楼层号（单次最多查阅 12 楼）"},
					"query":       map[string]any{"type": "string", "description": "可选：按关键词检索已归档旧楼层中的原话"},
				},
			},
		},
		{
			Name:               ToolPresetTool,
			Label:              "Preset Tool",
			Description:        "Invoke a preset-defined custom tool by name. Only use names listed under <available_preset_tools> in the system prompt, and pass their arguments object as the arguments field.",
			ReadOnly:           false,
			StrictViewEligible: false,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":      map[string]any{"type": "string", "description": "Preset tool name from <available_preset_tools>"},
					"arguments": map[string]any{"type": "object", "description": "Arguments object matching the preset tool parameters"},
				},
				"required": []string{"name"},
			},
		},
	}
}

// HostSpecs returns only the four canonical Tavern host tools (no Pi proxy).
func HostSpecs() []Spec {
	specs := CanonicalSpecs()
	out := make([]Spec, 0, len(specs))
	for _, spec := range specs {
		if spec.Name == ToolPresetTool {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func IsHostToolName(name string) bool {
	switch name {
	case ToolCardLore, ToolUpdateVars, ToolMemoryStore, ToolRecallHistory:
		return true
	default:
		return false
	}
}

// IsStrictViewEligible reports whether a tool is on the host's read-only
// strict-view retrieval allowlist.
func IsStrictViewEligible(name string) bool {
	switch name {
	case ToolCardLore, ToolMemoryStore, ToolRecallHistory, ToolWorkspaceRead:
		return true
	default:
		return false
	}
}

// StrictViewSpecs returns the canonical read-only retrieval tool specs exposed
// under strictView, excluding mutating tools and restricting memory_store to
// action="search".
func StrictViewSpecs() []Spec {
	specs := HostSpecs()
	out := make([]Spec, 0, len(specs))
	for _, spec := range specs {
		if !spec.StrictViewEligible {
			continue
		}
		cp := spec
		if cp.StrictViewParameters != nil {
			cp.Parameters = cp.StrictViewParameters
		}
		cp.ReadOnly = true
		out = append(out, cp)
	}
	return out
}

// StrictViewToolNames returns the canonical ordered list of strict-view
// allowlisted retrieval tool names.
func StrictViewToolNames() []string {
	specs := StrictViewSpecs()
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	return names
}

// StrictViewOpenAIToolDefs returns OpenAI-format tool declarations for
// strict-view turns, excluding mutating tools and restricting memory_store to search.
func StrictViewOpenAIToolDefs() []map[string]any {
	specs := StrictViewSpecs()
	defs := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		defs = append(defs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        spec.Name,
				"description": spec.Description,
				"parameters":  spec.Parameters,
			},
		})
	}
	return defs
}

// StrictBridgeSpecsJSON returns the JSON-encoded strict-view tool schemas
// embedded in the Pi RPC bridge so Pi enforces the exact same read-only
// schemas as the Direct HTTP kernel.
func StrictBridgeSpecsJSON() string {
	specs := StrictViewSpecs()
	type bridgeSpec struct {
		Name        string         `json:"name"`
		Label       string         `json:"label"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	}
	out := make([]bridgeSpec, 0, len(specs))
	for _, spec := range specs {
		out = append(out, bridgeSpec{Name: spec.Name, Label: spec.Label, Description: spec.Description, Parameters: spec.Parameters})
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

func OpenAIToolDefs() []map[string]any {
	specs := HostSpecs()
	defs := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		defs = append(defs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        spec.Name,
				"description": spec.Description,
				"parameters":  spec.Parameters,
			},
		})
	}
	return defs
}

// BridgeSpecsJSON is embedded into the generated Pi bridge extension so the
// Pi model-facing tool schemas are identical to the direct kernel contract.
func BridgeSpecsJSON() string {
	specs := CanonicalSpecs()
	type bridgeSpec struct {
		Name        string         `json:"name"`
		Label       string         `json:"label"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	}
	out := make([]bridgeSpec, 0, len(specs))
	for _, spec := range specs {
		out = append(out, bridgeSpec{Name: spec.Name, Label: spec.Label, Description: spec.Description, Parameters: spec.Parameters})
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}
