package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const ownedLeakVars = `{"stat_data":{"hp":50,"world":{"minute":999,"sealed":"forged"}}}`

func assertOnlyOwnedStripped(t *testing.T, label, got string) {
	t.Helper()
	assertOnlyOwnedStrippedHP(t, label, got, "50")
}

func assertOnlyOwnedStrippedHP(t *testing.T, label, got, hp string) {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(got), &obj); err != nil {
		t.Fatalf("%s: invalid vars json %q: %v", label, got, err)
	}
	sd, _ := obj["stat_data"].(map[string]any)
	if sd == nil {
		t.Fatalf("%s: stat_data lost in %q", label, got)
	}
	if _, ok := sd["hp"]; !ok {
		t.Fatalf("%s: non-owned field hp lost in %q", label, got)
	}
	if !strings.Contains(got, `"hp":`+hp) {
		t.Fatalf("%s: non-owned hp value %s not preserved in %q", label, hp, got)
	}
	if w, ok := sd["world"]; ok {
		if _, isMap := w.(map[string]any); isMap {
			t.Fatalf("%s: owned world field survived restore in %q", label, got)
		}
		t.Fatalf("%s: owned world subtree replaced by %v in %q", label, w, got)
	}
}

func openWorldSpecStore(t *testing.T) (*Store, string) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "w-restore.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, seedWorldSpecCard(t, st)
}

func TestResetEphemeralSessionStripsOwnedWorldVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	eph, err := st.CreateEphemeralSession(ctx, "tmp_reset", cardID, "Clockwork Shop", "Ephemeral", "Opening", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	sess, turns, err := st.ResetEphemeralSessionWithSwipes(ctx, eph.ID, []string{"Opening A", "Opening B"}, 0, ownedLeakVars)
	if err != nil {
		t.Fatalf("ResetEphemeralSessionWithSwipes: %v", err)
	}
	assertOnlyOwnedStripped(t, "reset return", sess.VarsJSON)
	got, err := st.GetSession(ctx, eph.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyOwnedStripped(t, "reset stored", got.VarsJSON)
	assertOnlyOwnedStripped(t, "reset stored hp", got.VarsJSON)
	if !strings.Contains(got.VarsJSON, "50") {
		t.Fatalf("reset must keep non-owned hp value: %q", got.VarsJSON)
	}
	if len(turns) != 1 {
		t.Fatalf("expected greeting turn, got %d", len(turns))
	}
	if err := st.UpdateSessionVars(ctx, eph.ID, `{"stat_data":{"hp":50,"world":{"minute":7}}}`); !errors.Is(err, world.ErrWorldOwnedPath) {
		t.Fatalf("ownership guard after reset: %v", err)
	}
}

func TestCreateSessionsStripOwnedWorldVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-create", cardID, "Created", []string{"Opening A"}, 0, ownedLeakVars)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyOwnedStripped(t, "formal create", sess.VarsJSON)
	eph, err := st.CreateEphemeralSessionWithSwipes(ctx, "tmp_create", cardID, "Clockwork Shop", "Eph", []string{"Opening A"}, 0, ownedLeakVars, "")
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyOwnedStripped(t, "ephemeral create", eph.VarsJSON)
}

func TestAppendSwipeStripsOwnedWorldVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-swipe", cardID, "Swipes", []string{"Opening A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ListTurns: %v %d", err, len(turns))
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "Swipe B", nil, `{"stat_data":{"hp":100}}`, "", ownedLeakVars, ""); err != nil {
		t.Fatalf("AppendTurnSwipeWithState: %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	assertOnlyOwnedStripped(t, "formal append swipe", got.VarsJSON)
	stored, err := st.GetTurn(ctx, turns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	assertSwipeSnapshotsSanitized(t, "formal append swipe", stored.StateJSON, "minute", "sealed")

	eph, err := st.CreateEphemeralSession(ctx, "tmp_swipe", cardID, "Clockwork Shop", "Eph", "Opening", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	et, err := st.ListTurns(ctx, eph.ID)
	if err != nil || len(et) != 1 {
		t.Fatalf("ephemeral ListTurns: %v %d", err, len(et))
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, eph.ID, "Swipe B", nil, `{"stat_data":{"hp":100}}`, "", ownedLeakVars, ""); err != nil {
		t.Fatalf("ephemeral AppendTurnSwipeWithState: %v", err)
	}
	egot, _ := st.GetSession(ctx, eph.ID)
	assertOnlyOwnedStripped(t, "ephemeral append swipe", egot.VarsJSON)
	estored, err := st.GetTurn(ctx, et[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	assertSwipeSnapshotsSanitized(t, "ephemeral append swipe", estored.StateJSON, "minute", "sealed")
}

func assertSwipeSnapshotsSanitized(t *testing.T, label, stateJSON string, owned ...string) {
	t.Helper()
	var st TurnState
	if err := json.Unmarshal([]byte(stateJSON), &st); err != nil {
		t.Fatalf("%s: bad state %q: %v", label, stateJSON, err)
	}
	check := func(what, raw string) {
		if raw == "" {
			return
		}
		for _, key := range owned {
			if strings.Contains(raw, `"`+key+`"`) {
				t.Fatalf("%s: %s leaked owned field %q in %s", label, what, key, raw)
			}
		}
	}
	check("top pre", st.PreVarsJSON)
	check("top post", st.PostVarsJSON)
	for i, c := range st.Swipes {
		check(fmt.Sprintf("swipe %d pre", i), c.PreVarsJSON)
		check(fmt.Sprintf("swipe %d post", i), c.PostVarsJSON)
	}
}

func ownedTestSpec() *world.Spec {
	spec := &world.Spec{Version: world.SpecVersion, OwnedPaths: []string{"stat_data.world"}}
	if err := spec.Validate(); err != nil {
		panic(err)
	}
	return spec
}

func TestDirectCommitAndLegacySwipeRestoresStripOwnedWorldVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-direct", cardID, "Direct", []string{"Opening A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "Reply", "", ownedLeakVars, ""); err != nil {
		t.Fatalf("CommitAssistantTurnState: %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	assertOnlyOwnedStripped(t, "formal direct commit", got.VarsJSON)

	eph, err := st.CreateEphemeralSession(ctx, "tmp_direct", cardID, "Clockwork Shop", "Eph", "Opening", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, eph.ID, "Reply", "", ownedLeakVars, ""); err != nil {
		t.Fatalf("ephemeral CommitAssistantTurnState: %v", err)
	}
	egot, _ := st.GetSession(ctx, eph.ID)
	assertOnlyOwnedStripped(t, "ephemeral direct commit", egot.VarsJSON)
}

func TestSwitchSwipeAndRestoreStripLegacyOwnedWorldVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-legacy", cardID, "Legacy", []string{"Old A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	legacy := `{"swipes":[{"content":"Old A","postVarsJson":"{\"stat_data\":{\"hp\":100,\"world\":{\"minute\":999}}}"},{"content":"Old B","postVarsJson":"{\"stat_data\":{\"hp\":50,\"world\":{\"sealed\":\"forged\"}}}"}],"swipeIndex":0}`
	if _, err := st.db.ExecContext(ctx, `UPDATE turns SET state_json = ? WHERE id = ?`, legacy, turns[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO message_candidates(session_id,turn_id,slot) VALUES(?,?,1)`, sess.ID, turns[0].ID); err != nil {
		t.Fatal(err)
	}
	_, switched, err := st.SwitchTurnSwipeWithSession(ctx, turns[0].ID, 1)
	if err != nil {
		t.Fatalf("SwitchTurnSwipeWithSession: %v", err)
	}
	assertOnlyOwnedStripped(t, "formal switch legacy swipe", switched.VarsJSON)
	_, replaced, err := st.ReplaceTurnSwipes(ctx, turns[0].ID, []string{"Old A", "Old B"}, 1)
	if err != nil {
		t.Fatalf("ReplaceTurnSwipes: %v", err)
	}
	assertOnlyOwnedStripped(t, "formal replace legacy swipe", replaced.VarsJSON)

	// Delete floor restores a legacy pre/post snapshot; the owned leaf must not revive.
	sess2, err := st.CreateSessionWithSwipes(ctx, "s-delete", cardID, "Delete", []string{"Opening A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess2.ID, "Reply", `{"preVarsJson":"{\"stat_data\":{\"hp\":100,\"world\":{\"minute\":123}}}","postVarsJson":"{\"stat_data\":{\"hp\":90}}"}`, `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("CommitAssistantTurnState: %v", err)
	}
	all, _ := st.ListTurns(ctx, sess2.ID)
	if err := st.DeleteTurn(ctx, all[len(all)-1].ID, false); err != nil {
		t.Fatalf("DeleteTurn: %v", err)
	}
	got, _ := st.GetSession(ctx, sess2.ID)
	assertOnlyOwnedStrippedHP(t, "formal delete restore", got.VarsJSON, "100")
	forked, err := st.ForkSession(ctx, "s-delete-fork", sess2.ID, all[0].ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	assertOnlyOwnedStrippedHP(t, "formal fork", forked.VarsJSON, "100")

	eph, err := st.CreateEphemeralSession(ctx, "tmp_legacy", cardID, "Clockwork Shop", "Eph", "Old A", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	et, _ := st.ListTurns(ctx, eph.ID)
	entry := st.ephSessions[eph.ID]
	entry.turns[0].StateJSON = legacy
	_, eswitched, err := st.SwitchTurnSwipeWithSession(ctx, et[0].ID, 1)
	if err != nil {
		t.Fatalf("ephemeral SwitchTurnSwipeWithSession: %v", err)
	}
	assertOnlyOwnedStripped(t, "ephemeral switch legacy swipe", eswitched.VarsJSON)
	_, ereplaced, err := st.ReplaceTurnSwipes(ctx, et[0].ID, []string{"Old A", "Old B"}, 1)
	if err != nil {
		t.Fatalf("ephemeral ReplaceTurnSwipes: %v", err)
	}
	assertOnlyOwnedStripped(t, "ephemeral replace legacy swipe", ereplaced.VarsJSON)

	eph2, err := st.CreateEphemeralSession(ctx, "tmp_delete", cardID, "Clockwork Shop", "Eph", "Opening A", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, eph2.ID, "Reply", `{"preVarsJson":"{\"stat_data\":{\"hp\":100,\"world\":{\"sealed\":\"forged\"}}}","postVarsJson":"{\"stat_data\":{\"hp\":90}}"}`, `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("ephemeral CommitAssistantTurnState: %v", err)
	}
	eall, _ := st.ListTurns(ctx, eph2.ID)
	if err := st.DeleteTurn(ctx, eall[len(eall)-1].ID, false); err != nil {
		t.Fatalf("ephemeral DeleteTurn: %v", err)
	}
	egot, _ := st.GetSession(ctx, eph2.ID)
	assertOnlyOwnedStrippedHP(t, "ephemeral delete restore", egot.VarsJSON, "100")
	eforked, err := st.ForkSession(ctx, "tmp_delete_fork", eph2.ID, eall[0].ID)
	if err != nil {
		t.Fatalf("ephemeral ForkSession: %v", err)
	}
	assertOnlyOwnedStrippedHP(t, "ephemeral fork", eforked.VarsJSON, "100")
}

func TestWorldSpecSnapshotFixedAfterCardRemovedForVarsWrites(t *testing.T) {
	ctx := context.Background()
	st, _ := openWorldSpecStore(t)
	const fixedCard = "card-clockwork-fixed"
	firstCard := worldSpecCardSummary(t, fixedCard, 720, true)
	firstCard.FilePath = "clockwork-fixed-first.json"
	if err := st.UpsertCardSummaries(ctx, []card.CardSummary{firstCard}); err != nil {
		t.Fatal(err)
	}
	eph, err := st.CreateEphemeralSession(ctx, "tmp_fixed", fixedCard, "Clockwork Shop", "Eph", "Opening", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	nextCard := worldSpecCardSummary(t, fixedCard, 120, false)
	nextCard.FilePath = "clockwork-fixed-next.json"
	if err := st.UpsertCardSummaries(ctx, []card.CardSummary{nextCard}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ResetEphemeralSessionWithSwipes(ctx, eph.ID, []string{"A"}, 0, ownedLeakVars); err != nil {
		t.Fatalf("reset on fixed snapshot: %v", err)
	}
	got, _ := st.GetSession(ctx, eph.ID)
	assertOnlyOwnedFields(t, "reset after card declaration removed", got.VarsJSON)
}

func TestCorruptWorldSpecSnapshotRejectsRestores(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-bad-spec", cardID, "Bad", []string{"Opening A", "Opening B"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "Swipe B", nil, `{"stat_data":{"hp":100}}`, "", `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("setup swipe: %v", err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "Reply", `{"preVarsJson":"{\"stat_data\":{\"hp\":100}}","postVarsJson":"{\"stat_data\":{\"hp\":90}}"}`, `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("setup commit: %v", err)
	}
	for slot := 0; slot < 2; slot++ {
		if _, err := st.db.ExecContext(ctx, `INSERT OR IGNORE INTO message_state(session_id,turn_id,candidate_id,revision,vars_json,init_from) SELECT session_id,turn_id,candidate_id,1,'{}','new' FROM message_candidates WHERE session_id=? AND turn_id=? AND slot=?`, sess.ID, turns[0].ID, slot); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := st.GetSession(ctx, sess.ID)
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET world_spec_json = ? WHERE id = ?`, `{"version":1,"bindings":[`, sess.ID); err != nil {
		t.Fatal(err)
	}
	var beforeEpoch int64
	if err := st.db.QueryRowContext(ctx, `SELECT max(selection_epoch) FROM message_candidates WHERE session_id = ? AND turn_id = ?`, sess.ID, turns[0].ID).Scan(&beforeEpoch); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turns[0].ID, 1); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("switch must fail on corrupt spec, got %v", err)
	}
	if _, _, err := st.ReplaceTurnSwipes(ctx, turns[0].ID, []string{"Opening A"}, 0); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("replace must fail on corrupt spec, got %v", err)
	}
	if err := st.DeleteTurn(ctx, turns[0].ID, true); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("delete must fail on corrupt spec, got %v", err)
	}
	if _, err := st.ForkSession(ctx, "s-bad-fork", sess.ID, turns[0].ID); err == nil {
		t.Fatal("fork must fail on corrupt spec")
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "Sneaky", "", ownedLeakVars, ""); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("direct commit must fail on corrupt spec, got %v", err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "Sneaky", nil, "", "", ownedLeakVars, ""); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("append swipe must fail on corrupt spec, got %v", err)
	}
	after, _ := st.GetSession(ctx, sess.ID)
	if after.VarsJSON != before.VarsJSON || after.UpdatedAt != before.UpdatedAt {
		t.Fatalf("failed restore mutated session: before=%+v after=%+v", before, after)
	}
	var afterEpoch int64
	if err := st.db.QueryRowContext(ctx, `SELECT max(selection_epoch) FROM message_candidates WHERE session_id = ? AND turn_id = ?`, sess.ID, turns[0].ID).Scan(&afterEpoch); err != nil {
		t.Fatal(err)
	}
	if afterEpoch != beforeEpoch {
		t.Fatalf("failed restore mutated message candidate epoch: %d -> %d", beforeEpoch, afterEpoch)
	}
	list, _ := st.ListTurns(ctx, sess.ID)
	if len(list) != 2 {
		t.Fatalf("failed writes changed turn count: %d", len(list))
	}
}

func TestLegacyEphemeralTurnVarsStripOwnedFieldsOnRestore(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	eph, err := st.CreateEphemeralSession(ctx, "tmp_fixed_turn", cardID, "Clockwork Shop", "Eph", "Opening", `{"stat_data":{"hp":100}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	turns, _ := st.ListTurns(ctx, eph.ID)
	if _, err := st.CommitAssistantTurnState(ctx, eph.ID, "Reply", `{"preVarsJson":"{\"stat_data\":{\"hp\":100,\"world\":{\"sealed\":\"forged\"}}}","postVarsJson":"{\"stat_data\":{\"hp\":90}}"}`, `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("ephemeral commit: %v", err)
	}
	if err := st.DeleteTurn(ctx, turns[0].ID, true); err != nil {
		t.Fatalf("ephemeral truncate: %v", err)
	}
	got, _ := st.GetSession(ctx, eph.ID)
	assertOnlyOwnedStrippedHP(t, "ephemeral truncate restore", got.VarsJSON, "100")
}

func assertOnlyOwnedFields(t *testing.T, label, got string) {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(got), &obj); err != nil {
		t.Fatalf("%s: invalid vars json %q: %v", label, got, err)
	}
	sd, _ := obj["stat_data"].(map[string]any)
	if sd == nil {
		t.Fatalf("%s: stat_data lost in %q", label, got)
	}
	if _, ok := sd["hp"]; !ok {
		t.Fatalf("%s: non-owned field hp lost in %q", label, got)
	}
	if w, ok := sd["world"]; ok {
		if _, isMap := w.(map[string]any); isMap {
			t.Fatalf("%s: owned world field survived restore in %q", label, got)
		}
		t.Fatalf("%s: owned world subtree replaced by %v in %q", label, w, got)
	}
}

func TestFormalLegacyVarsStrippedOnForkAndDeleteRestore(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-legacy-fork", cardID, "Legacy", []string{"Opening A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET vars_json = ? WHERE id = ?`, `{"stat_data":{"hp":100,"world":{"sealed":"forged"}}}`, sess.ID); err != nil {
		t.Fatal(err)
	}
	forked, err := st.ForkSession(ctx, "s-legacy-fork-child", sess.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	assertOnlyOwnedStrippedHP(t, "formal fork whole session", forked.VarsJSON, "100")
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "Reply", `{"preVarsJson":"{\"stat_data\":{\"hp\":100,\"world\":{\"sealed\":\"forged\"}}}","postVarsJson":"{\"stat_data\":{\"hp\":90}}"}`, `{"stat_data":{"hp":90}}`, ""); err != nil {
		t.Fatalf("commit: %v", err)
	}
	all, _ := st.ListTurns(ctx, sess.ID)
	if err := st.DeleteTurn(ctx, all[len(all)-1].ID, false); err != nil {
		t.Fatalf("DeleteTurn: %v", err)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	assertOnlyOwnedStrippedHP(t, "formal delete legacy pre snapshot", got.VarsJSON, "100")
}

func TestCorruptWorldSpecSnapshotRejectsDirectWritesWithoutVars(t *testing.T) {
	ctx := context.Background()
	st, cardID := openWorldSpecStore(t)
	sess, err := st.CreateSessionWithSwipes(ctx, "s-bad-direct", cardID, "Bad", []string{"Opening A"}, 0, `{"stat_data":{"hp":100}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET world_spec_json = ? WHERE id = ?`, `{"version":1,"bindings":[`, sess.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := st.GetSession(ctx, sess.ID)
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "Reply", "", "", ""); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("direct commit without vars must fail on corrupt spec, got %v", err)
	}
	if _, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "Swipe", nil, "", "", "", ""); !errors.Is(err, ErrWorldSpecCorrupt) {
		t.Fatalf("append swipe without vars must fail on corrupt spec, got %v", err)
	}
	after, _ := st.GetSession(ctx, sess.ID)
	if after.UpdatedAt != before.UpdatedAt || after.VarsJSON != before.VarsJSON {
		t.Fatalf("failed writes mutated session: %+v -> %+v", before, after)
	}
	list, _ := st.ListTurns(ctx, sess.ID)
	if len(list) != 1 {
		t.Fatalf("failed writes added turns: %d", len(list))
	}
}
