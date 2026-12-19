package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

const tavernHelperMaxScriptBytes = 512 * 1024

// runPresetTavernHelperHooks executes enabled preset TavernHelper scripts in an
// isolated, DOM-less goja sandbox and lets them observe/mutate the OpenAI-style
// request through the standard CHAT_COMPLETION_SETTINGS_READY event. Scripts
// that require a real browser DOM fail safely and are skipped; request hooks
// that only use events/context still work.
func runPresetTavernHelperHooks(scripts []card.PresetTavernHelperScript, model string, msgs []chatMsg, stops []string) ([]chatMsg, []string, int, int, []string) {
	if len(scripts) == 0 {
		return msgs, stops, 0, 0, nil
	}
	currentMsgs := msgs
	currentStops := append([]string(nil), stops...)
	hooked := 0
	skipped := 0
	var warnings []string
	for _, script := range scripts {
		if strings.TrimSpace(script.Content) == "" || len(script.Content) > tavernHelperMaxScriptBytes {
			skipped++
			continue
		}
		nextMsgs, nextStops, fired, err := runOneTavernHelperScript(script, model, currentMsgs, currentStops)
		if err != nil {
			skipped++
			if len(warnings) < 6 {
				name := strings.TrimSpace(script.Name)
				if name == "" {
					name = script.ID
				}
				warnings = append(warnings, fmt.Sprintf("TavernHelper %s: %v", name, err))
			}
			continue
		}
		if fired {
			hooked++
			currentMsgs = nextMsgs
			currentStops = nextStops
		}
	}
	return currentMsgs, currentStops, hooked, skipped, warnings
}

