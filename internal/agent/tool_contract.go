package agent

const (
	toolCardLore      = "card_lore"
	toolUpdateVars    = "update_vars"
	toolMemoryStore   = "memory_store"
	toolRecallHistory = "recall_history"
)

// toolSpec is the single source of truth for the tools owned by the Tavern host.
// Both the direct HTTP agent loop and the Pi RPC bridge expose this contract.
type toolSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}

func canonicalToolSpecs() []toolSpec {
	return []toolSpec{
		{
			Name:        toolCardLore,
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
			Name:        toolUpdateVars,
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
			Name:        toolMemoryStore,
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
			Name:        toolRecallHistory,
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
	}
}

func isHostToolName(name string) bool {
	switch name {
	case toolCardLore, toolUpdateVars, toolMemoryStore, toolRecallHistory:
		return true
	default:
		return false
	}
}

func openAIToolDefs() []map[string]any {
	specs := canonicalToolSpecs()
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
