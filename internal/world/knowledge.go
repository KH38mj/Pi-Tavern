package world

import (
	"errors"
	"slices"
)

// KnowledgeRecord is supplied by the host on one verified candidate path, in
// revision order. A source without a payload only constrains its descendants.
// Raw journal data is never an input to a model or script.
type KnowledgeRecord struct {
	Source Source
	Fact   *FactRevision
	Speech *Speech
}

// Knowledge contains no operation IDs, listeners, history, locks or references.
// Reported speech remains separate from objective facts even when they disagree.
type Knowledge struct {
	Facts  []KnownFact
	Speech []HeardLine
}
type KnownFact struct{ Subject, Predicate, Value string }
type HeardLine struct {
	Speaker, Text string
	Minute        int64
}

var ErrKnowledgeRecord = errors.New("world: invalid knowledge binding")

// KnowledgeAt resolves the authoritative history first: a hidden new value
// must not cause an obsolete value to be sent as current truth. Every revision
// inherits the preceding revision's restrictions even for a lock or correction.
func KnowledgeAt(records []KnowledgeRecord, minute int64, present []string) (Knowledge, error) {
	var empty Knowledge
	sources := make([]Source, len(records))
	byID := make(map[string]int, len(records))
	histories := make(map[string][]FactRevision)
	var order, dependencies []string
	var lines []Speech
	for i, r := range records {
		s := r.Source
		if !validKey(s.ID) || r.Fact != nil && r.Speech != nil {
			return empty, ErrKnowledgeRecord
		}
		byID[s.ID] = i
		if f := r.Fact; f != nil {
			if f.Evidence != s.ID {
				return empty, ErrKnowledgeRecord
			}
			if _, ok := histories[f.ID]; !ok {
				order = append(order, f.ID)
			}
			histories[f.ID] = append(histories[f.ID], *f)
			if f.Supersedes != "" && !slices.Contains(s.Parents, f.Supersedes) {
				s.Parents = append(slices.Clone(s.Parents), f.Supersedes)
			}
			dependencies = append(dependencies, s.ID)
			if f.From > minute {
				s.Scope = Audience{}
			}
		}
		if m := r.Speech; m != nil {
			if m.Evidence != s.ID {
				return empty, ErrKnowledgeRecord
			}
			lines = append(lines, *m)
			// Derivatives of a transcript inherit its witness list too.
			witnesses := Audience{Readers: append([]string{m.Speaker}, m.Listeners...)}
			s.Scope = CommonAudience([]Audience{s.Scope, witnesses})
			if m.Minute > minute {
				s.Scope = Audience{}
			}
		}
		sources[i] = s
	}
	scopes, err := SourceScopes(sources)
	if err != nil {
		return empty, err
	}
	// Evidence types come from the verified record, never a caller-chosen ID
	// prefix. Reject even indirect attempts to promote a quote via a summary.
	seen := make(map[string]bool)
	for len(dependencies) > 0 {
		id := dependencies[0]
		dependencies = dependencies[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		i := byID[id]
		if records[i].Speech != nil {
			return empty, ErrFactSpeechSource
		}
		dependencies = append(dependencies, sources[i].Parents...)
	}
	heard, err := HeardSpeech(lines, minute, present)
	if err != nil {
		return empty, err
	}
	var out Knowledge
	for _, id := range order {
		f, ok, err := FactAt(histories[id], minute)
		if err != nil {
			return empty, err
		}
		if ok && scopes[f.Evidence].VisibleTo(present) {
			out.Facts = append(out.Facts, KnownFact{f.Subject, f.Predicate, f.Value})
		}
	}
	for _, m := range heard {
		if scopes[m.Evidence].VisibleTo(present) {
			out.Speech = append(out.Speech, HeardLine{m.Speaker, m.Text, m.Minute})
		}
	}
	return out, nil
}
