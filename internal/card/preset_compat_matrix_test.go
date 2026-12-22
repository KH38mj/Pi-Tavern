package card

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPresetCompatMatrixExecutedVsUnexecutedScripts(t *testing.T) {
	lwbScript := "window.__lwb = 'LWB_SENTINEL'; throw new Error('LWB_EXECUTED');"
	raw := map[string]any{
		"temperature": 0.7,
		"stop":        []string{"</END>"},
		"prompts": []map[string]any{
			{"identifier": "pre_cafe", "name": "咖啡文风", "role": "system", "content": "雨夜咖啡店文风", "enabled": true},
			{"identifier": "chatHistory", "name": "Chat History", "marker": true, "enabled": true},
		},
		"prompt_order": []map[string]any{
			{"character_id": 100001, "order": []map[string]any{
				{"identifier": "pre_cafe", "enabled": true},
				{"identifier": "chatHistory", "enabled": true},
			}},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": true, "script": "({ request }) => request"},
				"OutputPreprocessing": map[string]any{
					"enabled": true, "script": "(text) => text", "consumeToolCalls": true,
					"toolCallFormatter": map[string]any{"enabled": true, "script": "(c) => c"},
				},
				"ChatSquash": map[string]any{"enabled": true, "role": "system", "stop_string": "</SQUASH>"},
				"ToolBindings": map[string]any{
					"menu_binding": map[string]any{
						"enabled": true,
						"code":    "return { name: 'menu_lookup', description: '查询咖啡菜单', parameters: { type: 'object' }, action: () => '美式 18 元' };",
						"form":    map[string]any{"name": "menu_lookup", "displayName": "菜单查询", "description": "合成咖啡店工具"},
					},
					"disabled_binding": map[string]any{"enabled": false, "code": "throw new Error('DISABLED_BINDING')"},
				},
				"MessageInjections": map[string]any{
					"inj1": map[string]any{
						"enabled":     true,
						"toolCalls":   []map[string]any{{"id": "inj_call_1", "name": "menu_lookup", "arguments": map[string]any{"item": "拿铁"}}},
						"toolResults": []map[string]any{{"toolCallId": "inj_call_1", "name": "menu_lookup", "content": "美式 18 元"}},
					},
					"inj_disabled": map[string]any{
						"enabled":   false,
						"toolCalls": []map[string]any{{"id": "DISABLED_INJ", "name": "disabled_tool", "arguments": map[string]any{}}},
					},
				},
			},
			"tavern_helper": map[string]any{
				"scripts": []map[string]any{
					{"id": "th_enabled", "name": "启用请求钩子", "enabled": true, "content": "eventMakeLast(tavern_events.CHAT_COMPLETION_SETTINGS_READY, gd => { gd.stop = ['<CAFE_STOP>']; });"},
					{"id": "th_disabled", "name": "禁用钩子", "enabled": false, "content": "throw new Error('DISABLED_TH')"},
				},
			},
			"LittleWhiteBox": map[string]any{
				"enabled": true,
				"script":  lwbScript,
				"padding": strings.Repeat("x", 320),
			},
		},
	}
	rawBytes, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal preset: %v", err)
	}
	parsed, err := ParsePresetBytes(rawBytes, "合成咖啡店矩阵预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}

	scripts := parsed.Scripts
	if !strings.Contains(scripts.FinalRequestProcessing, "request") {
		t.Fatalf("FinalRequestProcessing not extracted (executed via goja): %q", scripts.FinalRequestProcessing)
	}
	if scripts.OutputPreprocessing == "" || scripts.OutputToolCallFormatter == "" || !scripts.ConsumeToolCalls {
		t.Fatalf("OutputPreprocessing fields not extracted: %+v", scripts.OutputPreprocessing)
	}
	if scripts.ChatSquash == nil || !scripts.ChatSquash.Enabled || scripts.ChatSquash.StopString != "</SQUASH>" {
		t.Fatalf("ChatSquash not extracted: %+v", scripts.ChatSquash)
	}
	if len(scripts.ToolBindings) != 1 || scripts.ToolBindings[0].Name != "menu_lookup" || scripts.ToolBindings[0].Description != "合成咖啡店工具" {
		t.Fatalf("ToolBindings executed-vs-disabled extraction wrong: %+v", scripts.ToolBindings)
	}
	if len(scripts.MessageInjections) != 1 || len(scripts.MessageInjections[0].ToolCalls) != 1 || scripts.MessageInjections[0].ToolCalls[0].ID != "inj_call_1" {
		t.Fatalf("MessageInjections extraction wrong: %+v", scripts.MessageInjections)
	}
	if len(scripts.TavernHelperScripts) != 1 || scripts.TavernHelperScripts[0].ID != "th_enabled" {
		t.Fatalf("TavernHelperScripts extraction wrong: %+v", scripts.TavernHelperScripts)
	}
	if parsed.Sampling.Stop == nil || len(parsed.Sampling.Stop) != 1 || parsed.Sampling.Stop[0] != "</END>" {
		t.Fatalf("stop sampling not mapped: %+v", parsed.Sampling.Stop)
	}

	// Compatibility report must separate executed hooks, direct-path-only request
	// hooks, and browser-only scripts that are never executed by the backend.
	warns := strings.Join(parsed.Compatibility.ScriptWarnings, "\n")
	for _, want := range []string{"FinalRequestProcessing", "goja", "直连与 Pi", "TavernHelper 预设脚本（1 个已启用）", "仅在直连路径执行", "Pi 路径不执行", "小白X", "直连与 Pi 路径均不执行"} {
		if !strings.Contains(warns, want) {
			t.Fatalf("compatibility warnings missing %q; got %q", want, warns)
		}
	}
	if !parsed.HasRequestScript || strings.TrimSpace(parsed.ScriptHint) == "" {
		t.Fatalf("enabled request scripts must keep the badge and hint: badge=%v hint=%q", parsed.HasRequestScript, parsed.ScriptHint)
	}
	if strings.Contains(warns, "禁用钩子") || strings.Contains(warns, "DISABLED_TH") {
		t.Fatalf("disabled TavernHelper script leaked into warnings: %q", warns)
	}
	encoded, _ := json.Marshal(parsed)
	for _, forbidden := range []string{"LWB_SENTINEL", "LWB_EXECUTED", "DISABLED_BINDING", "DISABLED_INJ", "DISABLED_TH"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("unexecuted/disabled script marker leaked into parsed preset: %s", forbidden)
		}
	}
	if strings.Contains(string(encoded), lwbScript) {
		t.Fatalf("LittleWhiteBox script body must not be extracted into backend Scripts")
	}
}

