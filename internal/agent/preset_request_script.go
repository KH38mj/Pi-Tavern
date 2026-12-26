package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/dop251/goja"
)

// presetRequestProcessor executes the SPreset FinalRequestProcessing hook
// `({ request }) => request` inside an isolated goja runtime. Scripts that
// depend on SillyTavern/TavernHelper host APIs we do not emulate yet are
// allowed to throw; the caller falls back to the original request intact.
type presetRequestProcessor struct {
	rt  *goja.Runtime
	fn  goja.Callable
	ctx *goja.Object
}

func newPresetRequestProcessor(ctx context.Context, script string) (*presetRequestProcessor, error) {
	script = strings.TrimSpace(script)
	if script == "" {
		return nil, nil
	}
	if err := validatePresetScriptSize(script); err != nil {
		return nil, fmt.Errorf("编译请求改写脚本失败: %w", err)
	}
	rt := goja.New()
	console := rt.NewObject()
	noop := func(call goja.FunctionCall) goja.Value { return goja.Undefined() }
	for _, name := range []string{"log", "info", "warn", "error", "debug"} {
		_ = console.Set(name, noop)
	}
	_ = rt.Set("console", console)
	sillyCtx := rt.NewObject()
	window := rt.NewObject()
	silly := rt.NewObject()
	_ = silly.Set("getContext", func(call goja.FunctionCall) goja.Value { return sillyCtx })
	_ = window.Set("SillyTavern", silly)
	_ = rt.Set("window", window)
	_ = rt.Set("SillyTavern", silly)
	_ = rt.Set("TavernHelper", rt.NewObject())
	expr := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(script), ";"))
	value, err := runWithGojaTimeout(ctx, rt, presetScriptTimeout, func() (goja.Value, error) {
		return rt.RunString("(" + expr + ")")
	})
	if err != nil {
		return nil, fmt.Errorf("编译请求改写脚本失败: %w", err)
	}
	fn, ok := goja.AssertFunction(value)
	if !ok {
		return nil, fmt.Errorf("请求改写脚本不是可调用函数")
	}
	return &presetRequestProcessor{rt: rt, fn: fn, ctx: sillyCtx}, nil
}

// Process runs the hook and maps a returned OpenAI-style request back into
// chatMsg entries. The boolean reports whether messages actually changed.
func (p *presetRequestProcessor) Process(ctx context.Context, msgs []chatMsg, model, userName, charName, sessionID string, tools []map[string]any) ([]chatMsg, bool, error) {
	if p == nil {
		return msgs, false, nil
	}
	chatArr := make([]any, 0, len(msgs))
	for _, m := range msgs {
		isUser := m.Role == "user"
		name := charName
		if isUser {
			name = userName
		}
		chatArr = append(chatArr, map[string]any{
			"is_user": isUser,
			"name":    name,
			"mes":     m.Content,
			"role":    m.Role,
		})
	}
	_ = p.ctx.Set("name1", userName)
	_ = p.ctx.Set("name2", charName)
	_ = p.ctx.Set("chatId", sessionID)
	_ = p.ctx.Set("chat", p.rt.ToValue(chatArr))
	_ = p.ctx.Set("characters", p.rt.ToValue([]any{map[string]any{"name": charName, "avatar": "", "data": map[string]any{}}}))
	_ = p.ctx.Set("characterId", 0)

	req := map[string]any{
		"model":    model,
		"messages": serializeOpenAIMessages(msgs),
	}
	if len(tools) > 0 {
		req["tools"] = tools
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		return msgs, false, fmt.Errorf("序列化原始请求失败: %w", err)
	}
	reqVal, err := runWithGojaTimeout(ctx, p.rt, presetScriptTimeout, func() (goja.Value, error) {
		return parseJSONInGoja(p.rt, string(rawReq))
	})
	if err != nil {
		return msgs, false, fmt.Errorf("构建沙箱请求对象失败: %w", err)
	}
	arg := p.rt.NewObject()
	_ = arg.Set("request", reqVal)
	res, err := runWithGojaTimeout(ctx, p.rt, presetScriptTimeout, func() (goja.Value, error) {
		return p.fn(goja.Undefined(), arg)
	})
	if err != nil {
		return msgs, false, err
	}
	if res != nil {
		if promise, ok := res.Export().(*goja.Promise); ok {
			switch promise.State() {
			case goja.PromiseStateFulfilled:
				res = promise.Result()
			case goja.PromiseStateRejected:
				if r := promise.Result(); r != nil {
					return msgs, false, fmt.Errorf("异步请求改写脚本驳回: %v", r)
				}
				return msgs, false, fmt.Errorf("异步请求改写脚本驳回")
			default:
				return msgs, false, fmt.Errorf("异步请求改写脚本返回未完成的 Promise")
			}
		}
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return msgs, false, nil
	}
	raw, err := json.Marshal(res.Export())
	if err != nil {
		return msgs, false, fmt.Errorf("序列化改写后的请求失败: %w", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return msgs, false, fmt.Errorf("改写后的请求不是合法 JSON 对象: %w", err)
	}
	rawMsgs, ok := decoded["messages"].([]any)
	if !ok {
		return msgs, false, fmt.Errorf("改写后的请求缺少 messages 数组")
	}
	next := make([]chatMsg, 0, len(rawMsgs))
	for i, item := range rawMsgs {
		m, ok := item.(map[string]any)
		if !ok {
			return msgs, false, fmt.Errorf("改写后的 messages[%d] 不是对象", i)
		}
		role, _ := m["role"].(string)
		role = strings.TrimSpace(role)
		if role == "" {
			return msgs, false, fmt.Errorf("改写后的 messages[%d] 缺少 role", i)
		}
		text := extractRequestContentText(m["content"])
		cm := chatMsg{Role: role, Content: text}
		if s, ok := m["tool_call_id"].(string); ok {
			cm.ToolCallID = s
		}
		if s, ok := m["name"].(string); ok {
			cm.Name = s
		}
		if tcRaw, exists := m["tool_calls"]; exists && tcRaw != nil {
			if b, err := json.Marshal(tcRaw); err == nil {
				_ = json.Unmarshal(b, &cm.ToolCalls)
			}
		}
		// Preserve media attachments when the script left that message untouched.
		if i < len(msgs) && msgs[i].Role == role && len(msgs[i].Images) > 0 {
			origText := msgs[i].Content
			if strings.TrimSpace(origText) == "" {
				origText = "（请查看附带图片）"
			}
			if strings.TrimSpace(text) == strings.TrimSpace(origText) {
				cm.Images = msgs[i].Images
			}
		}
		next = append(next, cm)
	}
	changed := !reflect.DeepEqual(next, msgs)
	return next, changed, nil
}

func extractRequestContentText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			if pm, ok := part.(map[string]any); ok {
				if pm["type"] == "text" || pm["text"] != nil {
					if s, ok := pm["text"].(string); ok {
						b.WriteString(s)
					}
				}
			}
		}
		return b.String()
	default:
		return fmt.Sprint(v)
	}
}
