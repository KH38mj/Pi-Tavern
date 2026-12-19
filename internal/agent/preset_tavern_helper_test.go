package agent

import (
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestPresetTavernHelperSettingsReadyHook(t *testing.T) {
	script := card.PresetTavernHelperScript{
		ID: "th1", Name: "停止字符串", Enabled: true,
		Content: `$(() => { eventMakeLast(tavern_events.CHAT_COMPLETION_SETTINGS_READY, gd => { gd.stop = [...(gd.stop || []), "<STOP>"]; }); });`,
	}
	msgs := []chatMsg{{Role: "user", Content: "hi"}}
	next, stops, hooked, skipped, warnings := runPresetTavernHelperHooks([]card.PresetTavernHelperScript{script}, "mock-model", msgs, []string{"old"})
	if hooked != 1 || skipped != 0 || len(warnings) != 0 {
		t.Fatalf("hooked=%d skipped=%d warnings=%v", hooked, skipped, warnings)
	}
	if len(next) != 1 || len(stops) != 2 || stops[0] != "old" || stops[1] != "<STOP>" {
		t.Fatalf("unexpected hook output: msgs=%+v stops=%v", next, stops)
	}
}
