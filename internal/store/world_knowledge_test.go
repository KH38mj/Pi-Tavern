package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	worldKnowledgeSecretA = "PRIVATE-LETTER-SENTINEL-7f3a"
	worldKnowledgeSecretB = "PRIVATE-LETTER-SENTINEL-c947"
)

func worldNoteWrite(t *testing.T, v WorldView, note world.Note) WorldWrite {
	t.Helper()
	encoded, err := world.EncodeNote(note)
	if err != nil {
		t.Fatalf("encode %s note: %v", note.Kind, err)
	}
	op := NewWorldOperation(v.SessionID)
	return WorldWrite{
		Base:  v.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: op,
			TriggerID:   op,
			TurnID:      v.TurnID,
			CandidateID: v.CandidateID,
			Rule:        world.RecordNote,
			Knowledge:   encoded,
		},
	}
}

func worldApplyNote(t *testing.T, db *Store, v WorldView, note world.Note) WorldView {
	t.Helper()
	if _, err := db.ApplyWorld(context.Background(), worldNoteWrite(t, v, note)); err != nil {
		t.Fatalf("apply %s note: %v", note.Kind, err)
	}
	return worldRead(t, db, v.SessionID)
}

func requireWorldKnowledge(t *testing.T, db *Store, v WorldView, minute int64, present []string, wantSpeech, wantFact string) world.Knowledge {
	t.Helper()
	got, err := db.WorldKnowledge(context.Background(), v.WorldAnchor, minute, present)
	if err != nil {
		t.Fatalf("WorldKnowledge(minute=%d present=%v): %v", minute, present, err)
	}
	if wantSpeech == "" {
		if len(got.Speech) != 0 {
			t.Fatalf("present %v leaked speech: %+v", present, got.Speech)
		}
	} else if len(got.Speech) != 1 || got.Speech[0].Text != wantSpeech {
		t.Fatalf("present %v speech=%+v want %q", present, got.Speech, wantSpeech)
	}
	if wantFact == "" {
		if len(got.Facts) != 0 {
			t.Fatalf("present %v leaked facts: %+v", present, got.Facts)
		}
	} else if len(got.Facts) != 1 || got.Facts[0].Value != wantFact {
		t.Fatalf("present %v facts=%+v want %q", present, got.Facts, wantFact)
	}
	return got
}

func requireNoWorldSecret(t *testing.T, v WorldView, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal WorldView: %v", err)
	}
	blob := string(raw)
	for _, secret := range secrets {
		if strings.Contains(blob, secret) {
			t.Fatalf("WorldView JSON leaked %q: %s", secret, blob)
		}
	}
	for _, field := range []string{"Listeners", "Knowledge", "RecordedAt"} {
		if strings.Contains(blob, field) {
			t.Fatalf("WorldView JSON leaked operational field %q: %s", field, blob)
		}
	}
}

func TestWorldKnowledgePrivateSpeechScopesAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "knowledge.db")
	db := openWorldJournalStore(t, path)
	sid := "world_knowledge_speech"
	v := worldFixture(t, db, sid)
	v = worldApply(t, db, v, world.AdvanceClock, "", 100)
	beforeNote := v.WorldAnchor
	speech := world.Note{
		Kind:      "speech",
		Speaker:   "clerk",
		Listeners: []string{"player"},
		Text:      worldKnowledgeSecretA,
		Scope:     world.Audience{Readers: []string{"player", "clerk"}},
	}
	v = worldApplyNote(t, db, v, speech)
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, db, v, 100, []string{"clerk"}, worldKnowledgeSecretA, "")
	for _, present := range [][]string{nil, {}, {"messenger"}, {"player", "messenger"}, {""}} {
		requireWorldKnowledge(t, db, v, 100, present, "", "")
	}
	requireWorldKnowledge(t, db, v, 99, []string{"player", "clerk"}, "", "")
	if _, err := db.WorldKnowledge(ctx, beforeNote, 100, []string{"player", "clerk"}); err == nil {
		t.Fatal("stale anchor before the note must be rejected")
	}
	requireNoWorldSecret(t, v, worldKnowledgeSecretA)
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	after := worldRead(t, reopened, sid)
	if after.WorldAnchor != v.WorldAnchor {
		t.Fatalf("reopen changed anchor: got %+v want %+v", after.WorldAnchor, v.WorldAnchor)
	}
	requireWorldKnowledge(t, reopened, after, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, reopened, after, 100, nil, "", "")
	if _, err := reopened.WorldKnowledge(ctx, beforeNote, 100, []string{"player", "clerk"}); err == nil {
		t.Fatal("stale anchor after reopen must be rejected")
	}
}

