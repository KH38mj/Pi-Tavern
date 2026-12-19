package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func presetInjectionArgs(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		if strings.TrimSpace(asString) == "" {
			return "{}"
		}
		return asString
	}
	return trimmed
}

// applyPresetMessageInjections adds enabled SPreset MessageInjections tool
// call/result pairs as few-shot messages right after the leading system prefix.
// Duplicate call ids (the UI keeps multiple draft entries for the same call)
// are de-duplicated so the resulting tool-call protocol remains valid.
func applyPresetMessageInjections(msgs []chatMsg, injections []card.PresetMessageInjection) ([]chatMsg, int, int) {
	if len(injections) == 0 {
		return msgs, 0, 0
	}
	var calls []toolCall
	callNames := make(map[string]string)
	seenCall := make(map[string]bool)
	var results []chatMsg
	seenResult := make(map[string]bool)
	for _, inj := range injections {
		for _, c := range inj.ToolCalls {
			id := strings.TrimSpace(c.ID)
			if id == "" {
				id = fmt.Sprintf("preset_inj_%d", len(calls)+1)
			}
			if seenCall[id] {
				continue
			}
			name := strings.TrimSpace(c.Name)
			if name == "" {
				continue
			}
			seenCall[id] = true
			callNames[id] = name
			calls = append(calls, toolCall{
				ID: id, Type: "function",
				Function: toolFunction{Name: name, Arguments: presetInjectionArgs(c.Arguments)},
			})
		}
		for _, r := range inj.ToolResults {
			id := strings.TrimSpace(r.ToolCallID)
			if id == "" {
				continue
			}
			content := r.Content
			key := id + "\x00" + content
			if seenResult[key] {
				continue
			}
			seenResult[key] = true
			name := strings.TrimSpace(r.Name)
			if name == "" {
				name = callNames[id]
			}
			results = append(results, chatMsg{
				Role: "tool", ToolCallID: id, Name: name, Content: content,
			})
		}
	}
	if len(calls) == 0 {
		return msgs, 0, 0
	}
	// Keep any leading system messages; inserted pair precedes conversation history.
	prefixEnd := 0
	for prefixEnd < len(msgs) && msgs[prefixEnd].Role == "system" {
		prefixEnd++
	}
	out := make([]chatMsg, 0, len(msgs)+1+len(results))
	out = append(out, msgs[:prefixEnd]...)
	out = append(out, chatMsg{Role: "assistant", ToolCalls: calls})
	out = append(out, results...)
	out = append(out, msgs[prefixEnd:]...)
	return out, len(calls), len(results)
}
