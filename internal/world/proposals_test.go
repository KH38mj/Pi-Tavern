package world

import (
	"errors"
	"strings"
	"testing"
)

func proposalFixture() (FactRevision, map[string]Audience, Audience) {
	pub := Audience{Public: true}
	staff := Audience{Readers: []string{"clerk", "player"}}
	fact := FactRevision{ID: "fact-coffee", Value: "dislikes", Revision: 3}
	evidence := map[string]Audience{"turn:4": staff, "notice": pub}
	return fact, evidence, pub
}

func resolveProposal(t *testing.T, in []Proposal, fact FactRevision, ev map[string]Audience, scope Audience, id, decision string) []Proposal {
	t.Helper()
	got, err := ResolveProposals(in, fact, ev, scope, id, decision)
	if err != nil {
		t.Fatalf("ResolveProposals error: %v", err)
	}
	return got
}

func TestResolveProposalsExpiresIneligibleProposed(t *testing.T) {
	fact, ev, public := proposalFixture()
	base := Proposal{ID: "p1", Target: "fact-coffee", Value: "likes", Evidence: "turn:4",
		Status: "proposed", BaseRevision: 3, Scope: Audience{Readers: []string{"clerk"}}}
	check := func(name string, factScope Audience, mutateFact func(*FactRevision), mutateEv func(map[string]Audience), mutateP func(*Proposal), want string) {
		t.Helper()
		in := []Proposal{base}
		f := fact
		m := map[string]Audience{}
		for k, v := range ev {
			m[k] = v
		}
		if mutateFact != nil {
			mutateFact(&f)
		}
		if mutateEv != nil {
			mutateEv(m)
		}
		if mutateP != nil {
			mutateP(&in[0])
		}
		got := resolveProposal(t, in, f, m, factScope, "", "")
		if len(got) != 1 || got[0].Status != want {
			t.Fatalf("%s: want %s got %+v", name, want, got)
		}
		if in[0].Status != "proposed" {
			t.Fatalf("%s: input mutated", name)
		}
	}
	check("narrow scope", public, nil, nil, nil, "proposed")
	check("locked", public, func(f *FactRevision) { f.Locked = true }, nil, nil, "expired")
	check("revision mismatch", public, nil, nil, func(p *Proposal) { p.BaseRevision = 2 }, "expired")
	check("same value", public, nil, nil, func(p *Proposal) { p.Value = "dislikes" }, "expired")
	check("missing evidence", public, nil, func(m map[string]Audience) { delete(m, "turn:4") }, nil, "expired")
	check("invalid evidence scope", public, nil, func(m map[string]Audience) { m["turn:4"] = Audience{} }, nil, "expired")
	check("public over private source", public, nil, nil, func(p *Proposal) { p.Scope = Audience{Public: true} }, "expired")
	check("unknown reader", public, nil, nil, func(p *Proposal) { p.Scope = Audience{Readers: []string{"clerk", "guest"}} }, "expired")
	check("invalid proposal scope", public, nil, nil, func(p *Proposal) { p.Scope = Audience{} }, "expired")
	check("invalid fact scope", Audience{}, nil, nil, nil, "expired")
	check("public evidence", public, nil, nil, func(p *Proposal) { p.Evidence = "notice"; p.Scope = Audience{Public: true} }, "proposed")
	check("narrow of public source", public, nil, nil, func(p *Proposal) { p.Evidence = "notice" }, "proposed")

	got := resolveProposal(t, []Proposal{base}, fact, ev, public, "", "")
	got[0].Scope.Readers[0] = "mallory"
	if base.Scope.Readers[0] != "clerk" || got[0].ID != base.ID {
		t.Fatal("output aliases input")
	}
}

