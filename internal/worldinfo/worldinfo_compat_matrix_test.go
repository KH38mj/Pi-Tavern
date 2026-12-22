package worldinfo

import (
	"math/rand"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
)

func uids(list []ActivatedEntry) []any {
	out := make([]any, 0, len(list))
	for _, a := range list {
		out = append(out, a.Entry.UID)
	}
	return out
}

func TestWorldInfoCompatMatrixActivationNegativeControls(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{UID: 1, Comment: "常量前置", Constant: true, Enabled: true, Order: 10, Position: PosBeforeChar, Content: "店规：只在晴天营业。"},
		{UID: 2, Comment: "常量后置", Constant: true, Enabled: true, Order: 20, Position: PosAfterChar, Content: "常客记得带伞。"},
		{UID: 3, Comment: "大小写不敏感", Keys: []string{"Latte"}, Enabled: true, Order: 30, Content: "拿铁配方A。"},
		{UID: 4, Comment: "大小写敏感负对照", Keys: []string{"Latte"}, CaseSensitive: boolPtr(true), Enabled: true, Order: 31, Content: "不应命中。"},
		{UID: 5, Comment: "正则键", Keys: []string{`/咖啡店|咖啡馆/i`}, Enabled: true, Order: 32, Content: "咖啡店规则。"},
		{UID: 6, Comment: "AND_ANY 命中", Keys: []string{"latte"}, SecondaryKeys: []string{"晴天"}, Selective: true, SelectiveLogic: LogicAndAny, Enabled: true, Order: 33, Content: "晴天特调。"},
		{UID: 7, Comment: "AND_ANY 负对照", Keys: []string{"latte"}, SecondaryKeys: []string{"下雨"}, Selective: true, SelectiveLogic: LogicAndAny, Enabled: true, Order: 34, Content: "不应命中。"},
		{UID: 8, Comment: "NOT_ANY 命中", Keys: []string{"latte"}, SecondaryKeys: []string{"下雨"}, Selective: true, SelectiveLogic: LogicNotAny, Enabled: true, Order: 35, Content: "非雨天供应。"},
		{UID: 9, Comment: "NOT_ALL 命中", Keys: []string{"latte"}, SecondaryKeys: []string{"晴天", "下雨"}, Selective: true, SelectiveLogic: LogicNotAll, Enabled: true, Order: 36, Content: "缺一项即供应。"},
		{UID: 10, Comment: "AND_ALL 负对照", Keys: []string{"latte"}, SecondaryKeys: []string{"晴天", "下雨"}, Selective: true, SelectiveLogic: LogicAndAll, Enabled: true, Order: 37, Content: "不应命中。"},
		{UID: 11, Comment: "整词负对照", Keys: []string{"cafe"}, MatchWholeWords: boolPtr(true), Enabled: true, Order: 38, Content: "不应匹配 cafeteria。"},
		{UID: 12, Comment: "整词命中", Keys: []string{"latte"}, MatchWholeWords: boolPtr(true), Enabled: true, Order: 39, Content: "整词命中。"},
		{UID: 13, Comment: "延迟条目", Keys: []string{"latte"}, Delay: 2, Enabled: true, Order: 40, Content: "第二楼后才出现。"},
		{UID: 14, Comment: "禁用条目", Keys: []string{"latte"}, Enabled: false, Order: 41, Content: "不应命中。"},
		{UID: 15, Comment: "触发类型过滤", Keys: []string{"latte"}, Triggers: []string{"regenerate"}, Enabled: true, Order: 42, Content: "不应命中。"},
		{UID: 16, Comment: "角色描述范围命中", Keys: []string{"烘焙"}, MatchCharacterDescription: true, Enabled: true, Order: 43, Content: "店主擅长烘焙。"},
		{UID: 17, Comment: "默认不扫描场景负对照", Keys: []string{"雨夜"}, Enabled: true, Order: 44, Content: "不应命中。"},
	}

	res := CheckWorldInfo(ScanInput{
		Entries:              entries,
		Messages:             []string{"latte 和晴天 在咖啡店 cafeteria 点单"},
		Recursive:            false,
		CharacterDescription: "店主擅长烘焙",
		Scenario:             "雨夜咖啡店",
		MacroEnv:             &macros.Env{UserName: "旅人", CharName: "店长"},
	})

	got := make(map[any]bool)
	for _, a := range res.AllActivated {
		got[a.Entry.UID] = true
	}
	wantActive := []any{1, 2, 3, 5, 6, 8, 9, 12, 16}
	for _, uid := range wantActive {
		if !got[uid] {
			t.Fatalf("uid %v expected active, got %v", uid, uids(res.AllActivated))
		}
	}
	for _, uid := range []any{4, 7, 10, 11, 13, 14, 15, 17} {
		if got[uid] {
			t.Fatalf("negative control uid %v must not activate, got %v", uid, uids(res.AllActivated))
		}
	}
	// Ascending Order insertion semantics.
	lastOrder := -1 << 30
	for _, a := range res.AllActivated {
		if a.Entry.Order < lastOrder {
			t.Fatalf("AllActivated not ordered ascending: %v", uids(res.AllActivated))
		}
		lastOrder = a.Entry.Order
	}

	// Delay=2: visible once chatLen >= 2.
	resDelay := CheckWorldInfo(ScanInput{
		Entries:   entries,
		Messages:  []string{"latte", "第二楼"},
		Recursive: false,
		MacroEnv:  &macros.Env{UserName: "旅人", CharName: "店长"},
	})
	foundDelay := false
	for _, a := range resDelay.AllActivated {
		if a.Entry.UID == 13 {
			foundDelay = true
		}
	}
	if !foundDelay {
		t.Fatalf("delay=2 entry should activate at chatLen=2, got %v", uids(resDelay.AllActivated))
	}

	// Regenerate trigger only admits entries carrying that trigger filter.
	resRegen := CheckWorldInfo(ScanInput{
		Entries:     []card.LoreEntrySummary{{UID: 90, Keys: []string{"latte"}, Triggers: []string{"regenerate"}, Enabled: true, Content: "重生成专用"}},
		Messages:    []string{"latte"},
		TriggerType: "regenerate",
	})
	if len(resRegen.AllActivated) != 1 {
		t.Fatalf("regenerate trigger should activate filtered entry, got %d", len(resRegen.AllActivated))
	}
}

