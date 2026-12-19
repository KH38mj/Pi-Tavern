package agent

import (
	"fmt"
	"regexp"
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
		if cs.SeparateChatHistory && m.Role == "system" {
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
	sysPrefix, sysSuffix := sub(cs.PrefixSystem), sub(cs.SuffixSystem)
	sepLiteral := sub(cs.SquashedSeparatorString)
	var sepRegex *regexp.Regexp
	if cs.EnableSquashedSeparator && cs.SquashedSeparatorRegex && sepLiteral != "" {
		if compiled, err := regexp.Compile(sepLiteral); err == nil {
			sepRegex = compiled
		}
	}
	cleanMarker := func(content string) (string, bool) {
		separate := false
		if cs.EnableSquashedSeparator && sepLiteral != "" {
			if sepRegex != nil {
				if loc := sepRegex.FindStringIndex(content); loc != nil {
					content = content[:loc[0]] + content[loc[1]:]
					separate = true
				}
			} else if strings.Contains(content, sepLiteral) {
				content = strings.ReplaceAll(content, sepLiteral, "")
				separate = true
			}
		}
		if !separate && cs.ParseClewd && strings.Contains(content, "<|no-trans|>") {
			content = strings.ReplaceAll(content, "<|no-trans|>", "")
			separate = true
		}
		return content, separate
	}
	formatPart := func(m chatMsg, content string) string {
		var b strings.Builder
		switch m.Role {
		case "assistant":
			b.WriteString(charPrefix)
			b.WriteString(content)
			b.WriteString(charSuffix)
		case "system":
			b.WriteString(sysPrefix)
			b.WriteString(content)
			b.WriteString(sysSuffix)
		default:
			b.WriteString(userPrefix)
			b.WriteString(content)
			b.WriteString(userSuffix)
		}
		return b.String()
	}
	roleFor := func(defaultRole string) string {
		role := strings.ToLower(strings.TrimSpace(cs.Role))
		if role == "" || role == "follow" {
			role = defaultRole
		}
		if role != "user" && role != "assistant" && role != "system" {
			role = "user"
		}
		return role
	}
	applyPost := func(joined string) (string, error) {
		if cs.SquashedPostScriptEnable && strings.TrimSpace(cs.SquashedPostScript) != "" {
			return runPresetTransformScript(cs.SquashedPostScript, joined)
		}
		return joined, nil
	}

	out := make([]chatMsg, 0, len(prefixMsgs)+len(history))
	out = append(out, prefixMsgs...)
	var merged []string
	mergedLastRole := "user"
	flush := func() error {
		if len(merged) == 0 {
			return nil
		}
		joined := strings.Join(merged, "")
		processed, err := applyPost(joined)
		if err != nil {
			return err
		}
		out = append(out, chatMsg{Role: roleFor(mergedLastRole), Content: processed})
		merged = merged[:0]
		return nil
	}
	squashedCount := 0
	for _, m := range history {
		content, separate := cleanMarker(m.Content)
		if separate {
			formatted := formatPart(m, content)
			if formatted != "" {
				if len(merged) > 0 {
					if err := flush(); err != nil {
						return msgs, 0, false, err
					}
				}
				processed, err := applyPost(formatted)
				if err != nil {
					return msgs, 0, false, err
				}
				out = append(out, chatMsg{Role: roleFor(m.Role), Content: processed})
				squashedCount++
			}
			continue
		}
		merged = append(merged, formatPart(m, content))
		mergedLastRole = m.Role
		squashedCount++
	}
	if err := flush(); err != nil {
		return msgs, 0, false, err
	}
	return out, squashedCount, false, nil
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
