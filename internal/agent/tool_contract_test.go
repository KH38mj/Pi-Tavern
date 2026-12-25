package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestCanonicalToolContractCoversBothKernels(t *testing.T) {
	specs := canonicalToolSpecs()
	if len(specs) != 7 {
		t.Fatalf("expected 7 canonical host tools, got %d", len(specs))
	}
	defs := openAIToolDefs()
	if len(defs) != len(specs) {
		t.Fatalf("OpenAI tool defs drifted: %d != %d", len(defs), len(specs))
	}
	for i, spec := range specs {
		fn := defs[i]["function"].(map[string]any)
		if fn["name"] != spec.Name {
			t.Fatalf("OpenAI spec %d name=%v want %s", i, fn["name"], spec.Name)
		}
		if !strings.Contains(pirpc.BridgeExtensionTS, `"name":"`+spec.Name+`"`) {
			t.Fatalf("Pi RPC bridge missing canonical tool %q", spec.Name)
		}
		if !strings.Contains(pirpc.BridgeExtensionTS, `"/tool/" + spec.name`) {
			t.Fatalf("Pi RPC bridge missing HTTP route for canonical tool %q", spec.Name)
		}
		if !isHostToolName(spec.Name) {
			t.Fatalf("isHostToolName(%q)=false", spec.Name)
		}
	}
}

func TestMemoryStoreToolSavesAndSearches(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "tools.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	eng := NewEngine(st)
	ctx := context.Background()

	saveArgs, _ := json.Marshal(map[string]any{
		"action": "save", "category": "promise", "content": "午夜在钟楼归还怀表",
	})
	saveOut, tr, _ := eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t1", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(saveArgs)},
	})
	if !strings.Contains(saveOut, "已记录长期记忆") || tr.ToolName != "memory_store" {
		t.Fatalf("save memory_store failed: out=%q trace=%+v", saveOut, tr)
	}

	searchArgs, _ := json.Marshal(map[string]any{"action": "search", "query": "钟楼"})
	out, _, _ := eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t2", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(searchArgs)},
	})
	if !strings.Contains(out, "午夜在钟楼归还怀表") {
		t.Fatalf("search memory_store missed saved fact: %q", out)
	}

	// Saving the same fact twice must not duplicate rows, and provenance survives.
	out2, _, _ := eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t2b", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(saveArgs)},
	})
	if out2 != saveOut {
		t.Fatalf("duplicate save should return existing memory id: first=%q second=%q", saveOut, out2)
	}
	items, err := st.SearchMemories(ctx, "card_tool", "钟楼", 10)
	if err != nil || len(items) != 1 || items[0].SourceSessionID != "sess_tool" {
		t.Fatalf("expected one deduplicated memory with provenance, got %+v err=%v", items, err)
	}

	forgetArgs, _ := json.Marshal(map[string]any{"action": "forget", "id": items[0].ID})
	out, _, _ = eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t2c", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(forgetArgs)},
	})
	if !strings.Contains(out, "已遗忘长期记忆") {
		t.Fatalf("forget memory_store failed: %q", out)
	}
	items, _ = st.SearchMemories(ctx, "card_tool", "钟楼", 10)
	if len(items) != 0 {
		t.Fatalf("memory still present after forget: %+v", items)
	}
}

func TestMemoryStoreToolIsolatedForEphemeralSessions(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "tools_ephemeral.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	eng := NewEngine(st)
	args, _ := json.Marshal(map[string]any{
		"action": "save", "category": "secret", "content": "无痕局不应写库",
	})
	out, _, _ := eng.executeTool(context.Background(), "tmp_scratch", store.ScratchCardID, nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t3", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(args)},
	})
	if !strings.Contains(out, "已跳过写入") {
		t.Fatalf("expected ephemeral isolation message, got %q", out)
	}
	mems, err := st.SearchMemories(context.Background(), store.ScratchCardID, "", 10)
	if err != nil || len(mems) != 0 {
		t.Fatalf("ephemeral memory_store leaked into SQLite: %v %+v", err, mems)
	}
}