func TestResolveProposalsDecisionLifecycle(t *testing.T) {
	fact, ev, public := proposalFixture()
	staff := Audience{Readers: []string{"clerk", "player"}}
	mk := func(id, value, evidence string, scope Audience) Proposal {
		return Proposal{ID: id, Target: "fact-coffee", Value: value, Evidence: evidence,
			Status: "proposed", BaseRevision: 3, Scope: scope}
	}
	in := []Proposal{mk("p1", "likes", "turn:4", staff), mk("p2", "hates", "turn:4", staff), mk("p3", "tolerates", "notice", public)}
	refreshed := resolveProposal(t, in, fact, ev, public, "", "")
	for i, p := range refreshed {
		if p.Status != "proposed" {
			t.Fatalf("refresh changed item %d: %+v", i, p)
		}
	}
	rejected := resolveProposal(t, in, fact, ev, public, "p2", "rejected")
	if rejected[1].Status != "rejected" || rejected[0].Status != "proposed" || rejected[2].Status != "proposed" {
		t.Fatalf("reject touched other proposals: %+v", rejected)
	}
	for _, dec := range []string{"accepted", "rejected", "expired"} {
		if got, err := ResolveProposals(rejected, fact, ev, public, "p2", dec); err == nil || got != nil {
			t.Fatalf("terminal rejection changed by %q: %+v err=%v", dec, got, err)
		}
	}
	accepted := resolveProposal(t, in, fact, ev, public, "p1", "accepted")
	if accepted[0].Status != "accepted" || accepted[1].Status != "expired" || accepted[2].Status != "expired" {
		t.Fatalf("accept did not expire competitors: %+v", accepted)
	}
	if got, err := ResolveProposals(accepted, fact, ev, public, "p1", "accepted"); err == nil || got != nil {
		t.Fatal("duplicate accept allowed")
	}
	two := []Proposal{accepted[0], accepted[1]}
	two[1].Status = "accepted"
	if got, err := ResolveProposals(two, fact, ev, public, "", ""); err == nil || got != nil {
		t.Fatal("two accepted proposals allowed")
	}
	stale := []Proposal{mk("old", "likes", "turn:4", staff)}
	stale[0].BaseRevision = 2
	if got, err := ResolveProposals(stale, fact, ev, public, "old", "accepted"); err == nil || got != nil {
		t.Fatal("accept of expired proposal allowed")
	}
	locked := fact
	locked.Locked = true
	if got, err := ResolveProposals(in, locked, ev, public, "p1", "accepted"); err == nil || got != nil {
		t.Fatal("accept on locked fact allowed")
	}
	next := fact
	next.Revision = 4
	next.Value = accepted[0].Value
	newer := []Proposal{accepted[0], mk("p4", "hates", "turn:4", staff), mk("p5", "tolerates", "notice", public)}
	newer[1].BaseRevision = 4
	newer[2].BaseRevision = 4
	later := resolveProposal(t, newer, next, ev, public, "p4", "accepted")
	if later[0].Status != "accepted" || later[1].Status != "accepted" || later[2].Status != "expired" {
		t.Fatal("past approval blocked a new revision or permitted a rival")
	}
	if _, err := ResolveProposals(later, next, ev, public, "", ""); err != nil {
		t.Fatal(err)
	}
	terminal := []Proposal{
		{ID: "a", Target: "fact-coffee", Value: "old", Evidence: "gone", Status: "accepted", BaseRevision: 1},
		{ID: "r", Target: "fact-coffee", Value: "old", Evidence: "gone", Status: "rejected", BaseRevision: 1},
		{ID: "e", Target: "fact-coffee", Value: "old", Evidence: "gone", Status: "expired", BaseRevision: 1},
	}
	kept := resolveProposal(t, terminal, locked, nil, Audience{}, "", "")
	for i, want := range []string{"accepted", "rejected", "expired"} {
		if kept[i].Status != want {
			t.Fatalf("terminal status %d changed: %+v", i, kept)
		}
	}
}

func TestResolveProposalsValidationAndSanitizedErrors(t *testing.T) {
	fact, ev, public := proposalFixture()
	valid := Proposal{ID: "p1", Target: "fact-coffee", Value: "SECRET_VALUE", Evidence: "turn:4",
		Status: "proposed", BaseRevision: 3, Scope: Audience{Readers: []string{"clerk"}}}
	with := func(edit func(*Proposal)) []Proposal {
		out := []Proposal{valid}
		edit(&out[0])
		return out
	}
	cases := []struct {
		name    string
		in      []Proposal
		fact    FactRevision
		id, dec string
		wantErr error
	}{
		{"bad id", with(func(p *Proposal) { p.ID = "bad\x00id" }), fact, "", "", ErrProposalShape},
		{"bad value", with(func(p *Proposal) { p.Value = "" }), fact, "", "", ErrProposalShape},
		{"bad evidence", with(func(p *Proposal) { p.Evidence = " turn:4" }), fact, "", "", ErrProposalShape},
		{"bad target", with(func(p *Proposal) { p.Target = "" }), fact, "", "", ErrProposalShape},
		{"zero base", with(func(p *Proposal) { p.BaseRevision = 0 }), fact, "", "", ErrProposalShape},
		{"unknown status", with(func(p *Proposal) { p.Status = "pending" }), fact, "", "", ErrProposalStatus},
		{"status alias", with(func(p *Proposal) { p.Status = "Accepted" }), fact, "", "", ErrProposalStatus},
		{"target mismatch", with(func(p *Proposal) { p.Target = "other-fact" }), fact, "", "", ErrProposalFact},
		{"duplicate ids", []Proposal{valid, valid}, fact, "", "", ErrProposalDuplicate},
		{"bad current", []Proposal{valid}, FactRevision{ID: "", Value: "dislikes", Revision: 3}, "", "", ErrProposalShape},
		{"zero current revision", []Proposal{valid}, FactRevision{ID: "fact-coffee", Value: "dislikes"}, "", "", ErrProposalShape},
		{"decision alias", []Proposal{valid}, fact, "p1", "Accept", ErrProposalDecision},
		{"expire decision unsupported", []Proposal{valid}, fact, "p1", "expired", ErrProposalDecision},
		{"decision id with refresh", []Proposal{valid}, fact, "p1", "", ErrProposalDecision},
		{"missing decision id", []Proposal{valid}, fact, "", "accepted", ErrProposalDecision},
		{"unknown decision id", []Proposal{valid}, fact, "missing", "rejected", ErrProposalDecision},
	}
	for _, tc := range cases {
		got, err := ResolveProposals(tc.in, tc.fact, ev, public, tc.id, tc.dec)
		if err == nil || got != nil || !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: want %v, got %+v err=%v", tc.name, tc.wantErr, got, err)
		}
		for _, secret := range []string{"SECRET_VALUE", "fact-coffee", "clerk", "turn:4", "bad"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: error leaked input: %v", tc.name, err)
			}
		}
	}
}
