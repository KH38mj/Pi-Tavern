package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func TestWorldProposalsLifecycleConflictsAndFork(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sid := "w6-prop-sess"
	if _, err := db.CreateSession(ctx, sid, "card-w6", "W6", "W6", "{}"); err != nil {
		t.Fatal(err)
	}
	turn, err := db.AppendTurn(ctx, sid, "assistant", "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	turnID := turn.ID

	view0, err := db.WorldView(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	pair := world.Audience{Readers: []string{"player", "clerk"}}
	pub := world.Audience{Public: true}

	// 1. Initial private fact (coffee preference) + exclusive predicate conflict check
	if _, err := db.RecordWorldFact(ctx, view0.WorldAnchor, NewWorldOperation(sid), "desktop", FactRecordRequest{
		Kind: "initial", FactID: "fact.coffee", Subject: "player", Predicate: "drink", Value: "black_coffee", Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}
	v1, _ := db.WorldView(ctx, sid)
	// Advance time so preference change creates a second segment
	if _, err := db.ApplyWorld(ctx, WorldWrite{
		Base: v1.WorldAnchor, Actor: "desktop",
		Command: world.Command{
			OperationID: NewWorldOperation(sid), TriggerID: "t1", TurnID: turnID, CandidateID: v1.CandidateID,
			Rule: world.AdvanceClock, Amount: 60,
		},
	}); err != nil {
		t.Fatal(err)
	}
	v2, _ := db.WorldView(ctx, sid)
	if _, err := db.RecordWorldFact(ctx, v2.WorldAnchor, NewWorldOperation(sid), "desktop", FactRecordRequest{
		Kind: "change", FactID: "fact.coffee", Value: "milk_tea", BaseRevision: 1, Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Speech does not create fact
	v3, _ := db.WorldView(ctx, sid)
	if _, err := db.RecordWorldSpeech(ctx, v3.WorldAnchor, NewWorldOperation(sid), "desktop", SpeechRecordRequest{
		Speaker: "minister", Text: "SECRET-LIE-8812", Listeners: []string{"clerk"}, Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Competing exclusive fact on same subject+predicate ("drink") with overlapping interval
	v4, _ := db.WorldView(ctx, sid)
	if _, err := db.RecordWorldFact(ctx, v4.WorldAnchor, NewWorldOperation(sid), "desktop", FactRecordRequest{
		Kind: "initial", FactID: "fact.coffee.alt", Subject: "player", Predicate: "drink", Value: "espresso", Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}

	// Conflict visible to authorized pair, completely hidden (0 count, no IDs) to messenger and unknown []
	v5, _ := db.WorldView(ctx, sid)
	dPair, err := db.WorldKnowledgeDetail(ctx, v5.WorldAnchor, v5.Minute, []string{"drink"}, []string{"player", "clerk"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dPair.Conflicts) != 1 {
		t.Fatalf("expected 1 visible conflict for pair, got %d", len(dPair.Conflicts))
	}
	dMsg, err := db.WorldKnowledgeDetail(ctx, v5.WorldAnchor, v5.Minute, []string{"drink"}, []string{"messenger"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dMsg.Conflicts) != 0 || len(dMsg.Facts) != 0 || len(dMsg.Speech) != 0 {
		t.Fatalf("messenger saw private data: %+v", dMsg)
	}
	dAnon, err := db.WorldKnowledgeDetail(ctx, v5.WorldAnchor, v5.Minute, []string{"drink"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dAnon.Conflicts) != 0 || len(dAnon.Facts) != 0 {
		t.Fatalf("unknown audience saw private data: %+v", dAnon)
	}

	// 4. Two competing proposals on same baseRevision=2: accept one -> competitor auto-expires
	if _, err := db.ProposeFactChange(ctx, v5.WorldAnchor, NewWorldOperation(sid), "desktop", FactProposalRequest{
		ProposalID: "prop.1", TargetFactID: "fact.coffee", BaseRevision: 2, Value: "oolong_tea", Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}
	v6, _ := db.WorldView(ctx, sid)
	if _, err := db.ProposeFactChange(ctx, v6.WorldAnchor, NewWorldOperation(sid), "desktop", FactProposalRequest{
		ProposalID: "prop.2", TargetFactID: "fact.coffee", BaseRevision: 2, Value: "green_tea", Scope: pair,
	}); err != nil {
		t.Fatal(err)
	}
	v7, _ := db.WorldView(ctx, sid)
	// Non-desktop actor rejected
	if _, err := db.DecideFactProposal(ctx, v7.WorldAnchor, NewWorldOperation(sid), "script", "prop.1", "fact.coffee", 2, "accepted"); err == nil {
		t.Fatal("expected non-desktop decide rejection")
	}
	// Accept prop.1
	decOp := NewWorldOperation(sid)
	if _, err := db.DecideFactProposal(ctx, v7.WorldAnchor, decOp, "desktop", "prop.1", "fact.coffee", 2, "accepted"); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay with same opID succeeds without mutating version
	v8, _ := db.WorldView(ctx, sid)
	if _, err := db.DecideFactProposal(ctx, v7.WorldAnchor, decOp, "desktop", "prop.1", "fact.coffee", 2, "accepted"); err != nil {
		t.Fatalf("expected idempotent replay, got %v", err)
	}
	v8b, _ := db.WorldView(ctx, sid)
	if v8b.Version != v8.Version {
		t.Fatalf("replay changed version: %d -> %d", v8.Version, v8b.Version)
	}
	// Check prop.1 accepted, prop.2 expired, fact updated to oolong_tea rev 3
	dAfter, err := db.WorldKnowledgeDetail(ctx, v8.WorldAnchor, v8.Minute, nil, []string{"player", "clerk"})
	if err != nil {
		t.Fatal(err)
	}
	statusByID := map[string]string{}
	for _, p := range dAfter.Proposals {
		statusByID[p.ProposalID] = p.Status
	}
	if statusByID["prop.1"] != "accepted" || statusByID["prop.2"] != "expired" {
		t.Fatalf("unexpected proposal statuses: %+v", statusByID)
	}
	// Accepting expired prop.2 fails
	if _, err := db.DecideFactProposal(ctx, v8.WorldAnchor, NewWorldOperation(sid), "desktop", "prop.2", "fact.coffee", 2, "accepted"); !errors.Is(err, world.ErrProposalTerminal) {
		t.Fatalf("expected ErrProposalTerminal, got %v", err)
	}

	// 5. Lock prevents revision & proposal acceptance; unlock allows revision
	if _, err := db.SetWorldFactLock(ctx, v8.WorldAnchor, NewWorldOperation(sid), "desktop", "fact.coffee", 3, true, pair); err != nil {
		t.Fatal(err)
	}
	v9, _ := db.WorldView(ctx, sid)
	if _, err := db.RecordWorldFact(ctx, v9.WorldAnchor, NewWorldOperation(sid), "desktop", FactRecordRequest{
		Kind: "correct", FactID: "fact.coffee", Value: "blocked_val", BaseRevision: 4, Scope: pair,
	}); err == nil {
		t.Fatal("expected locked fact correction rejection")
	}
	if _, err := db.SetWorldFactLock(ctx, v9.WorldAnchor, NewWorldOperation(sid), "desktop", "fact.coffee", 4, false, pair); err != nil {
		t.Fatal(err)
	}
	v10, _ := db.WorldView(ctx, sid)
	if _, err := db.RecordWorldFact(ctx, v10.WorldAnchor, NewWorldOperation(sid), "desktop", FactRecordRequest{
		Kind: "correct", FactID: "fact.coffee", Value: "matcha", BaseRevision: 5, Scope: pub,
	}); err != nil {
		t.Fatal(err)
	}

	// Public WorldView JSON never leaks private strings
	v11, _ := db.WorldView(ctx, sid)
	rawView, _ := json.Marshal(v11)
	for _, secret := range []string{"black_coffee", "milk_tea", "oolong_tea", "matcha", "SECRET-LIE-8812", "prop.1"} {
		if strings.Contains(string(rawView), secret) {
			t.Fatalf("public WorldView leaked %q", secret)
		}
	}

	// 6. Fork remaps fact & proposal IDs cleanly and preserves knowledge
	forked, err := db.ForkSession(ctx, "w6-prop-fork", sid, turnID)
	if err != nil {
		t.Fatal(err)
	}
	fv, err := db.WorldView(ctx, forked.ID)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := db.WorldKnowledgeDetail(ctx, fv.WorldAnchor, fv.Minute, nil, []string{"player", "clerk"})
	if err != nil {
		t.Fatal(err)
	}
	foundMatcha := false
	for _, f := range fd.Facts {
		if f.Value == "matcha" {
			foundMatcha = true
			if f.FactID == "fact.coffee" {
				t.Fatal("forked fact ID must be remapped, not reused")
			}
		}
	}
	if !foundMatcha {
		t.Fatalf("forked knowledge missing remapped fact: %+v", fd.Facts)
	}
}
