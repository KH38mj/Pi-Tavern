package world

import (
	"encoding/json"
	"errors"
)

// RecordNote is an internal, trusted-host action. It is not one of the
// public world-panel rules. Its body belongs only to the private journal.
const RecordNote = "knowledge.recorded"

var ErrInvalidNote = errors.New("world: invalid knowledge record")

// A note names no event, candidate or clock. Replay derives those from the
// enclosing event, so forks cannot accidentally retain foreign evidence IDs.
type Note struct {
	Kind, FactID, Subject, Predicate, Value string
	BaseRevision                            int64
	Scope                                   Audience
	Speaker, Text                           string
	Listeners                               []string
}

func EncodeNote(n Note) (string, error) {
	if !n.Scope.Valid() {
		return "", ErrInvalidNote
	}
	if n.Kind == "speech" {
		if n.FactID != "" || n.Subject != "" || n.Predicate != "" || n.Value != "" || n.BaseRevision != 0 {
			return "", ErrInvalidNote
		}
		if _, err := HeardSpeech([]Speech{n.line("validation", 0)}, 0, nil); err != nil {
			return "", err
		}
	} else {
		if !validKey(n.FactID) || n.Speaker != "" || n.Text != "" || n.Listeners != nil {
			return "", ErrInvalidNote
		}
		switch n.Kind {
		case factKindInitial:
			if n.BaseRevision != 0 || !validKey(n.Subject) || !validKey(n.Predicate) || !validKey(n.Value) {
				return "", ErrInvalidNote
			}
		case factKindLock, factKindUnlock, factKindCorrect, factKindChange:
			if n.BaseRevision < 1 || n.Subject != "" || n.Predicate != "" {
				return "", ErrInvalidNote
			}
			if n.Kind == factKindLock || n.Kind == factKindUnlock {
				if n.Value != "" {
					return "", ErrInvalidNote
				}
			} else if !validKey(n.Value) {
				return "", ErrInvalidNote
			}
		default:
			return "", ErrInvalidNote
		}
	}
	b, err := json.Marshal(n)
	if err != nil {
		return "", ErrInvalidNote
	}
	return string(b), nil
}

func (n Note) line(id string, minute int64) Speech {
	return Speech{ID: id, Evidence: id, Minute: minute, Speaker: n.Speaker, Text: n.Text, Listeners: n.Listeners}
}

// This state is private to one replay. No notes are part of Projection.
type noteLog struct {
	records         []KnowledgeRecord
	latest          map[string]FactRevision
	scopes          map[string]Audience
	proposalsByFact map[string][]Proposal
	proposalByID    map[string]string
}

func decodeNote(c Command) (Note, error) {
	var n Note
	if c.Subject != "" || c.Amount != 0 || c.Target != "" || len(c.Knowledge) > 128*1024 || json.Unmarshal([]byte(c.Knowledge), &n) != nil {
		return Note{}, ErrInvalidNote
	}
	// Require the one canonical encoding, including key order and unique fields.
	raw, err := EncodeNote(n)
	if err != nil || raw != c.Knowledge {
		return Note{}, ErrInvalidNote
	}
	return n, nil
}

func (l *noteLog) append(e *Event) error {
	n, err := decodeNote(e.Command)
	if err != nil {
		return err
	}
	r := KnowledgeRecord{Source: Source{ID: e.ID, Scope: n.Scope}}
	if n.Kind == "speech" {
		m := n.line(e.ID, e.Minute)
		if !validAudienceID(e.ID) {
			return ErrInvalidNote
		}
		r.Speech = &m
	} else {
		old := l.latest[n.FactID]
		if old.Revision != n.BaseRevision || factSpeechSource(e.ID) {
			return ErrInvalidNote
		}
		f := FactRevision{ID: n.FactID, Subject: n.Subject, Predicate: n.Predicate, Value: n.Value, Kind: n.Kind, Revision: n.BaseRevision + 1, From: e.Minute, RecordedAt: e.RecordedAt, Evidence: e.ID}
		if old.Revision != 0 {
			f.Subject, f.Predicate, f.Supersedes = old.Subject, old.Predicate, old.Evidence
			if n.Kind != factKindChange {
				f.From = old.From
			}
			if n.Kind == factKindLock || n.Kind == factKindUnlock {
				f.Value = old.Value
				f.Locked = n.Kind == factKindLock
			}
			e.Causes = []string{old.Evidence}
			// Only the last open segment can be revised. Validate it with the same
			// transition rules as historical queries, without replaying every prefix.
			prev := factSegment{from: old.From, value: old.Value, locked: old.Locked}
			if _, err := appendFactRevision([]FactRevision{old, f}, []factSegment{prev}, 1); err != nil {
				return err
			}
		}
		if l.latest == nil {
			l.latest = make(map[string]FactRevision)
		}
		if l.scopes == nil {
			l.scopes = make(map[string]Audience)
		}
		effScope := n.Scope
		if old.Revision != 0 {
			if prevScope, ok := l.scopes[old.Evidence]; ok {
				effScope = CommonAudience([]Audience{prevScope, n.Scope})
			}
		}
		l.scopes[e.ID] = effScope
		l.latest[n.FactID] = f
		r.Fact = &f
	}
	l.records = append(l.records, r)
	return nil
}

// ReplayKnowledge validates the selected path before any audience filtering.
// The trusted caller provides the present set, never a model or card script.
func ReplayKnowledge(session, head string, events []Event, minute int64, present []string) (Knowledge, error) {
	s, err := restore(session, head, events)
	if err != nil {
		return Knowledge{}, err
	}
	if minute < 0 || minute > s.Minute {
		return Knowledge{}, ErrFactQueryMinute
	}
	return KnowledgeAt(s.notes.records, minute, present)
}
