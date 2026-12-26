package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

// presetToolCallFormatter executes SPreset OutputPreprocessing.toolCallFormatter
// of the shape ({ calls, defaultText }) => string. It turns consumed reply-tool
// calls (e.g. soliumbra_reply) into the visible prose payload expected by the
// preset instead of running them as host tools.
type presetToolCallFormatter struct {
	rt *goja.Runtime
	fn goja.Callable
}

func newPresetToolCallFormatter(ctx context.Context, script string) (*presetToolCallFormatter, error) {
	script = strings.TrimSpace(script)
	if script == "" {
		return nil, nil
	}
	if err := validatePresetScriptSize(script); err != nil {
		return nil, fmt.Errorf("编译工具调用格式化脚本失败: %w", err)
	}
	rt := presetScriptRuntime()
	expr := strings.TrimSpace(strings.TrimSuffix(script, ";"))
	value, err := runWithGojaTimeout(ctx, rt, presetScriptTimeout, func() (goja.Value, error) {
		return rt.RunString("(" + expr + ")")
	})
	if err != nil {
		return nil, fmt.Errorf("编译工具调用格式化脚本失败: %w", err)
	}
	fn, ok := goja.AssertFunction(value)
	if !ok {
		return nil, fmt.Errorf("工具调用格式化脚本不是可调用函数")
	}
	return &presetToolCallFormatter{rt: rt, fn: fn}, nil
}

func (f *presetToolCallFormatter) Format(ctx context.Context, calls []toolCall, defaultText string) (string, error) {
	if f == nil {
		return defaultText, nil
	}
	arr := make([]any, 0, len(calls))
	for _, tc := range calls {
		var parsedArgs any = tc.Function.Arguments
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			var decoded any
			if json.Unmarshal([]byte(tc.Function.Arguments), &decoded) == nil {
				parsedArgs = decoded
			}
		}
		arr = append(arr, map[string]any{
			"id":        tc.ID,
			"name":      tc.Function.Name,
			"arguments": parsedArgs,
			"function": map[string]any{
				"name":      tc.Function.Name,
				"arguments": tc.Function.Arguments,
			},
		})
	}
	arg := f.rt.NewObject()
	_ = arg.Set("calls", f.rt.ToValue(arr))
	_ = arg.Set("defaultText", defaultText)
	_ = arg.Set("provider", "openai")
	_ = arg.Set("stream", true)
	_ = arg.Set("final", true)
	_ = arg.Set("channel", "chat")
	res, err := runWithGojaTimeout(ctx, f.rt, presetScriptTimeout, func() (goja.Value, error) {
		return f.fn(goja.Undefined(), arg)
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
				return "", fmt.Errorf("工具调用格式化脚本驳回: %v", promise.Result())
			default:
				return "", fmt.Errorf("工具调用格式化脚本返回未完成的 Promise")
			}
		}
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return defaultText, nil
	}
	if obj, ok := res.(*goja.Object); ok {
		for _, key := range []string{"output", "text", "content"} {
			if v := obj.Get(key); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				return v.String(), nil
			}
		}
	}
	return res.String(), nil
}