func TestWorldKnowledgeSameTextBranchSwitchABA(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "knowledge_switch.db"))
	sid := "world_knowledge_switch"
	v := worldFixture(t, db, sid)
	turns, err := db.ListTurns(ctx, sid)
	if err != nil || len(turns) != 1 || turns[0].Content != "same" {
		t.Fatalf("fixture must have identical candidate text: %+v err=%v", turns, err)
	}
	vA := worldApply(t, db, v, world.AdvanceClock, "", 100)
	aBase := vA.WorldAnchor
	vA = worldApplyNote(t, db, vA, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: worldKnowledgeSecretA, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	requireWorldKnowledge(t, db, vA, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, db, vA, 100, nil, "", "")
	if _, err := db.SwitchTurnSwipe(ctx, vA.TurnID, 1); err != nil {
		t.Fatalf("switch to same-text candidate B: %v", err)
	}
	vB := worldRead(t, db, sid)
	if vB.TurnID != vA.TurnID || vB.CandidateID == vA.CandidateID || vB.Minute != 0 {
		t.Fatalf("B must be a distinct same-turn candidate: %+v (A=%+v)", vB, vA)
	}
	vB = worldApply(t, db, vB, world.AdvanceClock, "", 100)
	vB = worldApplyNote(t, db, vB, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"guest"},
		Text: worldKnowledgeSecretB, Scope: world.Audience{Readers: []string{"clerk", "guest"}},
	})
	requireWorldKnowledge(t, db, vB, 100, []string{"clerk", "guest"}, worldKnowledgeSecretB, "")
	requireWorldKnowledge(t, db, vB, 100, []string{"player", "clerk"}, "", "")
	requireWorldKnowledge(t, db, vB, 100, nil, "", "")
	if _, err := db.SwitchTurnSwipe(ctx, vA.TurnID, 0); err != nil {
		t.Fatalf("switch back to candidate A: %v", err)
	}
	turns, err = db.ListTurns(ctx, sid)
	if err != nil || len(turns) != 1 || turns[0].Content != "same" {
		t.Fatalf("candidates must keep identical text after switching: %+v err=%v", turns, err)
	}
	backA := worldRead(t, db, sid)
	if backA.TurnID != vA.TurnID || backA.CandidateID != vA.CandidateID || backA.Head != vA.Head || backA.Minute != 100 {
		t.Fatalf("A after A/B/A switch wrong: %+v (before=%+v)", backA, vA)
	}
	requireWorldKnowledge(t, db, backA, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, db, backA, 100, []string{"clerk", "guest"}, "", "")
	if _, err := db.WorldKnowledge(ctx, aBase, 100, []string{"player", "clerk"}); err == nil {
		t.Fatal("pre-note anchor must be rejected after switching back")
	}
	if _, err := db.WorldKnowledge(ctx, vB.WorldAnchor, 100, []string{"clerk", "guest"}); err == nil {
		t.Fatal("previous candidate anchor must be rejected after switching to A")
	}
	requireNoWorldSecret(t, backA, worldKnowledgeSecretA, worldKnowledgeSecretB)
}

