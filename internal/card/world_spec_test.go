package card

import (
	"errors"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func TestParseCardWorldSpecValid(t *testing.T) {
	raw := []byte(`{
		"spec": "chara_card_v3",
		"spec_version": "3.0",
		"data": {
			"name": "Clockwork Shop",
			"description": "A shop with custom letter delivery.",
			"first_mes": "Welcome.",
			"character_book": {
				"name": "Shop Lore",
				"entries": [
					{
						"id": 1,
						"comment": "Public Hours",
						"keys": ["hours"],
						"enabled": true,
						"content": "Open 9 to 5.",
						"audience": {"public": true}
					},
					{
						"id": 2,
						"comment": "Clerk Secret",
						"keys": ["vault"],
						"enabled": true,
						"content": "Vault code 1234.",
						"extensions": {"pi_tavern_audience": {"readers": ["clerk"]}}
					},
					{
						"id": 3,
						"comment": "Untagged Legacy",
						"keys": ["legacy"],
						"enabled": true,
						"content": "Legacy lore."
					}
				]
			},
			"extensions": {
				"pi_tavern_world": {
					"version": 1,
					"rules": {
						"letter.left": {"deliveryDelay": 720}
					},
					"bindings": [
						{"path": "stat_data.world.minute", "source": "clock.minute"},
						{"path": "stat_data.world.items.letter", "source": "item", "subject": "letter"}
					]
				}
			}
		}
	}`)
	pc, err := ParseCardBytes(raw, "shop.json", int64(len(raw)), 100)
	if err != nil {
		t.Fatalf("ParseCardBytes valid world spec failed: %v", err)
	}
	if pc.WorldSpec == nil || pc.Summary.WorldSpec == nil {
		t.Fatalf("expected WorldSpec populated on ParsedCard and CardSummary")
	}
	prof := world.ProfileFromSpec(pc.WorldSpec)
	if prof.DeliveryDelay != 720 {
		t.Fatalf("expected DeliveryDelay 720, got %d", prof.DeliveryDelay)
	}
	if len(pc.LoreEntries) != 3 {
		t.Fatalf("expected 3 lore entries, got %d", len(pc.LoreEntries))
	}
	if pc.LoreEntries[0].Audience == nil || !pc.LoreEntries[0].Audience.Public {
		t.Fatalf("expected public audience on entry 0, got %+v", pc.LoreEntries[0].Audience)
	}
	if pc.LoreEntries[1].Audience == nil || !pc.LoreEntries[1].Audience.VisibleTo([]string{"clerk"}) || pc.LoreEntries[1].Audience.VisibleTo([]string{"courier"}) {
		t.Fatalf("expected clerk-only audience on entry 1, got %+v", pc.LoreEntries[1].Audience)
	}
	if pc.LoreEntries[2].Audience != nil {
		t.Fatalf("expected nil audience on untagged entry 2, got %+v", pc.LoreEntries[2].Audience)
	}
}

func TestParseCardWorldSpecRejectsInvalidNoFallback(t *testing.T) {
	cases := []struct {
		name string
		spec string
	}{
		{"unknown_rule", `{"version":1,"rules":{"hack.eval":{}}}`},
		{"excessive_delay", `{"version":1,"rules":{"letter.left":{"deliveryDelay":99999999}}}`},
		{"proto_key", `{"version":1,"ownedPaths":["stat_data.__proto__.x"]}`},
		{"executable_payload", `{"version":1,"bindings":[{"path":"stat_data.a","source":"item","subject":"<script>x</script>"}]}`},
		{"bad_version", `{"version":99}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Bad","first_mes":"Hi","extensions":{"pi_tavern_world":` + tc.spec + `}}}`)
			pc, err := ParseCardBytes(raw, "bad.json", int64(len(raw)), 100)
			if err == nil || !errors.Is(err, world.ErrInvalidSpec) {
				t.Fatalf("%s: expected ErrInvalidSpec with no silent fallback, got pc=%+v err=%v", tc.name, pc, err)
			}
		})
	}
}

func TestParseCardLegacyWithoutWorldSpecUnchanged(t *testing.T) {
	raw := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Legacy","first_mes":"Hi"}}`)
	pc, err := ParseCardBytes(raw, "legacy.json", int64(len(raw)), 100)
	if err != nil {
		t.Fatalf("legacy card failed: %v", err)
	}
	if pc.WorldSpec != nil || pc.Summary.WorldSpec != nil {
		t.Fatalf("legacy card should have nil WorldSpec")
	}
}
