package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPublicTraceProjection(t *testing.T) {
	const secret = "TRACE_SENTINEL"
	for _, name := range []string{"card_lore", "worldinfo_auto", "mvu_settle", "update_vars", "memory_store", "recall_history", "preset_request_script", "preset_tool_formatter", "context_prefix", "protocol_param_compat", "pi_mcp__" + secret, secret} {
		tr := ToolTrace{name, secret, secret}.Public()
		if strings.Contains(tr.ToolName+tr.Title+tr.Detail, secret) || tr.Title == "" || tr.Public() != tr {
			t.Fatalf("unsafe projection: %s", name)
		}
	}
	validCompat := ToolTrace{
		ToolName: "protocol_param_compat",
		Title:    "协议参数兼容处理 · 映射 1 项，忽略 3 项，截断 1 项",
		Detail:   "anthropic-messages：frequency_penalty（已忽略：协议不支持）；presence_penalty（已忽略：协议不支持）；max_tokens -> max_tokens（已截断：超过模型上限）；stop -> stop_sequences（已映射）；seed（已忽略：协议不支持）",
	}
	if got := validCompat.Public(); got != validCompat {
		t.Fatalf("valid protocol_param_compat trace was altered: got=%+v want=%+v", got, validCompat)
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
