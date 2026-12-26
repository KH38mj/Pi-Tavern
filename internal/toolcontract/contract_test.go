package toolcontract

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestStrictViewContractRestrictsToReadOnlyRetrieval(t *testing.T) {
	names := StrictViewToolNames()
	want := []string{ToolCardLore, ToolMemoryStore, ToolRecallHistory}
	if !slices.Equal(names, want) {
		t.Fatalf("StrictViewToolNames() = %v, want %v", names, want)
	}
	if IsStrictViewEligible(ToolUpdateVars) || IsStrictViewEligible(ToolPresetTool) ||
		IsStrictViewEligible(ToolWorkspaceList) || IsStrictViewEligible(ToolWorkspaceRead) || IsStrictViewEligible(ToolWorkspaceSearch) ||
		IsStrictViewEligible("bash") || IsStrictViewEligible("skill_read") {
		t.Fatalf("mutating, workspace, or external tools must not be strict-view eligible")
	}
	if !IsStrictViewEligible(ToolCardLore) || !IsStrictViewEligible(ToolMemoryStore) || !IsStrictViewEligible(ToolRecallHistory) {
		t.Fatalf("read-only retrieval tools must be strict-view eligible")
	}
	if got := FilterStrictViewAllowedTools([]string{ToolCardLore, ToolWorkspaceRead, ToolUpdateVars, ToolMemoryStore, ToolCardLore}); !slices.Equal(got, []string{ToolCardLore, ToolMemoryStore}) {
		t.Fatalf("FilterStrictViewAllowedTools = %v", got)
	}
	if err := ValidateStrictViewToolCall(ToolCardLore, []byte(`{"query":"规则"}`), nil); err == nil {
		t.Fatalf("empty allowlist must fail closed")
	}
	if err := ValidateStrictViewToolCall(ToolWorkspaceRead, []byte(`{"path":"a.md"}`), want); err == nil {
		t.Fatalf("workspace_read must fail closed")
	}
	if err := ValidateStrictViewToolCall(ToolMemoryStore, []byte(`{"action":"save","content":"x"}`), want); err == nil {
		t.Fatalf("memory_store save must fail closed")
	}
	if err := ValidateStrictViewToolCall(ToolMemoryStore, []byte(`{"action":"search","query":"规则"}`), want); err != nil {
		t.Fatalf("memory_store search should pass: %v", err)
	}
	if err := ValidateStrictViewToolCall(ToolCardLore, []byte(`{"query":"规则"}`), want); err != nil {
		t.Fatalf("card_lore should pass: %v", err)
	}

	defs := StrictViewOpenAIToolDefs()
	if len(defs) != len(want) {
		t.Fatalf("StrictViewOpenAIToolDefs() len = %d, want %d", len(defs), len(want))
	}
	var foundMem bool
	for _, d := range defs {
		fn := d["function"].(map[string]any)
		if fn["name"] == ToolUpdateVars || fn["name"] == ToolPresetTool {
			t.Fatalf("disallowed tool %v leaked into strict-view defs", fn["name"])
		}
		if fn["name"] == ToolMemoryStore {
			foundMem = true
			params := fn["parameters"].(map[string]any)
			props := params["properties"].(map[string]any)
			action := props["action"].(map[string]any)
			enum := action["enum"].([]string)
			if !slices.Equal(enum, []string{"search"}) {
				t.Fatalf("strict-view memory_store action enum = %v, want [search]", enum)
			}
			for _, forbidden := range []string{"category", "content", "importance", "confidence", "id"} {
				if _, exists := props[forbidden]; exists {
					t.Fatalf("strict-view memory_store must not expose mutating parameter %q", forbidden)
				}
			}
		}
	}
	if !foundMem {
		t.Fatalf("strict-view defs missing memory_store")
	}

	var bridgeSpecs []map[string]any
	if err := json.Unmarshal([]byte(StrictBridgeSpecsJSON()), &bridgeSpecs); err != nil {
		t.Fatalf("StrictBridgeSpecsJSON invalid JSON: %v", err)
	}
	if len(bridgeSpecs) != len(want) {
		t.Fatalf("StrictBridgeSpecsJSON len = %d, want %d", len(bridgeSpecs), len(want))
	}
}
