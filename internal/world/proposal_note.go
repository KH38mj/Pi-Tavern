package world

import (
	"encoding/json"
	"errors"
	"slices"
	"sort"
)

// RecordProposal and DecideProposal are trusted-host world rules for structured
// fact proposals. Their payloads live only in the private journal and never
// surface in public WorldView projections.
const (
	RecordProposal = "knowledge.proposed"
	DecideProposal = "knowledge.decided"
)

var ErrInvalidProposalNote = errors.New("world: invalid proposal record")

// ProposalNote encodes a structured fact proposal on the journal. Evidence is
// derived from the enclosing event ID (or references an ancestor non-speech
// source event), so forks remap every reference safely.
type ProposalNote struct {
	ProposalID   string
	TargetFactID string
	BaseRevision int64
	Value        string
	Scope        Audience
}

// DecisionNote encodes a host decision (accepted | rejected) on a proposal.
type DecisionNote struct {
	ProposalID   string
	TargetFactID string
	BaseRevision int64
	Decision     string
}

// VisibleFact is one authoritative fact currently visible to a given audience,
// including revision and lock state for desktop inspection.
type VisibleFact struct {
	FactID    string
	Subject   string
	Predicate string
	Value     string
	Locked    bool
	Revision  int64
}

// VisibleProposal is one proposal currently visible to a given audience.
type VisibleProposal struct {
	ProposalID   string
	TargetFactID string
	Value        string
	BaseRevision int64
	Status       string
	Evidence     string
}

// KnowledgeDetail extends Knowledge with desktop-inspectable revision metadata,
// filtered conflicts, and filtered proposals — never leaking hidden counts or IDs.
type KnowledgeDetail struct {
	Facts     []VisibleFact
	Speech    []HeardLine
	Conflicts []FactConflict
	Proposals []VisibleProposal
}

func EncodeProposalNote(p ProposalNote) (string, error) {
	if !validKey(p.ProposalID) || !validKey(p.TargetFactID) || !validKey(p.Value) || p.BaseRevision < 1 || !p.Scope.Valid() {
		return "", ErrInvalidProposalNote
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", ErrInvalidProposalNote
	}
	return string(b), nil
}

func decodeProposalNote(c Command) (ProposalNote, error) {
	var p ProposalNote
	if c.Subject != "" || c.Amount != 0 || c.Target != "" || len(c.Knowledge) > 32*1024 || json.Unmarshal([]byte(c.Knowledge), &p) != nil {
		return ProposalNote{}, ErrInvalidProposalNote
	}
	raw, err := EncodeProposalNote(p)
	if err != nil || raw != c.Knowledge {
		return ProposalNote{}, ErrInvalidProposalNote
	}
	return p, nil
}

func EncodeDecisionNote(d DecisionNote) (string, error) {
	if !validKey(d.ProposalID) || !validKey(d.TargetFactID) || d.BaseRevision < 1 || (d.Decision != proposalAccepted && d.Decision != proposalRejected) {
		return "", ErrInvalidProposalNote
	}
	b, err := json.Marshal(d)
	if err != nil {
		return "", ErrInvalidProposalNote
	}
	return string(b), nil
}

func decodeDecisionNote(c Command) (DecisionNote, error) {
	var d DecisionNote
	if c.Subject != "" || c.Amount != 0 || c.Target != "" || len(c.Knowledge) > 16*1024 || json.Unmarshal([]byte(c.Knowledge), &d) != nil {
		return DecisionNote{}, ErrInvalidProposalNote
	}
	raw, err := EncodeDecisionNote(d)
	if err != nil || raw != c.Knowledge {
		return DecisionNote{}, ErrInvalidProposalNote
	}
	return d, nil
}

func isPrivateRule(rule string) bool {
	return rule == RecordNote || rule == RecordProposal || rule == DecideProposal
}

func (l *noteLog) recordScope(id string) (Audience, bool) {
	if s, ok := l.scopes[id]; ok {
		return s, true
	}
	return Audience{}, false
}

