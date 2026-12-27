// Package toolcontract is the single source of truth for the Tavern host
// tools exposed to the model. Both the direct HTTP kernel and the Pi RPC
// bridge consume these specs so their model-facing definitions cannot drift.
package toolcontract

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	ToolCardLore        = "card_lore"
	ToolUpdateVars      = "update_vars"
	ToolMemoryStore     = "memory_store"
	ToolRecallHistory   = "recall_history"
	ToolWorkspaceList   = "workspace_list"
	ToolWorkspaceRead   = "workspace_read"
	ToolWorkspaceSearch = "workspace_search"
	ToolPresetTool      = "preset_tool"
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
			Name:               ToolWorkspaceList,
			Label:              "Workspace List",
			Description:        "只读列出当前角色卡工作区（scope=workspace）、.charx 附带文本资料（scope=card）或已批准技能资料（scope=skill）中的允许文件与目录。",
			ReadOnly:           true,
			StrictViewEligible: false,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope":     map[string]any{"type": "string", "enum": []string{"workspace", "card", "skill"}, "description": "逻辑作用域：workspace（默认，当前卡只读工作区）、card（.charx 附带文本资源）或 skill（已批准技能目录）"},
					"subdir":    map[string]any{"type": "string", "description": "可选：相对子目录或路径前缀"},
					"prefix":    map[string]any{"type": "string", "description": "可选：路径前缀过滤（subdir 别名）"},
					"max_depth": map[string]any{"type": "integer", "description": "可选：最大遍历深度（1-3，默认 3）"},
					"skill":     map[string]any{"type": "string", "description": "可选：scope=skill 时指定技能名称或标识"},
				},
			},
		},
		{
			Name:               ToolWorkspaceRead,
			Label:              "Workspace Read",
			Description:        "只读分页读取当前角色卡工作区、.charx 附带文本资料或已批准技能引用文件的 UTF-8 文本内容（受行数与字节上限约束）。",
			ReadOnly:           true,
			StrictViewEligible: false,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope":      map[string]any{"type": "string", "enum": []string{"workspace", "card", "skill"}, "description": "逻辑作用域：workspace（默认）、card 或 skill"},
					"path":       map[string]any{"type": "string", "description": "作用域内的相对文件路径（禁止绝对路径或 ..）"},
					"start_line": map[string]any{"type": "integer", "description": "可选：起始行号（从 1 开始）"},
					"max_lines":  map[string]any{"type": "integer", "description": "可选：最多返回行数（上限 400）"},
					"offset":     map[string]any{"type": "integer", "description": "可选：起始行偏移（start_line 别名）"},
					"limit":      map[string]any{"type": "integer", "description": "可选：最大行数限制（max_lines 别名）"},
					"skill":      map[string]any{"type": "string", "description": "可选：scope=skill 时指定技能名称或标识"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:               ToolWorkspaceSearch,
			Label:              "Workspace Search",
			Description:        "在当前角色卡只读工作区、.charx 附带文本资料或已批准技能资料中按关键词检索匹配的相对路径、行号与片段。",
			ReadOnly:           true,
			StrictViewEligible: false,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":       map[string]any{"type": "string", "description": "检索关键词（不区分大小写）"},
					"scope":       map[string]any{"type": "string", "enum": []string{"workspace", "card", "skill"}, "description": "逻辑作用域：workspace（默认）、card 或 skill"},
					"dir":         map[string]any{"type": "string", "description": "可选：限定搜索的相对子目录"},
					"max_matches": map[string]any{"type": "integer", "description": "可选：最多返回匹配条数（上限 50）"},
					"skill":       map[string]any{"type": "string", "description": "可选：scope=skill 时指定技能名称或标识"},
				},
				"required": []string{"query"},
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

// HostSpecs returns the canonical Tavern host tools (excluding the Pi preset proxy).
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
	case ToolCardLore, ToolUpdateVars, ToolMemoryStore, ToolRecallHistory,
		ToolWorkspaceList, ToolWorkspaceRead, ToolWorkspaceSearch:
		return true
	default:
		return false
	}
}

// WorkspaceSpecs returns the canonical read-only workspace tools from HostSpecs.
func WorkspaceSpecs() []Spec {
	var out []Spec
	for _, spec := range HostSpecs() {
		if IsWorkspaceToolName(spec.Name) {
			out = append(out, spec)
		}
	}
	return out
}

// IsWorkspaceToolName reports whether name is one of the read-only workspace tools.
func IsWorkspaceToolName(name string) bool {
	switch name {
	case ToolWorkspaceList, ToolWorkspaceRead, ToolWorkspaceSearch:
		return true
	default:
		return false
	}
}

// IsRetrievalToolName reports whether name is one of the Tavern host retrieval
// tools (worldbook, history recall, memory store, and read-only workspace tools).
func IsRetrievalToolName(name string) bool {
	switch name {
	case ToolCardLore, ToolRecallHistory, ToolMemoryStore,
		ToolWorkspaceList, ToolWorkspaceRead, ToolWorkspaceSearch:
		return true
	default:
		return false
	}
}

// RetrievalToolNames returns a fresh slice of all canonical host retrieval tool names.
func RetrievalToolNames() []string {
	return []string{
		ToolCardLore,
		ToolRecallHistory,
		ToolMemoryStore,
		ToolWorkspaceList,
		ToolWorkspaceRead,
		ToolWorkspaceSearch,
	}
}

// IsStrictViewEligible reports whether a tool is on the host's read-only
// strict-view retrieval allowlist. Derived directly from CanonicalSpecs so
// tool declarations and runtime checks cannot drift.
func IsStrictViewEligible(name string) bool {
	for _, spec := range HostSpecs() {
		if spec.Name == name {
			return spec.StrictViewEligible
		}
	}
	return false
}

// FilterStrictViewAllowedTools deduplicates and filters requested tool names
// down to those eligible under the canonical strict-view retrieval contract.
func FilterStrictViewAllowedTools(requested []string) []string {
	if len(requested) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, name := range requested {
		if IsStrictViewEligible(name) && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateStrictViewToolCall enforces the canonical strict-view runtime check
// against the turn's declared allowlist and read-only parameter constraints.
func ValidateStrictViewToolCall(name string, rawArgs []byte, allowed []string) error {
	if len(allowed) == 0 {
		return fmt.Errorf("严格视角模式禁用所有工具")
	}
	inAllowlist := false
	for _, candidate := range allowed {
		if candidate == name {
			inAllowlist = true
			break
		}
	}
	if !inAllowlist || !IsStrictViewEligible(name) {
		return fmt.Errorf("严格视角仅允许白名单只读检索工具，已拒绝 %s", name)
	}
	if name == ToolMemoryStore {
		var memArgs struct {
			Action string `json:"action"`
		}
		if len(rawArgs) == 0 || json.Unmarshal(rawArgs, &memArgs) != nil || !strings.EqualFold(strings.TrimSpace(memArgs.Action), "search") {
			return fmt.Errorf("严格视角仅允许 memory_store 的只读 search 操作")
		}
	}
	return nil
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
	return openAIToolDefsFromSpecs(HostSpecs())
}

// OpenAIToolDefsForMode returns the canonical host tools, including read-only
// workspace tools only when includeWorkspace is true.
func OpenAIToolDefsForMode(includeWorkspace bool) []map[string]any {
	if includeWorkspace {
		return OpenAIToolDefs()
	}
	var specs []Spec
	for _, spec := range HostSpecs() {
		if IsWorkspaceToolName(spec.Name) {
			continue
		}
		specs = append(specs, spec)
	}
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
