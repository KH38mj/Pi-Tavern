package lorevm

import (
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestExtractInitVarsWithFencedYAMLAndInitialVariables(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{
			Comment: "[InitVar] 初始属性",
			Enabled: false,
			Content: "```yaml\n主角:\n  姓名: 千叶\n  信用点: 1000\n世界:\n  地点: 北星港\n```",
		},
		{
			Comment: "补充设定",
			Enabled: true,
			Content: "@@initial_variables\n世界:\n  天气: 星雨\n",
		},
	}

	got := ExtractInitVars(entries)
	sd, ok := got["stat_data"].(map[string]any)
	if !ok {
		t.Fatalf("expected stat_data wrapper, got %#v", got)
	}
	worldSD, _ := sd["世界"].(map[string]any)
	if worldSD["地点"] != "北星港" {
		t.Fatalf("unexpected stat_data world vars: %#v", worldSD)
	}
	if _, leaked := worldSD["天气"]; leaked {
		t.Fatalf("@@initial_variables should stay top-level, not leak into stat_data: %#v", worldSD)
	}
	worldTop, _ := got["世界"].(map[string]any)
	if worldTop["天气"] != "星雨" {
		t.Fatalf("unexpected top-level initial_variables: %#v", got)
	}
}

func TestOfficialEJSRenderAsyncReturnGetWIAndDefine(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{
			UID:     10,
			Comment: "子表_武器库",
			Enabled: true,
			Content: "脉冲步枪（剩余弹药：<%= getMessageVar('stat_data.主角.弹药', 30) %>）",
		},
	}
	vars := map[string]any{
		"stat_data": map[string]any{
			"主角": map[string]any{
				"姓名": "千叶",
				"弹药": 45,
			},
		},
	}
	ec := &EvalContext{
		Vars:            vars,
		Entries:         entries,
		UserName:        "千叶",
		CharName:        "艾琳娜",
		LastUserMessage: "检查武器",
	}

	// 1. Test const stat_data shadowing + await getwi(...) + define cross-entry sharing
	tpl1 := `<%_
const stat_data = getMessageVar('stat_data');
define.heroTitle = '先驱指挥官·' + stat_data.主角.姓名;
const armory = await getwi('子表_武器库');
_%>
档案：<%= define.heroTitle %> | 装备：<%- armory %>`
	out1 := ec.Eval(tpl1)
	if !strings.Contains(out1, "先驱指挥官·千叶") || !strings.Contains(out1, "脉冲步枪（剩余弹药：45）") {
		t.Fatalf("unexpected EJS output 1: %q", out1)
	}

	// 2. Test top-level early `return;` inside EJS (previously threw Illegal return statement!)
	tplEarlyReturn := `<%_ if (lastUserMessage === '检查武器') return; _%>这段不该出现`
	out2 := ec.Eval(tplEarlyReturn)
	if out2 != "" {
		t.Fatalf("expected empty string on early return, got %q", out2)
	}

	// 3. Test shared `define` across entries in the same turn
	tplShared := `头衔复核：<%= heroTitle %>`
	out3 := ec.Eval(tplShared)
	if out3 != "头衔复核：先驱指挥官·千叶" {
		t.Fatalf("expected shared define property, got %q", out3)
	}
}

func TestApplyUpdateVariables2ArgAnd3ArgSet(t *testing.T) {
	vars := map[string]any{
		"stat_data": map[string]any{
			"主角": map[string]any{
				"信用点": 1000,
				"位置":  "千星驿站",
			},
		},
	}
	raw := "抵达星港。\n<UpdateVariable>\n_.set('主角.位置', '旧位置', '北星港核心区');//移动\n_.add('主角.信用点', 250);\n</UpdateVariable>"
	clean, updated, ok := ApplyUpdateVariables(raw, vars)
	if !ok || clean != "抵达星港。" {
		t.Fatalf("unexpected ApplyUpdateVariables result: ok=%v clean=%q", ok, clean)
	}
	sd := updated["stat_data"].(map[string]any)
	hero := sd["主角"].(map[string]any)
	if hero["位置"] != "北星港核心区" || hero["信用点"] != float64(1250) && hero["信用点"] != int64(1250) {
		t.Fatalf("unexpected updated hero: %#v", hero)
	}
}