func (l *noteLog) appendProposal(e *Event) error {
	p, err := decodeProposalNote(e.Command)
	if err != nil {
		return err
	}
	cur, ok := l.latest[p.TargetFactID]
	if !ok || cur.Revision == 0 {
		return ErrProposalFact
	}
	if _, dup := l.proposalByID[p.ProposalID]; dup {
		return ErrProposalDuplicate
	}
	factScope, ok := l.recordScope(cur.Evidence)
	if !ok {
		return ErrProposalShape
	}
	prop := Proposal{
		ID:           p.ProposalID,
		Target:       p.TargetFactID,
		Value:        p.Value,
		Evidence:     e.ID,
		Status:       proposalProposed,
		BaseRevision: p.BaseRevision,
		Scope:        p.Scope,
	}
	if l.scopes == nil {
		l.scopes = make(map[string]Audience)
	}
	effScope := CommonAudience([]Audience{factScope, p.Scope})
	l.scopes[e.ID] = effScope
	// Validate against ResolveProposals with current group.
	group := append(slices.Clone(l.proposalsByFact[p.TargetFactID]), prop)
	updated, err := ResolveProposals(group, cur, l.scopes, factScope, "", "")
	if err != nil {
		delete(l.scopes, e.ID)
		return err
	}
	e.Causes = []string{cur.Evidence}
	if l.proposalsByFact == nil {
		l.proposalsByFact = make(map[string][]Proposal)
	}
	if l.proposalByID == nil {
		l.proposalByID = make(map[string]string)
	}
	l.proposalsByFact[p.TargetFactID] = updated
	l.proposalByID[p.ProposalID] = p.TargetFactID
	l.records = append(l.records, KnowledgeRecord{Source: Source{ID: e.ID, Scope: effScope, Parents: []string{cur.Evidence}}})
	return nil
}

func (l *noteLog) appendDecision(e *Event) error {
	d, err := decodeDecisionNote(e.Command)
	if err != nil {
		return err
	}
	cur, ok := l.latest[d.TargetFactID]
	if !ok || cur.Revision == 0 {
		return ErrProposalFact
	}
	if target, ok := l.proposalByID[d.ProposalID]; !ok || target != d.TargetFactID {
		return ErrProposalDecision
	}
	factScope, ok := l.recordScope(cur.Evidence)
	if !ok {
		return ErrProposalShape
	}
	group := l.proposalsByFact[d.TargetFactID]
	var chosen Proposal
	found := false
	for _, item := range group {
		if item.ID == d.ProposalID {
			chosen = item
			found = true
			break
		}
	}
	if !found || chosen.BaseRevision != d.BaseRevision {
		return ErrProposalDecision
	}
	updated, err := ResolveProposals(group, cur, l.scopes, factScope, d.ProposalID, d.Decision)
	if err != nil {
		return err
	}
	causes := []string{cur.Evidence}
	if chosen.Evidence != "" && chosen.Evidence != cur.Evidence {
		causes = append(causes, chosen.Evidence)
	}
	e.Causes = causes
	l.proposalsByFact[d.TargetFactID] = updated
	if d.Decision == proposalAccepted {
		// Atomically apply the accepted proposal as the next fact revision.
		nextScope := CommonAudience([]Audience{factScope, chosen.Scope})
		f := FactRevision{
			ID:         cur.ID,
			Subject:    cur.Subject,
			Predicate:  cur.Predicate,
			Value:      chosen.Value,
			Kind:       factKindCorrect,
			Revision:   cur.Revision + 1,
			From:       cur.From,
			RecordedAt: e.RecordedAt,
			Evidence:   e.ID,
			Supersedes: cur.Evidence,
		}
		prev := factSegment{from: cur.From, value: cur.Value, locked: cur.Locked}
		if _, err := appendFactRevision([]FactRevision{cur, f}, []factSegment{prev}, 1); err != nil {
			return err
		}
		l.latest[cur.ID] = f
		if l.scopes == nil {
			l.scopes = make(map[string]Audience)
		}
		l.scopes[e.ID] = nextScope
		l.records = append(l.records, KnowledgeRecord{
			Source: Source{ID: e.ID, Scope: nextScope, Parents: []string{cur.Evidence, chosen.Evidence}},
			Fact:   &f,
		})
	} else {
		l.records = append(l.records, KnowledgeRecord{
			Source: Source{ID: e.ID, Scope: chosen.Scope, Parents: []string{chosen.Evidence}},
		})
	}
	return nil
}

