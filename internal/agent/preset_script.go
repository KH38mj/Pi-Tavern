package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

// presetOutputProcessor executes a SillyTavern / SPreset OutputPreprocessing
// function of the shape ({ buffer, final, state }) => ({ output, hold, state }).
// It isolates each preset script in its own goja runtime and holds partial
// output across streaming deltas exactly like the preset contract expects.
type presetOutputProcessor struct {
	rt      *goja.Runtime
	fn      goja.Callable
	state   goja.Value
	pending string
	broken  bool
}

func newPresetOutputProcessor(ctx context.Context, script string) (*presetOutputProcessor, error) {
	script = strings.TrimSpace(script)
	if script == "" {
		return nil, nil
	}
	if err := validatePresetScriptSize(script); err != nil {
		return nil, fmt.Errorf("编译预输出脚本失败: %w", err)
	}
	rt := goja.New()
	console := rt.NewObject()
	noop := func(call goja.FunctionCall) goja.Value { return goja.Undefined() }
	_ = console.Set("log", noop)
	_ = console.Set("info", noop)
	_ = console.Set("warn", noop)
	_ = console.Set("error", noop)
	_ = console.Set("debug", noop)
	_ = rt.Set("console", console)
	_ = rt.Set("window", rt.NewObject())

	value, err := runWithGojaTimeout(ctx, rt, presetScriptTimeout, func() (goja.Value, error) {
		return rt.RunString("(" + script + ")")
	})
	if err != nil {
		return nil, fmt.Errorf("编译预输出脚本失败: %w", err)
	}
	fn, ok := goja.AssertFunction(value)
	if !ok {
		return nil, fmt.Errorf("预输出脚本不是可调用函数")
	}
	return &presetOutputProcessor{
		rt:    rt,
		fn:    fn,
		state: rt.NewObject(),
	}, nil
}

// Feed accepts one raw streaming chunk (or an empty chunk with final=true to
// flush) and returns the text that should be shown and persisted.
func (p *presetOutputProcessor) Feed(ctx context.Context, delta string, final bool) string {
	if p == nil {
		return delta
	}
	buffer := p.pending + delta
	p.pending = ""
	if p.broken {
		return buffer
	}
	arg := p.rt.NewObject()
	_ = arg.Set("buffer", buffer)
	_ = arg.Set("final", final)
	_ = arg.Set("state", p.state)
	res, err := runWithGojaTimeout(ctx, p.rt, presetScriptTimeout, func() (goja.Value, error) {
		return p.fn(goja.Undefined(), arg)
	})
	if err != nil || goja.IsUndefined(res) || goja.IsNull(res) {
		p.broken = true
		return buffer
	}
	obj := res.ToObject(p.rt)
	output := ""
	if v := obj.Get("output"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		output = v.String()
	}
	hold := ""
	if v := obj.Get("hold"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		hold = v.String()
	}
	if st := obj.Get("state"); st != nil && !goja.IsUndefined(st) && !goja.IsNull(st) {
		p.state = st
	}
	if final {
		// Never lose trailing held text on final flush.
		output += hold
		p.pending = ""
	} else {
		p.pending = hold
	}
	return output
}

// Flush exposes any held text when the script failed mid-stream.
func (p *presetOutputProcessor) Flush() string {
	if p == nil || p.pending == "" {
		return ""
	}
	out := p.pending
	p.pending = ""
	return out
}
