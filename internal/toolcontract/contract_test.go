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
	if IsStrictViewEligible(ToolUpdateVars) || IsStrictViewEligible(ToolPresetTool) || IsStrictViewEligible("bash") || IsStrictViewEligible("skill_read") {
		t.Fatalf("mutating or external tools must not be strict-view eligible")
	}
	if !IsStrictViewEligible(ToolCardLore) || !IsStrictViewEligible(ToolMemoryStore) || !IsStrictViewEligible(ToolRecallHistory) || !IsStrictViewEligible(ToolWorkspaceRead) {
		t.Fatalf("read-only retrieval tools must be strict-view eligible")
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