func TestPresetCompatMatrixNegativeControlsNoFalseWarnings(t *testing.T) {
	rawDisabled := map[string]any{
		"prompts": []map[string]any{
			{"identifier": "main", "role": "system", "content": "普通酒馆助手提示", "enabled": true},
		},
		"prompt_order": []map[string]any{
			{"character_id": 100001, "order": []map[string]any{{"identifier": "main", "enabled": true}}},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": false, "script": "({ request }) => request"},
				"OutputPreprocessing":    map[string]any{"enabled": false, "script": "(text) => text"},
				"ChatSquash":             map[string]any{"enabled": false},
				"ToolBindings":           map[string]any{"off": map[string]any{"enabled": false, "code": "return {}"}},
				"MessageInjections":      map[string]any{"off": map[string]any{"enabled": false, "toolCalls": []map[string]any{{"id": "x", "name": "y"}}}},
				"RegexBinding":           map[string]any{"regexes": []any{}},
			},
			"tavern_helper": []map[string]any{
				{"id": "off_only", "enabled": false, "content": "throw new Error('DISABLED_ONLY')"},
			},
			"LittleWhiteBox": []map[string]any{{"enabled": true, "script": "short"}},
		},
	}
	b, _ := json.Marshal(rawDisabled)
	parsed, err := ParsePresetBytes(b, "禁用负对照预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	scripts := parsed.Scripts
	if scripts.FinalRequestProcessing != "" || scripts.OutputPreprocessing != "" || scripts.OutputToolCallFormatter != "" ||
		scripts.ChatSquash != nil || len(scripts.ToolBindings) != 0 || len(scripts.MessageInjections) != 0 || len(scripts.TavernHelperScripts) != 0 {
		t.Fatalf("disabled features must not be extracted: %+v", scripts)
	}
	warns := strings.Join(parsed.Compatibility.ScriptWarnings, "\n")
	for _, forbidden := range []string{"FinalRequestProcessing", "TavernHelper", "小白X", "后端不执行"} {
		if strings.Contains(warns, forbidden) {
			t.Fatalf("disabled/short negative control produced warning %q: %q", forbidden, warns)
		}
	}
	if parsed.HasRequestScript || strings.TrimSpace(parsed.ScriptHint) != "" {
		t.Fatalf("disabled/empty request handlers must not set the badge or hint: badge=%v hint=%q", parsed.HasRequestScript, parsed.ScriptHint)
	}
}

