package agent

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
)

func applyPresetChatSquash(msgs []chatMsg, cs *card.PresetChatSquash, macroEnv *macros.Env) ([]chatMsg, int, bool, error) {
	if cs == nil || !cs.Enabled {
		return msgs, 0, false, nil
	}
	prefixMsgs := make([]chatMsg, 0, 1)
	history := make([]chatMsg, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "system" {
			prefixMsgs = append(prefixMsgs, m)
			continue
		}
		history = append(history, m)
	}
	if len(history) == 0 {
		return msgs, 0, false, nil
	}
	for _, m := range history {
		if len(m.Images) > 0 {
			return msgs, 0, true, nil
		}
	}
	sub := func(s string) string {
		if macroEnv == nil {
			return s
		}
		return macros.SubstituteParams(s, macroEnv)
	}
	userPrefix, userSuffix := sub(cs.UserPrefix), sub(cs.UserSuffix)
	charPrefix, charSuffix := sub(cs.CharPrefix), sub(cs.CharSuffix)
	parts := make([]string, 0, len(history))
	for _, m := range history {
		var b strings.Builder
		if m.Role == "assistant" {
			b.WriteString(charPrefix)
			b.WriteString(m.Content)
			b.WriteString(charSuffix)
		} else {
			b.WriteString(userPrefix)
			b.WriteString(m.Content)
			b.WriteString(userSuffix)
		}
		parts = append(parts, b.String())
	}
	sep := ""
	if cs.EnableSquashedSeparator {
		sep = sub(cs.SquashedSeparatorString)
	}
	joined := strings.Join(parts, sep)
	if p := sub(cs.PrefixSystem); p != "" {
		joined = p + joined
	}
	if s := sub(cs.SuffixSystem); s != "" {
		joined = joined + s
	}
	if cs.SquashedPostScriptEnable && strings.TrimSpace(cs.SquashedPostScript) != "" {
		out, err := runPresetTransformScript(cs.SquashedPostScript, joined)
		if err != nil {
			return msgs, 0, false, err
		}
		joined = out
	}
	role := strings.ToLower(strings.TrimSpace(cs.Role))
	if role == "" || role == "follow" {
		role = history[len(history)-1].Role
	}
	if role != "user" && role != "assistant" && role != "system" {
		role = "user"
	}
	out := make([]chatMsg, 0, len(prefixMsgs)+1)
	out = append(out, prefixMsgs...)
	out = append(out, chatMsg{Role: role, Content: joined})
	return out, len(history), false, nil
}

func runPresetTransformScript(script, content string) (string, error) {
	script = strings.TrimSpace(script)
	if script == "" {
		return content, nil
	}
	rt := presetScriptRuntime()
	expr := strings.TrimSpace(strings.TrimSuffix(script, ";"))
	value, err := rt.RunString("(" + expr + ")")
	if err != nil {
		return content, fmt.Errorf("编译对话压缩后处理脚本失败: %w", err)
	}
	fn, ok := goja.AssertFunction(value)
	if !ok {
		return content, fmt.Errorf("对话压缩后处理脚本不是可调用函数")
	}
	res, err := fn(goja.Undefined(), rt.ToValue(content))
	if err != nil {
		return content, err
	}
	if res != nil {
		if promise, ok := res.Export().(*goja.Promise); ok {
			switch promise.State() {
			case goja.PromiseStateFulfilled:
				res = promise.Result()
			case goja.PromiseStateRejected:
				return content, fmt.Errorf("对话压缩后处理脚本驳回: %v", promise.Result())
			default:
				return content, fmt.Errorf("对话压缩后处理脚本返回未完成的 Promise")
			}
		}
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return content, nil
	}
	if s, ok := res.Export().(string); ok {
		return s, nil
	}
	return res.String(), nil
}