// ReplayKnowledgeDetail returns facts (with revision & lock metadata), speech,
// exclusive-predicate conflicts, and refreshed proposals filtered strictly to
// what every member in present is allowed to see.
func ReplayKnowledgeDetail(session, head string, events []Event, minute int64, exclusive, present []string) (KnowledgeDetail, error) {
	var empty KnowledgeDetail
	s, err := restore(session, head, events)
	if err != nil {
		return empty, err
	}
	if minute < 0 || minute > s.Minute {
		return empty, ErrFactQueryMinute
	}
	records := s.notes.records
	sources := make([]Source, len(records))
	byID := make(map[string]int, len(records))
	histories := make(map[string][]FactRevision)
	var order []string
	var lines []Speech
	for i, r := range records {
		src := r.Source
		byID[src.ID] = i
		if f := r.Fact; f != nil {
			if _, ok := histories[f.ID]; !ok {
				order = append(order, f.ID)
			}
			histories[f.ID] = append(histories[f.ID], *f)
			if f.Supersedes != "" && !slices.Contains(src.Parents, f.Supersedes) {
				src.Parents = append(slices.Clone(src.Parents), f.Supersedes)
			}
			if f.From > minute {
				src.Scope = Audience{}
			}
		}
		if m := r.Speech; m != nil {
			lines = append(lines, *m)
			witnesses := Audience{Readers: append([]string{m.Speaker}, m.Listeners...)}
			src.Scope = CommonAudience([]Audience{src.Scope, witnesses})
			if m.Minute > minute {
				src.Scope = Audience{}
			}
		}
		sources[i] = src
	}
	scopes, err := SourceScopes(sources)
	if err != nil {
		return empty, err
	}
	heard, err := HeardSpeech(lines, minute, present)
	if err != nil {
		return empty, err
	}
	var out KnowledgeDetail
	allHistories := make([][]FactRevision, 0, len(order))
	for _, id := range order {
		h := histories[id]
		allHistories = append(allHistories, h)
		f, ok, err := FactAt(h, minute)
		if err != nil {
			return empty, err
		}
		if ok && scopes[f.Evidence].VisibleTo(present) {
			out.Facts = append(out.Facts, VisibleFact{
				FactID:    f.ID,
				Subject:   f.Subject,
				Predicate: f.Predicate,
				Value:     f.Value,
				Locked:    f.Locked,
				Revision:  f.Revision,
			})
		}
	}
	for _, m := range heard {
		if scopes[m.Evidence].VisibleTo(present) {
			out.Speech = append(out.Speech, HeardLine{m.Speaker, m.Text, m.Minute})
		}
	}
	if len(exclusive) > 0 && len(allHistories) > 0 {
		conflicts, err := FactConflicts(allHistories, exclusive)
		if err != nil {
			return empty, err
		}
		for _, c := range conflicts {
			// A conflict is visible only when every present member can see both
			// sides (intersection of both evidence scopes).
			combined := CommonAudience([]Audience{scopes[c.Left], scopes[c.Right]})
			if combined.VisibleTo(present) {
				out.Conflicts = append(out.Conflicts, c)
			}
		}
	}
	// Refresh proposals against latest fact state and filter by visibility.
	factIDs := make([]string, 0, len(s.notes.proposalsByFact))
	for fid := range s.notes.proposalsByFact {
		factIDs = append(factIDs, fid)
	}
	sort.Strings(factIDs)
	for _, fid := range factIDs {
		cur, ok := s.notes.latest[fid]
		if !ok {
			continue
		}
		factScope := scopes[cur.Evidence]
		refreshed, err := ResolveProposals(s.notes.proposalsByFact[fid], cur, scopes, factScope, "", "")
		if err != nil {
			return empty, err
		}
		for _, p := range refreshed {
			eff := CommonAudience([]Audience{factScope, scopes[p.Evidence], p.Scope})
			if eff.VisibleTo(present) {
				out.Proposals = append(out.Proposals, VisibleProposal{
					ProposalID:   p.ID,
					TargetFactID: p.Target,
					Value:        p.Value,
					BaseRevision: p.BaseRevision,
					Status:       p.Status,
					Evidence:     p.Evidence,
				})
			}
		}
	}
	return out, nil
}
