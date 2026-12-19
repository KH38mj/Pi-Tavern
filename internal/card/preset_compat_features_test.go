package card

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPresetCompatibilityOnlyWarnsForActiveFeaturesAndNonDefaultSampling(t *testing.T) {
	raw := map[string]any{
		"temperature":        0.9,
		"top_p":              0.95,
		"top_k":              0,
		"min_p":              0,
		"top_a":              0,
		"repetition_penalty": 1.0,
		"openai_max_tokens":  8192,
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "文风"},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": false, "script": ""},
				"ChatSquash": map[string]any{
					"enabled": true, "separate_chat_history": false, "parse_clewd": true,
					"user_prefix": "U:", "char_prefix": "C:",
				},
				"OutputPreprocessing": map[string]any{"enabled": false, "script": ""},
				"ToolBindings": map[string]any{
					"disabled_bind": map[string]any{"enabled": false, "code": "return tool;"},
					"active_bind":   map[string]any{"enabled": true, "code": "return tool;"},
				},
				"MessageInjections": map[string]any{
					"inj1": map[string]any{"enabled": true, "toolCalls": []any{map[string]any{"name": "lookup"}}},
				},
			},
			"tavern_helper": map[string]any{
				"scripts": []map[string]any{
					{"enabled": true, "content": "/* script */", "name": "s1"},
					{"enabled": false, "content": "/* off */", "name": "s2"},
				},
			},
		},
	}
	b, _ := json.Marshal(raw)
	parsed, err := ParsePresetBytes(b, "兼容报告测试")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if len(parsed.Compatibility.SamplingWarnings) != 0 {
		t.Fatalf("default sampling values must not spam warnings: %v", parsed.Compatibility.SamplingWarnings)
	}
	joined := strings.Join(parsed.Compatibility.ScriptWarnings, " | ")
	if strings.Contains(joined, "FinalRequestProcessing") || strings.Contains(joined, "OutputPreprocessing") {
		t.Fatalf("disabled scripts must not be reported as active: %s", joined)
	}
	for _, want := range []string{"TavernHelper 预设脚本（1 个已启用）"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("compatibility report missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "工具绑定") {
		t.Fatalf("enabled ToolBindings are now merged into the host tool table and must not be reported as unmapped: %s", joined)
	}
	if len(parsed.Scripts.MessageInjections) != 1 || len(parsed.Scripts.MessageInjections[0].ToolCalls) != 1 {
		t.Fatalf("enabled MessageInjections not extracted: %+v", parsed.Scripts.MessageInjections)
	}
	if parsed.Scripts.ChatSquash == nil || !parsed.Scripts.ChatSquash.Enabled || parsed.Scripts.ChatSquash.UserPrefix != "U:" {
		t.Fatalf("enabled ChatSquash not extracted: %+v", parsed.Scripts.ChatSquash)
	}
	if len(parsed.Scripts.ToolBindings) != 1 || parsed.Scripts.ToolBindings[0].UUID != "active_bind" {
		t.Fatalf("enabled ToolBinding not extracted: %+v", parsed.Scripts.ToolBindings)
	}
}
