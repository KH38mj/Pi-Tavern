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
	if len(specs) != 4 {
		t.Fatalf("expected 4 canonical host tools, got %d", len(specs))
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
		if !strings.Contains(pirpc.BridgeExtensionTS, `name: "`+spec.Name+`"`) {
			t.Fatalf("Pi RPC bridge missing canonical tool %q", spec.Name)
		}
		if !strings.Contains(pirpc.BridgeExtensionTS, `"/tool/`+spec.Name+`"`) {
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
	out, tr, _ := eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t1", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(saveArgs)},
	})
	if !strings.Contains(out, "已记录长期记忆") || tr.ToolName != "memory_store" {
		t.Fatalf("save memory_store failed: out=%q trace=%+v", out, tr)
	}

	searchArgs, _ := json.Marshal(map[string]any{"action": "search", "query": "钟楼"})
	out, _, _ = eng.executeTool(ctx, "sess_tool", "card_tool", nil, nil, 0, `{}`, "", "测试员", toolCall{
		ID: "t2", Type: "function", Function: toolFunction{Name: "memory_store", Arguments: string(searchArgs)},
	})
	if !strings.Contains(out, "午夜在钟楼归还怀表") {
		t.Fatalf("search memory_store missed saved fact: %q", out)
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
