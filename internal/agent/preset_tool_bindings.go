package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dop251/goja"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

// presetToolRuntime hosts one enabled SPreset ToolBindings tool. The binding's
// code returns `{ name, description, parameters, action }`; the action usually
// returns a JSON string result for the model.
type presetToolRuntime struct {
	rt      *goja.Runtime
	name    string
	desc    string
	params  map[string]any
	action  goja.Callable
	display string
}

func presetScriptRuntime() *goja.Runtime {
	rt := goja.New()
	console := rt.NewObject()
	noop := func(call goja.FunctionCall) goja.Value { return goja.Undefined() }
	for _, name := range []string{"log", "info", "warn", "error", "debug"} {
		_ = console.Set(name, noop)
	}
	_ = rt.Set("console", console)
	ctx := rt.NewObject()
	window := rt.NewObject()
	silly := rt.NewObject()
	_ = silly.Set("getContext", func(call goja.FunctionCall) goja.Value { return ctx })
	_ = window.Set("SillyTavern", silly)
	_ = rt.Set("window", window)
	_ = rt.Set("SillyTavern", silly)
	_ = rt.Set("TavernHelper", rt.NewObject())
	return rt
}

func compilePresetToolRuntimes(ctx context.Context, bindings []card.PresetToolBinding) ([]*presetToolRuntime, []string) {
	out := make([]*presetToolRuntime, 0, len(bindings))
	warnings := make([]string, 0)
	seen := make(map[string]bool)
	for _, b := range bindings {
		if err := validatePresetScriptSize(b.Code); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: 编译失败: %v", b.Name, err))
			continue
		}
		rt := presetScriptRuntime()
		value, err := runWithGojaTimeout(ctx, rt, presetScriptTimeout, func() (goja.Value, error) {
			return rt.RunString("(function(){\n" + b.Code + "\n})()")
		})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: 编译失败: %v", b.Name, err))
			continue
		}
		if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
			warnings = append(warnings, fmt.Sprintf("%s: 代码未返回工具对象", b.Name))
			continue
		}
		obj := value.ToObject(rt)
		name := strings.TrimSpace(obj.Get("name").String())
		if name == "" {
			name = strings.TrimSpace(b.Name)
		}
		if name == "" {
			warnings = append(warnings, "工具绑定缺少 name")
			continue
		}
		if seen[name] {
			warnings = append(warnings, fmt.Sprintf("%s: 与已注册工具重名，已跳过", name))
			continue
		}
		action, ok := goja.AssertFunction(obj.Get("action"))
		if !ok {
			warnings = append(warnings, fmt.Sprintf("%s: action 不是可调用函数", name))
			continue
		}
		desc := strings.TrimSpace(obj.Get("description").String())
		if desc == "" {
			desc = b.Description
		}
		params := map[string]any{"type": "object", "properties": map[string]any{}}
		if pv := obj.Get("parameters"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
			if raw, mErr := json.Marshal(pv.Export()); mErr == nil {
				var decoded map[string]any
				if json.Unmarshal(raw, &decoded) == nil && decoded != nil {
					params = decoded
				}
			}
		}
		seen[name] = true
		out = append(out, &presetToolRuntime{
			rt: rt, name: name, desc: desc, params: params, action: action, display: strings.TrimSpace(b.DisplayName),
		})
	}
	return out, warnings
}

func presetToolDefs(runtimes []*presetToolRuntime) []map[string]any {
	if len(runtimes) == 0 {
		return nil
	}
	defs := make([]map[string]any, 0, len(runtimes))
	for _, rt := range runtimes {
		defs = append(defs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        rt.name,
				"description": rt.desc,
				"parameters":  rt.params,
			},
		})
	}
	return defs
}

func presetToolRuntimeMap(runtimes []*presetToolRuntime) map[string]*presetToolRuntime {
	if len(runtimes) == 0 {
		return nil
	}
	m := make(map[string]*presetToolRuntime, len(runtimes))
	for _, rt := range runtimes {
		m[rt.name] = rt
	}
	return m
}

func (p *presetToolRuntime) invoke(ctx context.Context, argsJSON string) (string, error) {
	if p == nil || p.action == nil {
		return "", fmt.Errorf("预设工具未初始化")
	}
	argsJSON = strings.TrimSpace(argsJSON)
	if argsJSON == "" {
		argsJSON = "{}"
	}
	var decoded any
	if err := json.Unmarshal([]byte(argsJSON), &decoded); err != nil {
		return "", fmt.Errorf("工具参数不是合法 JSON: %w", err)
	}
	argVal := p.rt.ToValue(decoded)
	res, err := runWithGojaTimeout(ctx, p.rt, presetScriptTimeout, func() (goja.Value, error) {
		return p.action(goja.Undefined(), argVal)
	})
	if err != nil {
		return "", err
	}
	if res != nil {
		if promise, ok := res.Export().(*goja.Promise); ok {
			switch promise.State() {
			case goja.PromiseStateFulfilled:
				res = promise.Result()
			case goja.PromiseStateRejected:
				if r := promise.Result(); r != nil {
					return "", fmt.Errorf("异步工具驳回: %v", r)
				}
				return "", fmt.Errorf("异步工具驳回")
			default:
				return "", fmt.Errorf("异步工具仍处于 Promise Pending（当前不支持需要外部异步等待的工具）")
			}
		}
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return "", nil
	}
	if s, ok := res.Export().(string); ok {
		return s, nil
	}
	raw, err := json.Marshal(res.Export())
	if err != nil {
		return res.String(), nil
	}
	return string(raw), nil
}