func runOneTavernHelperScript(script card.PresetTavernHelperScript, model string, msgs []chatMsg, stops []string) ([]chatMsg, []string, bool, error) {
	rt := goja.New()
	handlers := map[string][]goja.Callable{}
	eventNames := map[string]string{}

	noop := func(call goja.FunctionCall) goja.Value { return goja.Undefined() }
	makeStub := func() *goja.Object {
		obj := rt.NewObject()
		for _, name := range []string{"on", "off", "one", "append", "appendTo", "prepend", "before", "after", "remove", "empty", "html", "text", "val", "prop", "attr", "css", "find", "filter", "each", "trigger", "show", "hide", "toggle", "removeClass", "addClass", "hasClass", "click", "change", "input", "ready", "focus", "blur", "modal", "fadeIn", "fadeOut", "parent", "children", "closest", "first", "last", "eq", "slice", "get", "index", "is", "data", "removeAttr", "width", "height", "animate", "stop", "scrollTop", "scrollLeft", "insertBefore", "insertAfter", "wrap", "replaceWith", "detach", "clone"} {
			_ = obj.Set(name, func(call goja.FunctionCall) goja.Value { return obj })
		}
		_ = obj.Set("length", 0)
		_ = obj.Set("style", makePlainStub(rt))
		_ = obj.Set("classList", makeClassListStub(rt))
		return obj
	}
	jq := makeStub()
	jqFn := rt.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 {
			if fn, ok := goja.AssertFunction(call.Arguments[0]); ok {
				_, _ = fn(goja.Undefined())
			}
		}
		return jq
	})
	_ = rt.Set("$", jqFn)
	_ = rt.Set("jQuery", jqFn)
	document := makeDocumentStub(rt, makeStub)
	_ = rt.Set("document", document)
	_ = rt.Set("window", rt.GlobalObject())
	_ = rt.Set("self", rt.GlobalObject())
	_ = rt.Set("top", rt.GlobalObject())
	_ = rt.Set("parent", rt.GlobalObject())
	_ = rt.GlobalObject().Set("document", document)
	_ = rt.Set("localStorage", makeStorageStub(rt))
	_ = rt.Set("sessionStorage", makeStorageStub(rt))
	console := rt.NewObject()
	for _, k := range []string{"log", "info", "warn", "error", "debug"} {
		_ = console.Set(k, noop)
	}
	_ = rt.Set("console", console)
	_ = rt.Set("fetch", func(call goja.FunctionCall) goja.Value {
		v, err := rt.RunString("Promise.reject(new Error('network disabled in preset sandbox'))")
		if err != nil {
			return goja.Undefined()
		}
		return v
	})
	_ = rt.Set("setTimeout", noop)
	_ = rt.Set("setInterval", noop)
	_ = rt.Set("clearTimeout", noop)
	_ = rt.Set("clearInterval", noop)
	_ = rt.Set("requestAnimationFrame", noop)
	_ = rt.Set("toastr", makePlainStub(rt))
	_ = rt.Set("alert", noop)
	_ = rt.Set("confirm", func(goja.FunctionCall) goja.Value { return rt.ToValue(true) })
	_ = rt.Set("prompt", func(goja.FunctionCall) goja.Value { return rt.ToValue("") })

	register := func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			return goja.Undefined()
		}
		name := call.Arguments[0].String()
		if fn, ok := goja.AssertFunction(call.Arguments[1]); ok {
			handlers[name] = append(handlers[name], fn)
		}
		return goja.Undefined()
	}
	eventSource := rt.NewObject()
	_ = eventSource.Set("on", register)
	_ = eventSource.Set("makeLast", register)
	_ = eventSource.Set("makeFirst", register)
	_ = eventSource.Set("once", register)
	_ = eventSource.Set("removeListener", noop)
	_ = eventSource.Set("emit", noop)
	_ = eventSource.Set("emitAndWait", noop)
	_ = rt.Set("eventSource", eventSource)
	_ = rt.Set("eventOn", register)
	_ = rt.Set("eventOnce", register)
	_ = rt.Set("eventMakeLast", register)
	_ = rt.Set("eventMakeFirst", register)
	_ = rt.Set("eventRemoveListener", noop)
	_ = rt.Set("eventEmit", noop)
	ev := rt.NewObject()
	for key, val := range map[string]string{
		"CHAT_COMPLETION_SETTINGS_READY": "chat_completion_settings_ready",
		"CHAT_COMPLETION_PROMPT_READY":   "chat_completion_prompt_ready",
		"GENERATION_AFTER_COMMANDS":      "generation_after_commands",
		"GENERATION_STARTED":             "generation_started",
		"GENERATION_ENDED":               "generation_ended",
		"MESSAGE_SENT":                   "message_sent",
		"MESSAGE_RECEIVED":               "message_received",
		"CHAT_CHANGED":                   "chat_changed",
	} {
		_ = ev.Set(key, val)
		eventNames[key] = val
	}
	_ = rt.Set("tavern_events", ev)
	_ = rt.Set("event_types", ev)
	_ = rt.Set("event_types", ev)

	ctx := rt.NewObject()
	_ = ctx.Set("eventSource", eventSource)
	_ = ctx.Set("chatCompletionSettings", rt.NewObject())
	_ = ctx.Set("extensionSettings", rt.NewObject())
	_ = ctx.Set("chat", rt.ToValue([]any{}))
	_ = ctx.Set("substituteParams", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 {
			return call.Arguments[0]
		}
		return rt.ToValue("")
	})
	_ = ctx.Set("getRequestHeaders", func(goja.FunctionCall) goja.Value { return rt.ToValue(map[string]any{}) })
	_ = ctx.Set("saveChat", func(goja.FunctionCall) goja.Value { return rt.ToValue(map[string]any{}) })
	_ = ctx.Set("saveSettingsDebounced", noop)
	_ = ctx.Set("reloadCurrentChat", noop)
	silly := rt.NewObject()
	_ = silly.Set("mainApi", "openai")
	_ = silly.Set("getContext", func(goja.FunctionCall) goja.Value { return ctx })
	_ = rt.Set("SillyTavern", silly)
	_ = rt.GlobalObject().Set("SillyTavern", silly)
	th := rt.NewObject()
	for _, name := range []string{"eventOn", "eventMakeLast", "eventMakeFirst", "eventEmit", "getVariables", "setVariables", "replaceVariables", "getLorebookEntries", "setLorebookEntries", "injectPrompts", "uninjectPrompts"} {
		_ = th.Set(name, noop)
	}
	_ = rt.Set("TavernHelper", th)

	timer := time.AfterFunc(500*time.Millisecond, func() { rt.Interrupt("preset script timeout") })
	defer func() {
		timer.Stop()
		rt.ClearInterrupt()
	}()
	if _, err := rt.RunString("(function(){\n" + script.Content + "\n})();"); err != nil {
		if strings.Contains(err.Error(), "timeout") {
			return msgs, stops, false, fmt.Errorf("执行超时")
		}
		return msgs, stops, false, err
	}
	evName := eventNames["CHAT_COMPLETION_SETTINGS_READY"]
	list := handlers[evName]
	if len(list) == 0 {
		// Script had no request hook; it is a browser UI extension.
		return msgs, stops, false, nil
	}
	genMap := map[string]any{
		"model":    model,
		"messages": serializeOpenAIMessages(msgs),
		"stop":     stops,
		"stream":   true,
	}
	rawGen, _ := json.Marshal(genMap)
	genVal, err := rt.RunString("(" + string(rawGen) + ")")
	if err != nil {
		return msgs, stops, false, fmt.Errorf("构建事件参数失败: %w", err)
	}
	_ = rt.Set("__pt_generate_data", genVal)
	fired := false
	var hookErr error
	for _, fn := range list {
		fired = true
		res, callErr := fn(goja.Undefined(), genVal)
		if callErr != nil {
			hookErr = callErr
			continue
		}
		if res != nil {
			if promise, ok := res.Export().(*goja.Promise); ok {
				switch promise.State() {
				case goja.PromiseStateFulfilled:
					_ = promise.Result()
				case goja.PromiseStateRejected:
					if r := promise.Result(); r != nil {
						hookErr = fmt.Errorf("%v", r)
					}
				}
			}
		}
	}
	if hookErr != nil && !fired {
		return msgs, stops, false, hookErr
	}
	encoded, err := rt.RunString("JSON.stringify(__pt_generate_data)")
	if err != nil || encoded == nil || goja.IsUndefined(encoded) || goja.IsNull(encoded) {
		return msgs, stops, fired, hookErr
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(encoded.String()), &decoded); err != nil {
		return msgs, stops, fired, hookErr
	}
	nextMsgs := msgs
	if rawMsgs, ok := decoded["messages"].([]any); ok {
		converted, ok := chatMsgsFromOpenAIArray(rawMsgs, msgs)
		if ok {
			nextMsgs = converted
		}
	}
	nextStops := stops
	if rawStops, ok := decoded["stop"].([]any); ok {
		nextStops = make([]string, 0, len(rawStops))
		for _, item := range rawStops {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				nextStops = append(nextStops, s)
			}
		}
	}
	return nextMsgs, nextStops, fired, hookErr
}

