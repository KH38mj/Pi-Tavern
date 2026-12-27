package agent

import (
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/worldinfo"
)

// TestW9_4ProductionDefaultsUnaffected verifies that normal (non-w9eval) builds
// keep canonical tool definitions and system prompt assembly untouched.
func TestW9_4ProductionDefaultsUnaffected(t *testing.T) {
	specs := toolcontract.HostSpecs()
	if len(specs) != 7 {
		t.Fatalf("expected 7 canonical host tool specs in production build, got %d", len(specs))
	}
	pc := &card.ParsedCard{
		Summary: card.CardSummary{Name: "测试角色"},
		LoreEntries: []card.LoreEntrySummary{
			{UID: 1, Comment: "常规条目", Enabled: true, Content: "正文"},
		},
	}
	prompt := buildStableSystemPrompt(pc, store.AppSettings{UserName: "旅人"}, worldinfo.Result{}, &macros.Env{}, nil)
	if !strings.Contains(prompt, "<agent_tools_guide>") {
		t.Fatalf("production system prompt must retain <agent_tools_guide>")
	}
	if strings.Contains(prompt, "<w9_navigation_guide>") || strings.Contains(prompt, "<w9_visible_cue") {
		t.Fatalf("production system prompt must never contain W9-4 eval tags")
	}
}