func TestLoreVMRegressionIsolationCommentsAndNoopStrip(t *testing.T) {
	// 1. Strict JSON preserves <!-- comment --> inside strings, dedented YAML & <initvar> wrapper & @@ initial_variables
	entries := []card.LoreEntrySummary{
		{
			Comment: "[InitVar]",
			Content: "<initvar>\n{\n  \"note\": \"keep <!-- literal --> comment\",\n  \"hp\": 99\n}\n</initvar>",
		},
		{
			Comment: "top",
			Content: "\uFEFF\n@@ initial_variables\n  \"{{user}}\":\n    mood: happy\n",
		},
	}
	got := ExtractInitVars(entries)
	sd, ok := got["stat_data"].(map[string]any)
	if !ok || sd["note"] != "keep <!-- literal --> comment" {
		t.Fatalf("unexpected stat_data: %#v", got)
	}
	if _, ok := got["{{user}}"]; !ok {
		t.Fatalf("expected top-level {{user}} key isolated outside stat_data, got %#v", got)
	}

	// 2. VM pool isolation: globalThis & localStorage must not leak across Eval calls
	ec1 := &EvalContext{Vars: map[string]any{}}
	_ = ec1.Eval(`<%_ globalThis.__leakedSecret = 'alpha'; localStorage.setItem('k', 'v1'); _%>ok`)
	ec2 := &EvalContext{Vars: map[string]any{}}
	out2 := ec2.Eval(`<%= typeof globalThis.__leakedSecret %>|<%= String(localStorage.getItem('k')) %>`)
	if out2 != "undefined|null" {
		t.Fatalf("expected isolated VM across Eval calls, got %q", out2)
	}

	// 3. ApplyUpdateVariables strips empty/comment-only <UpdateVariable> even when changed=false
	clean, _, changed := ApplyUpdateVariables("正文保留。\n<UpdateVariable>\n// no-op comment\n</UpdateVariable>", map[string]any{})
	if changed {
		t.Fatalf("expected changed=false for comment-only UpdateVariable")
	}
	if strings.Contains(strings.ToLower(clean), "updatevariable") || clean != "正文保留。" {
		t.Fatalf("expected stripped UpdateVariable tag regardless of changed, got %q", clean)
	}
}

func TestLoreVMFreshRuntimeIsolationAcrossPrototypeAndBaselineMutations(t *testing.T) {
	// 1. Mutate built-in prototypes and baseline helpers inside EvalContext.Eval
	ec1 := &EvalContext{Vars: map[string]any{}}
	out1 := ec1.Eval(`<%_
		Object.prototype.__marker = 'persisted_eval';
		Array.prototype.__marker = 'persisted_arr';
		globalThis.__resetVMState = function() {};
		globalThis.__renderEJSTemplate = function() { return 'HIJACKED'; };
	_%>self=<%= ({}).__marker %>|<%= ([]).__marker %>`)
	if out1 != "self=persisted_eval|persisted_arr" {
		t.Fatalf("expected in-eval prototype access to work within same eval, got %q", out1)
	}

	// Subsequent EvalContext.Eval must see a completely clean runtime
	ec2 := &EvalContext{Vars: map[string]any{}}
	out2 := ec2.Eval(`obj=<%= ({}).__marker || 'absent' %>|arr=<%= ([]).__marker || 'absent' %>|reset=<%= typeof globalThis.__resetVMState %>|render=<%= typeof globalThis.__renderEJSTemplate %>`)
	if out2 != "obj=absent|arr=absent|reset=undefined|render=function" {
		t.Fatalf("expected fresh isolated runtime after Eval mutations, got %q", out2)
	}

	// 2. Mutate prototypes and baseline helpers inside ApplyUpdateVariables
	raw := "正文。\n<UpdateVariable>\nObject.prototype.__marker = 'persisted_mvu';\nArray.prototype.__marker = 'persisted_mvu_arr';\nglobalThis.__resetVMState = function() {};\nglobalThis.__renderEJSTemplate = function() { return 'HIJACKED_MVU'; };\n_.set('flag', 'ok');\n</UpdateVariable>"
	_, updated, ok := ApplyUpdateVariables(raw, map[string]any{"stat_data": map[string]any{}})
	if !ok {
		t.Fatalf("expected ApplyUpdateVariables to succeed")
	}
	sd, _ := updated["stat_data"].(map[string]any)
	if sd["flag"] != "ok" {
		t.Fatalf("expected flag updated, got %#v", updated)
	}

	// Subsequent EvalContext.Eval and ApplyUpdateVariables must not observe MVU mutations
	ec3 := &EvalContext{Vars: map[string]any{}}
	out3 := ec3.Eval(`obj=<%= ({}).__marker || 'absent' %>|arr=<%= ([]).__marker || 'absent' %>`)
	if out3 != "obj=absent|arr=absent" {
		t.Fatalf("expected fresh isolated runtime after ApplyUpdateVariables mutations, got %q", out3)
	}

	rawCheck := "检查。\n<UpdateVariable>\n_.set('leakedObj', ({}).__marker || 'absent');\n_.set('leakedArr', ([]).__marker || 'absent');\n</UpdateVariable>"
	_, updatedCheck, ok := ApplyUpdateVariables(rawCheck, map[string]any{"stat_data": map[string]any{}})
	if !ok {
		t.Fatalf("expected follow-up ApplyUpdateVariables to succeed")
	}
	sdCheck, _ := updatedCheck["stat_data"].(map[string]any)
	if sdCheck["leakedObj"] != "absent" || sdCheck["leakedArr"] != "absent" {
		t.Fatalf("expected no prototype leakage between ApplyUpdateVariables calls, got %#v", sdCheck)
	}
}