func TestWorldInfoCompatMatrixRecursionBoundaries(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{UID: 1, Comment: "主触发", Keys: []string{"开门"}, Enabled: true, Order: 10, Content: "走进咖啡店，看到隐藏菜单。"},
		{UID: 2, Comment: "递归一级", Keys: []string{"隐藏菜单"}, Enabled: true, Order: 20, Content: "隐藏菜单是桂花拿铁。"},
		{UID: 3, Comment: "阻止递归", Keys: []string{"桂花拿铁"}, PreventRecursion: true, Enabled: true, Order: 21, Content: "桂花来自秋天，触发秋季特饮。"},
		{UID: 4, Comment: "被阻断的二级", Keys: []string{"秋季特饮"}, Enabled: true, Order: 22, Content: "不应被 PreventRecursion 词条带出。"},
		{UID: 5, Comment: "排除递归负对照", Keys: []string{"隐藏菜单"}, ExcludeRecursion: true, Enabled: true, Order: 23, Content: "只允许第 0 层。"},
		{UID: 6, Comment: "延迟到第1层", Keys: []string{"隐藏菜单"}, DelayUntilRecursion: 1, Enabled: true, Order: 24, Content: "延迟递归命中。"},
		{UID: 7, Comment: "装饰器第2层", DelayUntilRecursion: 2, Enabled: true, Order: 25, Content: "@@@activate\n只在第二层递归激活。"},
	}
	base := ScanInput{
		Entries:   entries,
		Messages:  []string{"开门"},
		Recursive: true,
		MacroEnv:  &macros.Env{UserName: "旅人", CharName: "店长"},
	}
	res := CheckWorldInfo(base)
	active := map[any]bool{}
	for _, a := range res.AllActivated {
		active[a.Entry.UID] = true
	}
	for _, uid := range []any{1, 2, 6, 7} {
		if !active[uid] {
			t.Fatalf("recursive matrix uid %v expected active, got %v", uid, uids(res.AllActivated))
		}
	}
	for _, uid := range []any{4, 5} {
		if active[uid] {
			t.Fatalf("recursion guard uid %v must stay inactive, got %v", uid, uids(res.AllActivated))
		}
	}

	// Recursive=false never expands.
	noRec := base
	noRec.Recursive = false
	resNoRec := CheckWorldInfo(noRec)
	if len(resNoRec.AllActivated) != 1 || resNoRec.AllActivated[0].Entry.UID != 1 {
		t.Fatalf("Recursive=false should only activate primary, got %v", uids(resNoRec.AllActivated))
	}

	// MaxRecursionSteps=1 stops after loop 0, so delayed/@activate recursion cannot fire.
	oneStep := base
	oneStep.MaxRecursionSteps = 1
	resOne := CheckWorldInfo(oneStep)
	if len(resOne.AllActivated) != 1 || resOne.AllActivated[0].Entry.UID != 1 {
		t.Fatalf("MaxRecursionSteps=1 should not activate recursion entries, got %v", uids(resOne.AllActivated))
	}
}