func makePlainStub(rt *goja.Runtime) *goja.Object {
	obj := rt.NewObject()
	noop := func(call goja.FunctionCall) goja.Value { return obj }
	for _, name := range []string{"setProperty", "removeProperty", "add", "remove", "toggle", "contains", "appendChild", "removeChild", "insertBefore", "addEventListener", "removeEventListener", "dispatchEvent", "setAttribute", "getAttribute", "removeAttribute", "focus", "click"} {
		_ = obj.Set(name, noop)
	}
	return obj
}

func makeClassListStub(rt *goja.Runtime) *goja.Object {
	obj := rt.NewObject()
	for _, name := range []string{"add", "remove", "toggle", "contains", "replace"} {
		_ = obj.Set(name, func(call goja.FunctionCall) goja.Value { return rt.ToValue(false) })
	}
	return obj
}

func makeStorageStub(rt *goja.Runtime) *goja.Object {
	obj := rt.NewObject()
	data := map[string]string{}
	_ = obj.Set("getItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Null()
		}
		if v, ok := data[call.Arguments[0].String()]; ok {
			return rt.ToValue(v)
		}
		return goja.Null()
	})
	_ = obj.Set("setItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) >= 2 {
			data[call.Arguments[0].String()] = call.Arguments[1].String()
		}
		return goja.Undefined()
	})
	_ = obj.Set("removeItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 {
			delete(data, call.Arguments[0].String())
		}
		return goja.Undefined()
	})
	_ = obj.Set("clear", func(goja.FunctionCall) goja.Value { data = map[string]string{}; return goja.Undefined() })
	return obj
}

func makeDocumentStub(rt *goja.Runtime, makeStub func() *goja.Object) *goja.Object {
	doc := makeStub()
	_ = doc.Set("getElementById", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("querySelector", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("querySelectorAll", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("createElement", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("createTextNode", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("createDocumentFragment", func(call goja.FunctionCall) goja.Value { return makeStub() })
	_ = doc.Set("head", makeStub())
	_ = doc.Set("body", makeStub())
	_ = doc.Set("documentElement", makeStub())
	_ = doc.Set("readyState", "complete")
	_ = doc.Set("title", "")
	return doc
}

func chatMsgsFromOpenAIArray(rawMsgs []any, prev []chatMsg) ([]chatMsg, bool) {
	next := make([]chatMsg, 0, len(rawMsgs))
	for i, item := range rawMsgs {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		role, _ := m["role"].(string)
		role = strings.TrimSpace(role)
		if role == "" {
			return nil, false
		}
		cm := chatMsg{Role: role, Content: extractRequestContentText(m["content"])}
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
		if i < len(prev) && prev[i].Role == role && len(prev[i].Images) > 0 {
			if strings.TrimSpace(extractRequestContentText(m["content"])) == strings.TrimSpace(prev[i].Content) {
				cm.Images = prev[i].Images
			}
		}
		next = append(next, cm)
	}
	return next, true
}
