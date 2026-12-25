package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func seedWorldSpecCard(t *testing.T, st *Store) string {
	t.Helper()
	raw := []byte(`{
		"spec": "chara_card_v3",
		"spec_version": "3.0",
		"data": {
			"name": "Clockwork Shop",
			"first_mes": "Opening A",
			"alternate_greetings": ["Opening B"],
			"extensions": {
				"pi_tavern_world": {
					"version": 1,
					"rules": {
						"letter.left": {"deliveryDelay": 720},
						"clock.advance": {"maxDelta": 2880, "maxSettlements": 16}
					},
					"bindings": [
						{"path": "stat_data.world.minute", "source": "clock.minute"},
						{"path": "stat_data.world.items.coins", "source": "item", "subject": "coins"},
						{"path": "stat_data.world.jobs.letter_1.status", "source": "job.status", "subject": "letter_1"}
					],
					"ownedPaths": ["stat_data.world.sealed"]
				}
			}
		}
	}`)
	pc, err := card.ParseCardBytes(raw, "clockwork.json", int64(len(raw)), 100)
	if err != nil {
		t.Fatalf("ParseCardBytes: %v", err)
	}
	pc.Summary.ID = "card-clockwork"
	if err := st.UpsertCardSummaries(context.Background(), []card.CardSummary{pc.Summary}); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	return pc.Summary.ID
}