func TestWorldInfoCompatMatrixPositionPartitionOrderAndOutlets(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{UID: 1, Constant: true, Position: PosBeforeChar, Order: 10, Enabled: true, Content: "前置常量"},
		{UID: 2, Constant: true, Position: PosAfterChar, Order: 20, Enabled: true, Content: "后置常量1"},
		{UID: 3, Constant: true, Position: PosEMTop, Order: 21, Enabled: true, Content: "后置常量2"},
		{UID: 4, Constant: true, Position: PosOutlet, OutletName: "HUD", Order: 5, Enabled: true, Content: "余额充足"},
		{UID: 5, Constant: true, Position: PosOutlet, OutletName: "HUD", Order: 6, Enabled: true, Content: "时间20:00"},
		{UID: 6, Constant: true, Position: PosAtDepth, Depth: 3, Role: 2, Order: 30, Enabled: true, Content: "常量深度条目"},
		{UID: 7, Keys: []string{"latte"}, Order: 3, Enabled: true, Content: "动态关键词条目"},
		{UID: 8, Order: 7, Enabled: true, Content: "@@position depth\n@@depth 1\n@@role assistant\n@@order 7\n@@activate\n装饰器深度条目"},
	}
	res := CheckWorldInfo(ScanInput{
		Entries:  entries,
		Messages: []string{"latte"},
		MacroEnv: &macros.Env{UserName: "旅人", CharName: "店长"},
	})
	if len(res.StaticBeforeChar) != 1 || res.StaticBeforeChar[0].Entry.UID != 1 {
		t.Fatalf("StaticBeforeChar = %v", uids(res.StaticBeforeChar))
	}
	after := uids(res.StaticAfterChar)
	if len(after) != 2 || after[0] != 2 || after[1] != 3 {
		t.Fatalf("StaticAfterChar = %v", after)
	}
	if len(res.DynamicActivated) != 1 || res.DynamicActivated[0].Entry.UID != 7 {
		t.Fatalf("DynamicActivated = %v", uids(res.DynamicActivated))
	}
	if len(res.DepthEntries) != 2 || res.DepthEntries[0].Entry.UID != 8 || res.DepthEntries[1].Entry.UID != 6 {
		t.Fatalf("DepthEntries order/decorators = %+v", res.DepthEntries)
	}
	if d := res.DepthEntries[0]; d.Entry.Depth != 1 || d.Entry.Role != 2 || d.Entry.Order != 7 || d.CleanContent != "装饰器深度条目" {
		t.Fatalf("decorator override not applied: %+v", d)
	}
	if res.Outlets["HUD"] != "余额充足\n时间20:00" {
		t.Fatalf("outlet join order = %q", res.Outlets["HUD"])
	}
}