func TestWorldKnowledgeBranchHiddenCandidate(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "knowledge_branch.db"))
	sid := "world_knowledge_branch_candidate"
	v := worldFixture(t, db, sid)
	v = worldApply(t, db, v, world.AdvanceClock, "", 100)
	branchTurn, err := db.AppendTurn(ctx, sid, "assistant", "分支 A：公开门牌", "{}")
	if err != nil {
		t.Fatalf("append branch A turn: %v", err)
	}
	vA := worldRead(t, db, sid)
	vA = worldApplyNote(t, db, vA, world.Note{
		Kind: "initial", FactID: "shop-door", Subject: "shop", Predicate: "door",
		Value: "open", Scope: world.Audience{Public: true},
	})
	if vA.TurnID != branchTurn.ID || vA.Minute != 100 {
		t.Fatalf("branch A anchor wrong: %+v", vA.WorldAnchor)
	}
	requireWorldKnowledge(t, db, vA, 100, nil, "", "open")
	if _, err := db.AppendTurnSwipe(ctx, sid, "分支 B：私信", nil); err != nil {
		t.Fatalf("append branch B swipe: %v", err)
	}
	vB := worldRead(t, db, sid)
	if vB.TurnID != branchTurn.ID || vB.CandidateID == vA.CandidateID || vB.Minute != 100 {
		t.Fatalf("branch B must be a distinct candidate at minute 100: %+v (A=%+v)", vB, vA)
	}
	vB = worldApplyNote(t, db, vB, world.Note{
		Kind: "speech", Speaker: "player", Listeners: []string{"clerk"},
		Text: worldKnowledgeSecretB, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	requireWorldKnowledge(t, db, vB, 100, []string{"player", "clerk"}, worldKnowledgeSecretB, "")
	requireWorldKnowledge(t, db, vB, 100, []string{"clerk"}, worldKnowledgeSecretB, "")
	for _, present := range [][]string{nil, {}, {"player", "messenger"}, {"messenger"}} {
		requireWorldKnowledge(t, db, vB, 100, present, "", "")
	}
	if _, err := db.SwitchTurnSwipe(ctx, branchTurn.ID, 0); err != nil {
		t.Fatalf("switch to branch A: %v", err)
	}
	backA := worldRead(t, db, sid)
	if backA.CandidateID != vA.CandidateID || backA.Minute != 100 {
		t.Fatalf("branch A view wrong after switch: %+v", backA)
	}
	requireWorldKnowledge(t, db, backA, 100, nil, "", "open")
	requireWorldKnowledge(t, db, backA, 100, []string{"player", "clerk"}, "", "open")
	if _, err := db.SwitchTurnSwipe(ctx, branchTurn.ID, 1); err != nil {
		t.Fatalf("switch back to branch B: %v", err)
	}
	backB := worldRead(t, db, sid)
	if backB.CandidateID != vB.CandidateID || backB.Minute != 100 {
		t.Fatalf("branch B view wrong after switch: %+v", backB)
	}
	requireWorldKnowledge(t, db, backB, 100, []string{"player", "clerk"}, worldKnowledgeSecretB, "")
	if _, err := db.WorldKnowledge(ctx, vB.WorldAnchor, 100, []string{"player", "clerk"}); err == nil {
		t.Fatal("old branch B anchor must be rejected after switching back")
	}
	requireNoWorldSecret(t, backB, worldKnowledgeSecretB)
	if _, err := db.ForkSession(ctx, "copy", sid, backB.TurnID); err != nil {
		t.Fatal(err)
	}
	fork := worldRead(t, db, "copy")
	requireWorldKnowledge(t, db, fork, 100, []string{"player"}, worldKnowledgeSecretB, "")
	if _, err := db.SwitchTurnSwipe(ctx, fork.TurnID, 0); err != nil {
		t.Fatal(err)
	}
	requireWorldKnowledge(t, db, worldRead(t, db, "copy"), 100, nil, "", "open")
	requireWorldKnowledge(t, db, backB, 100, []string{"player"}, worldKnowledgeSecretB, "")
}

func TestWorldKnowledgeEphemeralPromotionPreservesScopes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "knowledge_promote.db")
	db := openWorldJournalStore(t, path)
	tmp := "tmp_world_knowledge"
	v := worldFixture(t, db, tmp)
	v = worldApply(t, db, v, world.AdvanceClock, "", 100)
	v = worldApplyNote(t, db, v, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: worldKnowledgeSecretA, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, db, v, 100, nil, "", "")
	tmpBase := v.WorldAnchor
	if _, _, err := db.PromoteSession(ctx, tmp, "perm_world_knowledge", ""); err != nil {
		t.Fatalf("promote session: %v", err)
	}
	promoted := worldRead(t, db, "perm_world_knowledge")
	if promoted.WorldAnchor == tmpBase || promoted.SessionID != "perm_world_knowledge" || promoted.Minute != 100 {
		t.Fatalf("promoted anchor wrong: %+v (tmp=%+v)", promoted.WorldAnchor, tmpBase)
	}
	requireWorldKnowledge(t, db, promoted, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, db, promoted, 100, []string{"player", "messenger"}, "", "")
	requireWorldKnowledge(t, db, promoted, 100, nil, "", "")
	requireNoWorldSecret(t, promoted, worldKnowledgeSecretA)
	if _, err := db.WorldKnowledge(ctx, tmpBase, 100, []string{"player", "clerk"}); err == nil {
		t.Fatal("retired ephemeral anchor must be rejected after promotion")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close promoted store: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen promoted store: %v", err)
	}
	defer reopened.Close()
	after := worldRead(t, reopened, "perm_world_knowledge")
	if after.WorldAnchor != promoted.WorldAnchor {
		t.Fatalf("promoted reopen changed anchor: got %+v want %+v", after.WorldAnchor, promoted.WorldAnchor)
	}
	requireWorldKnowledge(t, reopened, after, 100, []string{"player", "clerk"}, worldKnowledgeSecretA, "")
	requireWorldKnowledge(t, reopened, after, 100, nil, "", "")
}

