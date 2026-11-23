package worldinfo

import (
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
)

func TestCheckWorldInfoLogicRecursionDecoratorsAndSticky(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{
			UID:      1,
			Comment:  "常驻世界观",
			Constant: true,
			Enabled:  true,
			Order:    10,
			Position: PosBeforeChar,
			Content:  "世界背景：千星帝国。",
		},
		{
			UID:      2,
			Comment:  "被装饰器禁用的常驻",
			Constant: true,
			Enabled:  true,
			Order:    20,
			Content:  "@@dont_activate\n这段不应该被静态激活",
		},
		{
			UID:            3,
			Comment:        "星港触发器（带 NOT_ANY 次级键 + 触发递归词条）",
			Keys:           []string{"/北星港|千星驿/i"},
			SecondaryKeys:  []string{"封锁"},
			Selective:      true,
			SelectiveLogic: LogicNotAny,
			Enabled:        true,
			Order:          30,
			Sticky:         2,
			Content:        "北星港停泊着银翼号旗舰。",
		},
		{
			UID:                 4,
			Comment:             "递归触发：银翼号详情",
			Keys:                []string{"银翼号"},
			Enabled:             true,
			Order:               40,
			DelayUntilRecursion: 1,
			Content:             "银翼号舰长为艾琳娜。",
		},
		{
			UID:        5,
			Comment:    "Outlet 插槽",
			Constant:   true,
			Enabled:    true,
			Position:   PosOutlet,
			OutletName: "HUD_RULES",
			Content:    "输出末尾附带状态栏。",
		},
	}

	timed := &TimedState{}
	res := CheckWorldInfo(ScanInput{
		Entries:   entries,
		Messages:  []string{"我们要前往北星港补给"},
		Recursive: true,
		MacroEnv:  &macros.Env{UserName: "千叶", CharName: "艾琳娜"},
		Timed:     timed,
	})

	if len(res.StaticBeforeChar) != 1 || res.StaticBeforeChar[0].Entry.UID != 1 {
		t.Fatalf("expected 1 static constant entry, got %+v", res.StaticBeforeChar)
	}
	if len(res.DynamicActivated) != 2 {
		t.Fatalf("expected 2 dynamic entries (primary + recursive), got %d: %+v", len(res.DynamicActivated), res.DynamicActivated)
	}
	if res.Outlets["HUD_RULES"] != "输出末尾附带状态栏。" {
		t.Fatalf("expected outlet HUD_RULES, got %q", res.Outlets["HUD_RULES"])
	}

	// Next message (chatLen=2 < End=3) without keyword should still activate UID 3 via sticky=2!
	res2 := CheckWorldInfo(ScanInput{
		Entries:          entries,
		Messages:         []string{"我们要前往北星港补给", "吃个早饭"},
		Recursive:        true,
		DefaultScanDepth: 1,
		Timed:            timed,
	})
	foundSticky := false
	for _, d := range res2.DynamicActivated {
		if d.Entry.UID == 3 {
			foundSticky = true
		}
	}
	if !foundSticky {
		t.Fatalf("expected sticky entry UID=3 to stay active on turn 3")
	}
}

func TestWorldInfoDecoratorMetadataAndDuplicateUIDIsolation(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{
			UID:      1,
			World:    "",
			Comment:  "卡内条目",
			Keys:     []string{"星门"},
			Enabled:  true,
			Sticky:   2,
			Content:  "@@position depth\n@@depth 2\n@@role assistant\n@@order 55\n卡内星门详情",
		},
		{
			UID:      1,
			World:    "ext_world",
			Comment:  "外置同名UID条目",
			Keys:     []string{"星门"},
			Enabled:  true,
			Content:  "外置星门补充",
		},
	}
	timed := &TimedState{}
	res := CheckWorldInfo(ScanInput{
		Entries:  entries,
		Messages: []string{"开启星门"},
		Timed:    timed,
	})
	if len(res.DepthEntries) != 1 || res.DepthEntries[0].Entry.Depth != 2 || res.DepthEntries[0].Entry.Role != 2 || res.DepthEntries[0].Entry.Order != 55 {
		t.Fatalf("expected @@position/@@depth/@@role/@@order applied, got %+v", res.DepthEntries)
	}
	if len(res.DynamicActivated) != 1 || res.DynamicActivated[0].Entry.World != "ext_world" {
		t.Fatalf("expected external UID 1 isolated and active, got %+v", res.DynamicActivated)
	}
	if _, ok := timed.Sticky["card.1"]; !ok {
		t.Fatalf("expected card.1 sticky key, got %+v", timed.Sticky)
	}
}