func TestPresetRequestScriptBadgeBoundaries(t *testing.T) {
	base := func(exts map[string]any) []byte {
		raw := map[string]any{
			"prompts": []map[string]any{
				{"identifier": "main", "role": "system", "content": "普通酒馆助手提示", "enabled": true},
			},
			"prompt_order": []map[string]any{
				{"character_id": 100001, "order": []map[string]any{{"identifier": "main", "enabled": true}}},
			},
			"extensions": exts,
		}
		b, err := json.Marshal(raw)
		if err != nil {
			t.Fatalf("marshal preset: %v", err)
		}
		return b
	}

	cases := []struct {
		name       string
		exts       map[string]any
		wantBadge  bool
		wantWarn   []string
		forbidWarn []string
	}{
		{
			name: "disabled FinalRequestProcessing",
			exts: map[string]any{"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": false, "script": "({ request }) => request"},
			}},
		},
		{
			name: "empty FinalRequestProcessing script",
			exts: map[string]any{"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": true, "script": "   "},
			}},
		},
		{
			name: "empty legacy FinalRequestProcessing string",
			exts: map[string]any{"SPreset": map[string]any{
				"FinalRequestProcessing": "  ",
			}},
		},
		{
			name: "disabled TavernHelper scripts with long bodies",
			exts: map[string]any{"tavern_helper": map[string]any{"scripts": []map[string]any{
				{"id": "off", "enabled": false, "content": strings.Repeat("x", 600)},
			}}},
		},
		{
			name:       "short LittleWhiteBox stub",
			exts:       map[string]any{"LittleWhiteBox": map[string]any{"enabled": true, "script": "short"}},
			forbidWarn: []string{"小白X"},
		},
		{
			name: "enabled FinalRequestProcessing",
			exts: map[string]any{"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{"enabled": true, "script": "({ request }) => request"},
			}},
			wantBadge: true,
			wantWarn:  []string{"FinalRequestProcessing", "goja", "直连与 Pi"},
		},
		{
			name: "legacy FinalRequestProcessing string is not executed",
			exts: map[string]any{"SPreset": map[string]any{
				"FinalRequestProcessing": "function(){}",
			}},
			wantBadge: true,
			wantWarn:  []string{"FinalRequestProcessing", "未接入后端执行"},
		},
		{
			name: "enabled TavernHelper script",
			exts: map[string]any{"tavern_helper": map[string]any{"scripts": []map[string]any{
				{"id": "on", "enabled": true, "content": "eventMakeLast('CHAT_COMPLETION_SETTINGS_READY', () => {});"},
			}}},
			wantBadge: true,
			wantWarn:  []string{"TavernHelper 预设脚本（1 个已启用）", "仅在直连路径执行", "Pi 路径不执行"},
		},
		{
			name:      "active LittleWhiteBox script",
			exts:      map[string]any{"LittleWhiteBox": map[string]any{"enabled": true, "script": strings.Repeat("y", 300)}},
			wantBadge: true,
			wantWarn:  []string{"小白X", "直连与 Pi 路径均不执行"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := ParsePresetBytes(base(tc.exts), "脚本徽标边界")
			if err != nil {
				t.Fatalf("ParsePresetBytes: %v", err)
			}
			if parsed.HasRequestScript != tc.wantBadge {
				t.Fatalf("HasRequestScript=%v want %v (hint=%q)", parsed.HasRequestScript, tc.wantBadge, parsed.ScriptHint)
			}
			if !tc.wantBadge && strings.TrimSpace(parsed.ScriptHint) != "" {
				t.Fatalf("badge hint must stay empty when no active script: %q", parsed.ScriptHint)
			}
			if tc.wantBadge && strings.TrimSpace(parsed.ScriptHint) == "" {
				t.Fatalf("active script must carry a hint")
			}
			warns := strings.Join(parsed.Compatibility.ScriptWarnings, "\n")
			for _, want := range tc.wantWarn {
				if !strings.Contains(warns, want) {
					t.Fatalf("compatibility warnings missing %q; got %q", want, warns)
				}
			}
			for _, forbidden := range tc.forbidWarn {
				if strings.Contains(warns, forbidden) {
					t.Fatalf("compatibility warnings unexpectedly contain %q; got %q", forbidden, warns)
				}
			}
		})
	}
}