func TestWorldKnowledgeLockedFactRejectsCorrectionWithoutSideEffect(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "knowledge_lock.db"))
	sid := "world_knowledge_lock"
	v := worldFixture(t, db, sid)
	v = worldApply(t, db, v, world.AdvanceClock, "", 99)
	privateScope := world.Audience{Readers: []string{"player", "clerk"}}
	v = worldApplyNote(t, db, v, world.Note{
		Kind: "initial", FactID: "clerk-drink", Subject: "clerk", Predicate: "drink",
		Value: "coffee", Scope: world.Audience{Public: true},
	})
	requireWorldKnowledge(t, db, v, 99, nil, "", "coffee")
	// A change at the exact start would create an empty prior interval.
	if _, err := db.ApplyWorld(ctx, worldNoteWrite(t, v, world.Note{Kind: "change", FactID: "clerk-drink", BaseRevision: 1, Value: "tea", Scope: privateScope})); err != world.ErrFactChangeTime {
		t.Fatalf("same-minute change: %v", err)
	}
	v = worldApply(t, db, v, world.AdvanceClock, "", 1)
	v = worldApplyNote(t, db, v, world.Note{Kind: "change", FactID: "clerk-drink", BaseRevision: 1, Value: "tea", Scope: privateScope})
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, "", "tea")
	requireWorldKnowledge(t, db, v, 100, []string{"guest"}, "", "")
	v = worldApplyNote(t, db, v, world.Note{Kind: "lock", FactID: "clerk-drink", BaseRevision: 2, Scope: privateScope})
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, "", "tea")
	beforeReject := worldRead(t, db, sid)
	eventsBefore := len(worldTurnEvents(t, db, sid))
	_, err := db.ApplyWorld(ctx, worldNoteWrite(t, beforeReject, world.Note{
		Kind: "correct", FactID: "clerk-drink", BaseRevision: 3, Value: "water", Scope: world.Audience{Public: true},
	}))
	if err == nil {
		t.Fatal("correction of a locked fact must be rejected")
	}
	afterReject := worldRead(t, db, sid)
	if afterReject.WorldAnchor != beforeReject.WorldAnchor {
		t.Fatalf("rejected correction changed world anchor: got %+v want %+v", afterReject.WorldAnchor, beforeReject.WorldAnchor)
	}
	if got := len(worldTurnEvents(t, db, sid)); got != eventsBefore {
		t.Fatalf("rejected correction appended event: %d -> %d", eventsBefore, got)
	}
	requireWorldKnowledge(t, db, afterReject, 100, []string{"player", "clerk"}, "", "tea")
	requireWorldKnowledge(t, db, afterReject, 100, nil, "", "")
	v = worldApplyNote(t, db, afterReject, world.Note{Kind: "unlock", FactID: "clerk-drink", BaseRevision: 3, Scope: privateScope})
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, "", "tea")
	v = worldApplyNote(t, db, v, world.Note{Kind: "correct", FactID: "clerk-drink", BaseRevision: 4, Value: "water", Scope: world.Audience{Public: true}})
	requireWorldKnowledge(t, db, v, 100, []string{"player", "clerk"}, "", "water")
	requireWorldKnowledge(t, db, v, 100, []string{"guest"}, "", "")
	requireWorldKnowledge(t, db, v, 99, nil, "", "coffee")
	if _, err := db.ForkSession(ctx, "copy", sid, v.TurnID); err != nil {
		t.Fatal(err)
	}
	copyView := worldRead(t, db, "copy")
	var copiedID string
	for _, e := range worldTurnEvents(t, db, "copy") {
		if e.Command.Rule != world.RecordNote {
			continue
		}
		var n world.Note
		if json.Unmarshal([]byte(e.Command.Knowledge), &n) != nil || n.FactID == "" || n.FactID == "clerk-drink" || copiedID != "" && n.FactID != copiedID {
			t.Fatal("fork failed to rekey fact chain")
		}
		copiedID = n.FactID
	}
	requireWorldKnowledge(t, db, copyView, 100, []string{"player"}, "", "water")
	requireWorldKnowledge(t, db, copyView, 100, []string{"guest"}, "", "")
	copyView = worldApplyNote(t, db, copyView, world.Note{Kind: "correct", FactID: copiedID, BaseRevision: 5, Value: "juice", Scope: privateScope})
	requireWorldKnowledge(t, db, copyView, 100, []string{"player"}, "", "juice")
	requireWorldKnowledge(t, db, v, 100, []string{"player"}, "", "water")
	beforeInvalid := worldRead(t, db, sid)
	invalid := world.Note{Kind: "speech", Speaker: "clerk", Listeners: []string{"player"}, Text: "INVALID-SCOPE", Scope: world.Audience{}}
	encoded, err := world.EncodeNote(invalid)
	if err == nil {
		op := NewWorldOperation(sid)
		_, err = db.ApplyWorld(ctx, WorldWrite{
			Base: beforeInvalid.WorldAnchor, Actor: "desktop",
			Command: world.Command{OperationID: op, TriggerID: op, TurnID: beforeInvalid.TurnID, CandidateID: beforeInvalid.CandidateID, Rule: world.RecordNote, Knowledge: encoded},
		})
	}
	if err == nil {
		t.Fatal("note with invalid scope must be rejected")
	}
	if afterInvalid := worldRead(t, db, sid); afterInvalid.WorldAnchor != beforeInvalid.WorldAnchor {
		t.Fatalf("invalid scope changed world: got %+v want %+v", afterInvalid.WorldAnchor, beforeInvalid.WorldAnchor)
	}
}

