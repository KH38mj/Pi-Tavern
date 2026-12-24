package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPublicTraceProjection(t *testing.T) {
	const secret = "TRACE_SENTINEL"
	for _, name := range []string{"card_lore", "worldinfo_auto", "mvu_settle", "update_vars", "memory_store", "recall_history", "preset_request_script", "preset_tool_formatter", "context_prefix", "pi_mcp__" + secret, secret} {
		tr := ToolTrace{name, secret, secret}.Public()
		if strings.Contains(tr.ToolName+tr.Title+tr.Detail, secret) || tr.Title == "" || tr.Public() != tr {
			t.Fatalf("unsafe projection: %s", name)
		}
	}
	turn := Turn{Content: "story", StateJSON: `{"traces":[{"toolName":"memory_store","title":"TRACE_SENTINEL","detail":"TRACE_SENTINEL","extra":"TRACE_SENTINEL"}],"swipes":[{"content":"alternate","traces":[{"toolName":"pi_mcp__TRACE_SENTINEL"}]},{"traces":"TRACE_SENTINEL"}],"custom":9007199254740993,"postVarsJson":"{}"}`}
	b, err := json.Marshal(turn)
	if err != nil || strings.Contains(string(b), secret) {
		t.Fatal("legacy trace leaked")
	}
	for _, keep := range []string{"story", "alternate", "9007199254740993", "memory_store", "pi_mcp", "postVarsJson"} {
		if !strings.Contains(string(b), keep) {
			t.Fatal("lost " + keep)
		}
	}
	if !strings.Contains(turn.StateJSON, secret) {
		t.Fatal("changed save")
	}
}
