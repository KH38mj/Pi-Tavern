// Package toolcontract is the single source of truth for the Tavern host
// tools exposed to the model. Both the direct HTTP kernel and the Pi RPC
// bridge consume these specs so their model-facing definitions cannot drift.
package toolcontract

import (
	"encoding/json"
)

const (
	ToolCardLore        = "card_lore"
	ToolUpdateVars      = "update_vars"
	ToolMemoryStore     = "memory_store"
	ToolRecallHistory   = "recall_history"
	ToolPresetTool      = "preset_tool"
	ToolWorkspaceList   = "workspace_list"
	ToolWorkspaceRead   = "workspace_read"
	ToolWorkspaceSearch = "workspace_search"
)

type Spec struct {
	Name        string
	Label       string
	Description string
	Parameters  map[string]any
}

func CanonicalSpecs() []Spec {
	return []Spec{
		{
			Name:  ToolCardLore,
			Label: "Card Lore",
			Description: "按关键词检索当前角色卡的世界书（设定、地点、人物、技能、势力、规则）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索关键词，多个词可用空格分隔"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:  ToolUpdateVars,
			Label: "Update Variables",
			Description: "结构化增量更新当前会话的状态栏变量（如好感度、金钱、生命值、位置、物品清单），无需在正文手写变量代码。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"patch": map[string]any{"type": "object", "description": "要合并更新的键值对象（设为 null 表示删除该键）"},
				},
				"required": []string{"patch"},
			},
		},
		{
			Name:  ToolMemoryStore,
			Label: "Memory Store",
			Description: "检索、保存或遗忘跨回合的重要剧情记忆与事实约定；相同事实不会重复堆积。",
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
		},
		{
			Name:  ToolRecallHistory,
			Label: "Recall History",
			Description: "当早先对话已折叠进章节归档时，按楼层区间或关键词翻阅原始逐字对话记录（如核对百楼前的约定台词或细节）。",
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
			Name:  ToolPresetTool,
			Label: "Preset Tool",
			Description: "Invoke a preset-defined custom tool by name. Only use names listed under <available_preset_tools> in the system prompt, and pass their arguments object as the arguments field.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Preset tool name from <available_preset_tools>"},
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

// WorkspaceSpecs returns the opt-in Phase 1 read-only workspace tools exposed only
// when a card explicitly enables hybrid or workspace_first mode with a valid workspace.
func WorkspaceSpecs() []Spec {
	return []Spec{
		{
			Name:        ToolWorkspaceList,
			Label:       "Workspace List",
			Description: "列出当前角色卡只读工作区目录中的静态设定文档与子目录（仅只读，不可写入）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "可选：工作区内的相对目录路径，留空表示根目录"},
				},
			},
		},
		{
			Name:        ToolWorkspaceRead,
			Label:       "Workspace Read",
			Description: "读取当前角色卡只读工作区中的单个静态设定文档内容（如 index.md 或 world/*.md）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "工作区内的相对文件路径"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        ToolWorkspaceSearch,
			Label:       "Workspace Search",
			Description: "按关键词检索当前角色卡只读工作区中的静态设定文档。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索关键词"},
					"limit": map[string]any{"type": "integer", "description": "可选：最多返回条数（默认 8）"},
				},
				"required": []string{"query"},
			},
		},
	}
}

// IsWorkspaceToolName reports whether name is one of the opt-in read-only workspace tools.
func IsWorkspaceToolName(name string) bool {
	switch name {
	case ToolWorkspaceList, ToolWorkspaceRead, ToolWorkspaceSearch:
		return true
	default:
		return false
	}
}

func OpenAIToolDefs() []map[string]any {
	return openAIToolDefsFromSpecs(HostSpecs())
}

// OpenAIToolDefsForMode returns the canonical host tools, appending read-only
// workspace tools only when includeWorkspace is true (never in legacy mode).
func OpenAIToolDefsForMode(includeWorkspace bool) []map[string]any {
	if !includeWorkspace {
		return OpenAIToolDefs()
	}
	specs := append(HostSpecs(), WorkspaceSpecs()...)
	return openAIToolDefsFromSpecs(specs)
}

func openAIToolDefsFromSpecs(specs []Spec) []map[string]any {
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