func TestWorldKnowledgeRejectsForgedWrites(t *testing.T) {
	ctx := context.Background()
	db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "guard.db"))
	for _, sid := range []string{"guard", "tmp_guard"} {
		v := worldFixture(t, db, sid)
		w := worldNoteWrite(t, v, world.Note{Kind: "initial", FactID: "f", Subject: "hero", Predicate: "mood", Value: worldKnowledgeSecretA, Scope: world.Audience{Readers: []string{"hero"}}})
		for _, tamper := range []func(*WorldWrite){
			func(x *WorldWrite) { x.Actor = "script" },
			func(x *WorldWrite) { x.Actor = "turn:test" },
			func(x *WorldWrite) { x.Command.Knowledge += " " },
			func(x *WorldWrite) { x.Command.Knowledge = `{"extra":true,` + x.Command.Knowledge[1:] },
			func(x *WorldWrite) { x.Command.Knowledge = `{"Kind":"speech",` + x.Command.Knowledge[1:] },
			func(x *WorldWrite) { x.Command.Subject = "leak" },
			func(x *WorldWrite) { x.Command.Amount = 1; x.Command.Rule = world.AdvanceClock },
		} {
			attempt := w
			tamper(&attempt)
			if _, err := db.ApplyWorld(ctx, attempt); err == nil || strings.Contains(err.Error(), worldKnowledgeSecretA) {
				t.Fatal("forgery accepted or reflected")
			}
			if worldRead(t, db, sid).WorldAnchor != v.WorldAnchor {
				t.Fatal("partial write")
			}
		}
		for i := 0; i < 2; i++ {
			got, err := db.ApplyWorldView(ctx, w)
			if err != nil || len(got.Recent) != 0 || got.Version != 1 {
				t.Fatalf("unsafe or non-idempotent projection: %v", err)
			}
			requireNoWorldSecret(t, got, worldKnowledgeSecretA)
			v = got
		}
		if _, err := db.WorldKnowledge(ctx, v.WorldAnchor, 1, []string{"hero"}); err == nil {
			t.Fatal("future lookup")
		}
		requireWorldKnowledge(t, db, v, 0, []string{"hero"}, "", worldKnowledgeSecretA)
	}
}
