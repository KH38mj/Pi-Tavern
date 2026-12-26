package worldinfo

import (
	"fmt"
	"strings"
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
			UID:     1,
			World:   "",
			Comment: "卡内条目",
			Keys:    []string{"星门"},
			Enabled: true,
			Sticky:  2,
			Content: "@@position depth\n@@depth 2\n@@role assistant\n@@order 55\n卡内星门详情",
		},
		{
			UID:     1,
			World:   "ext_world",
			Comment: "外置同名UID条目",
			Keys:    []string{"星门"},
			Enabled: true,
			Content: "外置星门补充",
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

func TestWorldInfoHaystackCacheRecursionAndMixedFlags(t *testing.T) {
	caseSensTrue := true
	caseSensFalse := false
	entries := []card.LoreEntrySummary{
		{
			UID:           1,
			Comment:       "case-sensitive-miss",
			Keys:          []string{"starlight"},
			CaseSensitive: &caseSensTrue,
			Enabled:       true,
			Order:         10,
			Content:       "Should NOT activate because message has StarLight.",
		},
		{
			UID:           2,
			Comment:       "case-insensitive-hit-step0",
			Keys:          []string{"starlight"},
			CaseSensitive: &caseSensFalse,
			Enabled:       true,
			Order:         20,
			Content:       "Step 0 mentions RelayAlpha.",
		},
		{
			UID:     3,
			Comment: "step1-recursion-hit",
			Keys:    []string{"RelayAlpha"},
			Enabled: true,
			Order:   30,
			Content: "Step 1 mentions BeaconBeta.",
		},
		{
			UID:     4,
			Comment: "step2-recursion-hit",
			Keys:    []string{"/(?<=Beacon)Beta/g"},
			Enabled: true,
			Order:   40,
			Content: "Step 2 reached via JS regex.",
		},
		{
			UID:           5,
			Comment:       "scenario-only-flag",
			Keys:          []string{"OrbitalRing"},
			MatchScenario: true,
			Enabled:       true,
			Order:         50,
			Content:       "Matched via scenario flag.",
		},
		{
			UID:           6,
			Comment:       "scenario-flag-off-miss",
			Keys:          []string{"OrbitalRing"},
			MatchScenario: false,
			Enabled:       true,
			Order:         60,
			Content:       "Should NOT match without MatchScenario.",
		},
	}

	res := CheckWorldInfo(ScanInput{
		Entries:           entries,
		Messages:          []string{"Looking at StarLight above."},
		Scenario:          "Docked at OrbitalRing station.",
		Recursive:         true,
		MaxRecursionSteps: 6,
	})

	activatedUIDs := make(map[any]bool, len(res.AllActivated))
	for _, a := range res.AllActivated {
		activatedUIDs[a.Entry.UID] = true
	}
	for _, wantUID := range []int{2, 3, 4, 5} {
		if !activatedUIDs[wantUID] {
			t.Fatalf("expected UID %d to activate, got %+v", wantUID, activatedUIDs)
		}
	}
	for _, rejectUID := range []int{1, 6} {
		if activatedUIDs[rejectUID] {
			t.Fatalf("expected UID %d NOT to activate, got %+v", rejectUID, activatedUIDs)
		}
	}
}

func BenchmarkWorldInfo500Entries(b *testing.B) {
	entries := make([]card.LoreEntrySummary, 500)
	for i := 0; i < 500; i++ {
		var keys []string
		switch i % 10 {
		case 0:
			keys = []string{fmt.Sprintf("/sector_%03d|beacon_%03d/i", i, i)}
		case 1:
			keys = []string{fmt.Sprintf("/(?<=dock_)%03d/g", i)}
		default:
			keys = []string{fmt.Sprintf("keyword_%03d", i), fmt.Sprintf("alias_%03d", i)}
		}
		entries[i] = card.LoreEntrySummary{
			UID:     i + 1,
			Comment: fmt.Sprintf("entry-%03d", i),
			Keys:    keys,
			Enabled: true,
			Order:   i,
			Content: fmt.Sprintf("World lore entry %03d referencing sector_010 and keyword_025.", i),
		}
	}

	filler := strings.Repeat("The patrol vessel cruised quietly through the outer nebula. ", 25)
	messages := []string{
		filler + "Earlier briefing mentioned old docks.",
		filler + "We are approaching sector_010 near dock_011.",
		filler + "Confirming keyword_025 and status check.",
		filler + "Ready for docking clearance.",
	}
	in := ScanInput{
		Entries:           entries,
		Messages:          messages,
		DefaultScanDepth:  4,
		Recursive:         true,
		MaxRecursionSteps: 6,
		MacroEnv:          &macros.Env{UserName: "Captain", CharName: "Navigator"},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := CheckWorldInfo(in)
		if len(res.AllActivated) == 0 {
			b.Fatal("expected at least one activated entry")
		}
	}
}
