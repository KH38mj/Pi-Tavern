package world

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseSpecJSONValidAndProfile(t *testing.T) {
	raw := []byte(`{
		"version": 1,
		"rules": {
			"letter.left": {"deliveryDelay": 720},
			"clock.advance": {"maxDelta": 1440, "maxSettlements": 16},
			"task.scheduled": {"maxDelay": 10080},
			"item.changed": {"maxAbsDelta": 500}
		},
		"bindings": [
			{"path": "stat_data.world.minute", "source": "clock.minute"},
			{"path": "stat_data.world.items.letter", "source": "item", "subject": "letter"},
			{"path": "stat_data.world.jobs.letter_1.status", "source": "job.status", "subject": "letter_1"}
		],
		"ownedPaths": ["stat_data.world.locked_counter"]
	}`)
	spec, err := ParseSpecJSON(raw)
	if err != nil {
		t.Fatalf("ParseSpecJSON valid failed: %v", err)
	}
	if spec == nil || spec.Version != 1 {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	prof := ProfileFromSpec(spec)
	if prof.DeliveryDelay != 720 || prof.MaxAdvanceMinutes != 1440 || prof.MaxSettlements != 16 || prof.MaxTaskDelay != 10080 || prof.MaxItemDelta != 500 {
		t.Fatalf("unexpected profile: %+v", prof)
	}
	owned := spec.EffectiveOwnedPaths()
	if len(owned) != 4 {
		t.Fatalf("expected 4 effective owned paths, got %v", owned)
	}

	// Deterministic replay uses custom deliveryDelay (720 instead of 2880).
	ev1, err := PlanWithProfile("s1", "", nil, Command{
		OperationID: "op1", TriggerID: "t1", TurnID: 1, CandidateID: "c1",
		Rule: LeaveLetter, Subject: "letter_1",
	}, "e1", 1000, prof)
	if err != nil {
		t.Fatalf("PlanWithProfile letter.left: %v", err)
	}
	ev2, err := PlanWithProfile("s1", ev1.ID, []Event{ev1}, Command{
		OperationID: "op2", TriggerID: "t2", TurnID: 1, CandidateID: "c1",
		Rule: AdvanceClock, Amount: 720,
	}, "e2", 2000, prof)
	if err != nil {
		t.Fatalf("PlanWithProfile clock.advance: %v", err)
	}
	if len(ev2.Effects) != 1 || ev2.Effects[0].Kind != "letter.delivered" || ev2.Effects[0].Minute != 720 {
		t.Fatalf("expected custom 720m letter delivery, got %+v", ev2.Effects)
	}
	// Exceeding profile maxDelta (1440) fails cleanly.
	if _, err := PlanWithProfile("s1", ev2.ID, []Event{ev1, ev2}, Command{
		OperationID: "op3", TriggerID: "t3", TurnID: 1, CandidateID: "c1",
		Rule: AdvanceClock, Amount: 1441,
	}, "e3", 3000, prof); !errors.Is(err, errInvalidDelta) {
		t.Fatalf("expected errInvalidDelta for delta > profile maxDelta, got %v", err)
	}
}

func TestParseSpecJSONRejectsInvalidPayloads(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"wrong_version", `{"version":2}`},
		{"unknown_field", `{"version":1,"exec":"alert(1)"}`},
		{"unknown_rule", `{"version":1,"rules":{"custom.script":{}}}`},
		{"excessive_delay", `{"version":1,"rules":{"letter.left":{"deliveryDelay":9999999}}}`},
		{"zero_delay", `{"version":1,"rules":{"letter.left":{"deliveryDelay":0}}}`},
		{"excessive_settlements", `{"version":1,"rules":{"clock.advance":{"maxSettlements":129}}}`},
		{"proto_pollution_key", `{"version":1,"rules":{"__proto__":{}}}`},
		{"proto_pollution_path", `{"version":1,"ownedPaths":["stat_data.__proto__.pollute"]}`},
		{"constructor_path", `{"version":1,"ownedPaths":["stat_data.constructor.x"]}`},
		{"executable_script", `{"version":1,"ownedPaths":["stat_data.<script>alert(1)</script>"]}`},
		{"executable_ejs", `{"version":1,"bindings":[{"path":"stat_data.x","source":"item","subject":"<% eval(1) %>"}]}`},
		{"executable_arrow", `{"version":1,"bindings":[{"path":"stat_data.x","source":"item","subject":"()=>1"}]}`},
		{"non_stat_data_path", `{"version":1,"ownedPaths":["other.minute"]}`},
		{"root_stat_data_only", `{"version":1,"ownedPaths":["stat_data"]}`},
		{"overlapping_bindings", `{"version":1,"bindings":[{"path":"stat_data.world","source":"items"},{"path":"stat_data.world.sword","source":"item","subject":"sword"}]}`},
		{"missing_subject", `{"version":1,"bindings":[{"path":"stat_data.item","source":"item"}]}`},
		{"unexpected_subject", `{"version":1,"bindings":[{"path":"stat_data.min","source":"clock.minute","subject":"x"}]}`},
		{"not_object", `["version"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := ParseSpecJSON([]byte(tc.raw))
			if err == nil || !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("%s: expected ErrInvalidSpec, got spec=%+v err=%v", tc.name, spec, err)
			}
		})
	}
}

func TestOwnershipGuardsAndReadTimeProjection(t *testing.T) {
	spec, err := ParseSpecJSON([]byte(`{
		"version": 1,
		"bindings": [
			{"path": "stat_data.world.minute", "source": "clock.minute"},
			{"path": "stat_data.world.items.coins", "source": "item", "subject": "coins"},
			{"path": "stat_data.world.jobs.letter_1.status", "source": "job.status", "subject": "letter_1"}
		],
		"ownedPaths": ["stat_data.world.sealed"]
	}`))
	if err != nil {
		t.Fatal(err)
	}

	// Patch touching owned path fails.
	if err := CheckPatchOwnership(spec, map[string]any{
		"stat_data": map[string]any{"world": map[string]any{"minute": 999}},
	}); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on direct patch, got %v", err)
	}
	// Patch wiping ancestor fails.
	if err := CheckPatchOwnership(spec, map[string]any{
		"stat_data": map[string]any{"world": nil},
	}); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on ancestor wipe, got %v", err)
	}
	// Patch touching non-world sibling succeeds.
	if err := CheckPatchOwnership(spec, map[string]any{
		"stat_data": map[string]any{"hp": 95, "world": map[string]any{"mood": "calm"}},
	}); err != nil {
		t.Fatalf("non-world sibling patch should succeed, got %v", err)
	}

	// Message write containing owned path fails.
	if err := CheckMessageWriteOwnership(spec, []byte(`{"stat_data":{"world":{"sealed":true}}}`)); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on message write, got %v", err)
	}
	if err := CheckMessageWriteOwnership(spec, []byte(`{"stat_data":{"hp":100}}`)); err != nil {
		t.Fatalf("non-world message write should succeed, got %v", err)
	}

	// Full vars mutation check.
	if err := CheckVarsMutation(spec, `{"stat_data":{"hp":100}}`, `{"stat_data":{"hp":100,"world":{"minute":5}}}`); !errors.Is(err, ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on vars mutation, got %v", err)
	}
	if err := CheckVarsMutation(spec, `{"stat_data":{"hp":100}}`, `{"stat_data":{"hp":80}}`); err != nil {
		t.Fatalf("non-world vars mutation should succeed, got %v", err)
	}

	// Read-time projection overlays live world state without mutating base.
	proj := Projection{
		Minute: 1440,
		Items:  map[string]int64{"coins": 42},
		Jobs:   map[string]Job{"letter_1": {ID: "letter_1", DueAt: 2880, Status: "pending"}},
	}
	baseJSON := `{"stat_data":{"hp":88}}`
	outJSON := ProjectStatData(spec, proj, baseJSON)
	var out map[string]any
	if err := json.Unmarshal([]byte(outJSON), &out); err != nil {
		t.Fatal(err)
	}
	sd := out["stat_data"].(map[string]any)
	if sd["hp"].(float64) != 88 {
		t.Fatalf("lost non-world field hp: %+v", sd)
	}
	w := sd["world"].(map[string]any)
	if w["minute"].(float64) != 1440 {
		t.Fatalf("expected minute 1440, got %v", w["minute"])
	}
	if w["items"].(map[string]any)["coins"].(float64) != 42 {
		t.Fatalf("expected coins 42, got %v", w["items"])
	}
	if w["jobs"].(map[string]any)["letter_1"].(map[string]any)["status"] != "pending" {
		t.Fatalf("expected letter_1 pending, got %v", w["jobs"])
	}
}

func TestPersistableVarsChangeSkipsWorldOwnedPaths(t *testing.T) {
	spec, err := ParseSpecJSON([]byte(`{
		"version": 1,
		"bindings": [
			{"path": "stat_data.world.minute", "source": "clock.minute"},
			{"path": "stat_data.world.items.coins", "source": "item", "subject": "coins"}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	persisted := `{"stat_data":{"hp":80,"world":{"mood":"calm"}}}`
	before := map[string]any{
		"stat_data": map[string]any{
			"hp":      float64(80),
			"world":   map[string]any{"mood": "calm", "minute": float64(0), "items": map[string]any{"coins": float64(0)}},
			"tracked": float64(1),
		},
	}
	after := map[string]any{
		"stat_data": map[string]any{
			"hp":      float64(95),
			"world":   map[string]any{"mood": "happy", "minute": float64(720), "items": map[string]any{"coins": float64(99)}},
			"tracked": float64(1),
		},
	}
	got := PersistableVarsAfterChange(spec, persisted, before, after)
	var out map[string]any
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatal(err)
	}
	sd := out["stat_data"].(map[string]any)
	if sd["hp"].(float64) != 95 {
		t.Fatalf("expected non-owned hp change applied, got %s", got)
	}
	w := sd["world"].(map[string]any)
	if w["mood"] != "happy" {
		t.Fatalf("expected non-owned nested mood change applied, got %s", got)
	}
	if _, ok := w["minute"]; ok {
		t.Fatalf("world-owned projected minute leaked into persisted vars: %s", got)
	}
	if items, ok := w["items"].(map[string]any); ok {
		if _, ok := items["coins"]; ok {
			t.Fatalf("world-owned projected coins leaked into persisted vars: %s", got)
		}
	}
	// Only touching a world-owned path must leave persisted JSON unchanged.
	beforeOnlyOwned := map[string]any{"stat_data": map[string]any{"hp": float64(80), "world": map[string]any{"minute": float64(0)}}}
	afterOnlyOwned := map[string]any{"stat_data": map[string]any{"hp": float64(80), "world": map[string]any{"minute": float64(500)}}}
	if gotSame := PersistableVarsAfterChange(spec, persisted, beforeOnlyOwned, afterOnlyOwned); gotSame != persisted {
		t.Fatalf("world-owned-only change must not alter persisted vars: %s", gotSame)
	}
	if err := CheckVarsMutation(spec, persisted, got); err != nil {
		t.Fatalf("result must pass ownership guard: %v", err)
	}

	stripped := StripOwnedPathsJSON(spec, `{"stat_data":{"hp":80,"world":{"minute":5,"items":{"coins":9},"mood":"calm"}}}`)
	var strippedMap map[string]any
	if err := json.Unmarshal([]byte(stripped), &strippedMap); err != nil {
		t.Fatal(err)
	}
	ssd := strippedMap["stat_data"].(map[string]any)
	if ssd["hp"].(float64) != 80 {
		t.Fatalf("strip removed non-world field: %s", stripped)
	}
	if _, ok := ssd["world"].(map[string]any)["minute"]; ok {
		t.Fatalf("strip left owned minute: %s", stripped)
	}
	if ssd["world"].(map[string]any)["mood"] != "calm" {
		t.Fatalf("strip removed non-owned sibling: %s", stripped)
	}
	if err := CheckVarsMutation(spec, `{}`, stripped); err != nil {
		t.Fatalf("stripped init vars must pass ownership guard: %v", err)
	}
}