func TestWorldSpecOwnershipGuardsAndReadTimeProjection(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "w5.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cardID := seedWorldSpecCard(t, st)

	sess, err := st.CreateSessionWithSwipes(ctx, "s-w5", cardID, "W5 Test", []string{"Opening A", "Opening B"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatalf("CreateSessionWithSwipes: %v", err)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ListTurns: err=%v len=%d", err, len(turns))
	}

	// 1. Custom card rule profile (deliveryDelay=720) is used by ApplyWorld.
	v0, err := st.WorldView(ctx, sess.ID)
	if err != nil {
		t.Fatalf("WorldView: %v", err)
	}
	if v0.Profile.DeliveryDelay != 720 {
		t.Fatalf("expected DeliveryDelay 720, got %d", v0.Profile.DeliveryDelay)
	}
	v1, err := st.ApplyWorldView(ctx, WorldWrite{
		Base:  v0.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: NewWorldOperation(sess.ID),
			TriggerID:   "tr1",
			TurnID:      v0.TurnID,
			CandidateID: v0.CandidateID,
			Rule:        world.LeaveLetter,
			Subject:     "letter_1",
		},
	})
	if err != nil {
		t.Fatalf("ApplyWorld letter.left: %v", err)
	}
	if v1.Jobs["letter_1"].DueAt != 720 {
		t.Fatalf("expected letter_1 dueAt=720 from card rule, got %+v", v1.Jobs["letter_1"])
	}
	v2, err := st.ApplyWorldView(ctx, WorldWrite{
		Base:  v1.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: NewWorldOperation(sess.ID),
			TriggerID:   "tr2",
			TurnID:      v1.TurnID,
			CandidateID: v1.CandidateID,
			Rule:        world.AdvanceClock,
			Amount:      720,
		},
	})
	if err != nil {
		t.Fatalf("ApplyWorld clock.advance: %v", err)
	}
	if v2.Minute != 720 || v2.Jobs["letter_1"].Status != "settled" {
		t.Fatalf("expected minute=720 settled, got minute=%d job=%+v", v2.Minute, v2.Jobs["letter_1"])
	}

	// 2. Ownership guard rejects UpdateSessionVars on world-owned path, allows non-world path.
	if err := st.UpdateSessionVars(ctx, sess.ID, `{"stat_data":{"hp":100,"world":{"minute":999}}}`); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on UpdateSessionVars, got %v", err)
	}
	if err := st.UpdateSessionVars(ctx, sess.ID, `{"stat_data":{"hp":85}}`); err != nil {
		t.Fatalf("non-world UpdateSessionVars should succeed: %v", err)
	}

	// 3. Ownership guard rejects CommitTurnTransaction on world-owned path.
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars"})
	if err != nil {
		t.Fatalf("BeginTurnTransaction: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content:  "reply",
		VarsJSON: `{"stat_data":{"hp":85,"world":{"sealed":true}}}`,
	}); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on CommitTurnTransaction, got %v", err)
	}
	_ = st.RevokeTurnTransaction(ctx, tx.RunID, "test cleanup")

	// 4. Ownership guard rejects message.initialize and message.replace on world-owned path.
	page, _, _, err := st.BoundMessageView(ctx, sess.ID, turns[0].ID)
	if err != nil {
		t.Fatalf("BoundMessageView: %v", err)
	}
	binding := MessageBinding{
		SessionID:  sess.ID,
		ActorID:    "desktop",
		GrantID:    "g1",
		FrameEpoch: 1,
		GrantEpoch: 1,
		ExpiresAt:  1 << 60,
	}
	badInit := MessageWrite{
		Version:        1,
		SessionID:      sess.ID,
		TurnID:         page.TurnID,
		CandidateID:    page.CandidateID,
		SelectionEpoch: page.SelectionEpoch,
		OperationID:    "op-bad-init",
		BaseRevision:   0,
		Action:         "message.initialize",
		Value:          json.RawMessage(`{"stat_data":{"world":{"minute":123}}}`),
	}
	if _, err := st.WriteMessage(ctx, badInit, binding, binding); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on message.initialize, got %v", err)
	}
	// Non-world message.replace succeeds.
	goodReplace := badInit
	goodReplace.OperationID = "op-good-replace"
	goodReplace.Action = "message.replace"
	goodReplace.BaseRevision = page.Revision
	goodReplace.Value = json.RawMessage(`{"stat_data":{"hp":85}}`)
	rec, err := st.WriteMessage(ctx, goodReplace, binding, binding)
	if err != nil || rec.Revision != page.Revision+1 {
		t.Fatalf("non-world message.replace failed: rec=%+v err=%v", rec, err)
	}
	// message.replace touching world-owned path fails.
	badReplace := goodReplace
	badReplace.OperationID = "op-bad-replace"
	badReplace.Action = "message.replace"
	badReplace.BaseRevision = rec.Revision
	badReplace.Value = json.RawMessage(`{"stat_data":{"hp":80,"world":{"items":{"coins":999}}}}`)
	if _, err := st.WriteMessage(ctx, badReplace, binding, binding); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("expected ErrWorldOwnedPath on message.replace, got %v", err)
	}

	// 5. Read-time projection in BoundMessageView and ProjectSessionVars reflects candidate A's worldHead without mutating persisted vars_json.
	projPage, _, _, err := st.BoundMessageView(ctx, sess.ID, turns[0].ID)
	if err != nil {
		t.Fatalf("BoundMessageView projected: %v", err)
	}
	var pv map[string]any
	if err := json.Unmarshal(projPage.Value, &pv); err != nil {
		t.Fatal(err)
	}
	if pv["stat_data"].(map[string]any)["world"].(map[string]any)["minute"].(float64) != 720 {
		t.Fatalf("expected projected minute 720 in BoundMessageView, got %s", string(projPage.Value))
	}
	rawSess, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rawSess.VarsJSON != `{"stat_data":{"hp":85}}` {
		t.Fatalf("persisted sessions.vars_json must not contain mirrored world fields, got %s", rawSess.VarsJSON)
	}
	projVars := st.ProjectSessionVars(ctx, sess.ID, rawSess.VarsJSON)
	var sv map[string]any
	if err := json.Unmarshal([]byte(projVars), &sv); err != nil {
		t.Fatal(err)
	}
	if sv["stat_data"].(map[string]any)["world"].(map[string]any)["jobs"].(map[string]any)["letter_1"].(map[string]any)["status"] != "settled" {
		t.Fatalf("expected settled letter_1 in ProjectSessionVars, got %s", projVars)
	}

	// 6. Switch candidate A -> B -> A: B has minute 0, A restores minute 720!
	if _, err := st.SwitchTurnSwipe(ctx, turns[0].ID, 1); err != nil {
		t.Fatalf("SwitchTurnSwipe B: %v", err)
	}
	projB := st.ProjectSessionVars(ctx, sess.ID, rawSess.VarsJSON)
	var svB map[string]any
	_ = json.Unmarshal([]byte(projB), &svB)
	if svB["stat_data"].(map[string]any)["world"].(map[string]any)["minute"].(float64) != 0 {
		t.Fatalf("expected candidate B minute=0, got %s", projB)
	}
	if _, err := st.SwitchTurnSwipe(ctx, turns[0].ID, 0); err != nil {
		t.Fatalf("SwitchTurnSwipe A: %v", err)
	}
	projA := st.ProjectSessionVars(ctx, sess.ID, rawSess.VarsJSON)
	var svA map[string]any
	_ = json.Unmarshal([]byte(projA), &svA)
	if svA["stat_data"].(map[string]any)["world"].(map[string]any)["minute"].(float64) != 720 {
		t.Fatalf("expected candidate A minute=720 after A->B->A, got %s", projA)
	}

	// 7. Reopen DB (restart): projected world state is identical without mutating vars_json.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer st2.Close()
	sess2, err := st2.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sess2.VarsJSON != `{"stat_data":{"hp":85}}` {
		t.Fatalf("after restart vars_json drifted: %s", sess2.VarsJSON)
	}
	projAfterRestart := st2.ProjectSessionVars(ctx, sess.ID, sess2.VarsJSON)
	var svR map[string]any
	_ = json.Unmarshal([]byte(projAfterRestart), &svR)
	if svR["stat_data"].(map[string]any)["world"].(map[string]any)["minute"].(float64) != 720 {
		t.Fatalf("expected minute=720 after restart, got %s", projAfterRestart)
	}

	// 8. Ephemeral session enforces identical ownership guards and read-time projection.
	eph, err := st2.CreateEphemeralSession(ctx, "tmp_w5", cardID, "Clockwork Shop", "Eph", "Opening A", `{"stat_data":{"hp":50}}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	if err := st2.UpdateSessionVars(ctx, eph.ID, `{"stat_data":{"hp":50,"world":{"minute":10}}}`); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("ephemeral UpdateSessionVars must reject world-owned path, got %v", err)
	}
	if err := st2.UpdateSessionVars(ctx, eph.ID, `{"stat_data":{"hp":45}}`); err != nil {
		t.Fatalf("ephemeral non-world UpdateSessionVars failed: %v", err)
	}
	ephView0, err := st2.WorldView(ctx, eph.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ApplyWorldView(ctx, WorldWrite{
		Base:  ephView0.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: NewWorldOperation(eph.ID),
			TriggerID:   "eph1",
			TurnID:      ephView0.TurnID,
			CandidateID: ephView0.CandidateID,
			Rule:        world.ChangeItem,
			Subject:     "coins",
			Amount:      12,
		},
	}); err != nil {
		t.Fatalf("ephemeral ApplyWorldView: %v", err)
	}
	ephProj := st2.ProjectSessionVars(ctx, eph.ID, `{"stat_data":{"hp":45}}`)
	var ephMap map[string]any
	_ = json.Unmarshal([]byte(ephProj), &ephMap)
	if ephMap["stat_data"].(map[string]any)["world"].(map[string]any)["items"].(map[string]any)["coins"].(float64) != 12 {
		t.Fatalf("expected ephemeral projected coins=12, got %s", ephProj)
	}
}