func TestWorldInfoCompatMatrixStickyCooldownAndScanDepth(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{UID: 1, Keys: []string{"特调"}, Sticky: 2, Cooldown: 2, Order: 10, Enabled: true, Content: "特调供应中"},
		{UID: 4, Keys: []string{"冷萃"}, Cooldown: 2, Order: 15, Enabled: true, Content: "冷萃供应中"},
		{UID: 2, Keys: []string{"早班"}, ScanDepth: intPtr(1), Order: 20, Enabled: true, Content: "早班条目"},
		{UID: 3, Keys: []string{"拿铁"}, ScanDepth: intPtr(0), Order: 30, Enabled: true, Content: "扫描深度0负对照"},
	}
	timed := &TimedState{}
	rng := rand.New(rand.NewSource(1))
	env := &macros.Env{UserName: "旅人", CharName: "店长"}

	turn1 := CheckWorldInfo(ScanInput{Entries: entries, Messages: []string{"来杯特调和冷萃"}, MacroEnv: env, Timed: timed, RNG: rng})
	if !containsUID(turn1.AllActivated, 1) || !containsUID(turn1.AllActivated, 4) || !turn1.TimedChanged {
		t.Fatalf("turn1 expected sticky+cooldown activation, got %v changed=%v", uids(turn1.AllActivated), turn1.TimedChanged)
	}
	// Turn 2: sticky keeps UID1 active although scanDepth=1 only sees newest message;
	// UID4 is inside its cooldown window and must stay blocked despite keyword.
	turn2 := CheckWorldInfo(ScanInput{Entries: entries, Messages: []string{"来杯特调和冷萃", "闲聊"}, DefaultScanDepth: 1, MacroEnv: env, Timed: timed, RNG: rng})
	if !containsUID(turn2.AllActivated, 1) || containsUID(turn2.AllActivated, 4) {
		t.Fatalf("turn2 sticky/cooldown wrong: %v", uids(turn2.AllActivated))
	}
	// Turn 3: UID4 cooldown expires (End=3) and keyword is visible again -> reactivates.
	// A pending cooldown survives serialization and begins when sticky ends.
	vars := make(map[string]any)
	SaveTimedState(vars, timed)
	timed = LoadTimedState(vars)
	turn3 := CheckWorldInfo(ScanInput{Entries: entries, Messages: []string{"来杯特调和冷萃", "闲聊", "再来杯特调和冷萃"}, DefaultScanDepth: 1, MacroEnv: env, Timed: timed, RNG: rng})
	if containsUID(turn3.AllActivated, 1) || !containsUID(turn3.AllActivated, 4) {
		t.Fatalf("turn3 expected only standalone cooldown to expire: %v", uids(turn3.AllActivated))
	}
	if eff, ok := timed.Cooldown["card.1"]; !ok || eff.Start != 3 || eff.End != 5 {
		t.Fatalf("delayed cooldown lost: %+v", timed.Cooldown)
	}
	turn5 := CheckWorldInfo(ScanInput{Entries: entries, Messages: []string{"1", "2", "3", "4", "特调"}, DefaultScanDepth: 1, MacroEnv: env, Timed: timed, RNG: rng})
	if !containsUID(turn5.AllActivated, 1) {
		t.Fatal("expired cooldown should not block reactivation")
	}
	// Rewinding before activation still clears both effects.
	CheckWorldInfo(ScanInput{Entries: entries, Messages: []string{"闲聊"}, MacroEnv: env, Timed: timed})
	if len(timed.Sticky) != 0 || len(timed.Cooldown) != 0 {
		t.Fatalf("rewind retained timers: %+v", timed)
	}

	// ScanDepth=1 ignores older messages; ScanDepth=0 never scans.
	scanOld := CheckWorldInfo(ScanInput{Entries: entries[2:], Messages: []string{"早班", "闲聊"}, DefaultScanDepth: 4, MacroEnv: env})
	if containsUID(scanOld.AllActivated, 2) {
		t.Fatalf("ScanDepth=1 must ignore older message, got %v", uids(scanOld.AllActivated))
	}
	scanNew := CheckWorldInfo(ScanInput{Entries: entries[2:], Messages: []string{"闲聊", "早班"}, DefaultScanDepth: 4, MacroEnv: env})
	if !containsUID(scanNew.AllActivated, 2) || containsUID(scanNew.AllActivated, 3) {
		t.Fatalf("scan depth boundary wrong: %v", uids(scanNew.AllActivated))
	}
}

func containsUID(list []ActivatedEntry, uid any) bool {
	for _, a := range list {
		if a.Entry.UID == uid {
			return true
		}
	}
	return false
}

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }
