package world

import (
	"errors"
	"strings"
)

// FactRevision is one append-only revision of a single structured fact.
// From/To form the story-minute interval [From, To); a nil To stays open.
// RecordedAt is real UTC milliseconds and is never used for ordering.
// Supersedes names the previous revision's Evidence ID on the same fact.
type FactRevision struct {
	ID         string
	Subject    string
	Predicate  string
	Value      string
	Evidence   string
	Supersedes string
	Kind       string
	Revision   int64
	From       int64
	RecordedAt int64
	To         *int64
	Locked     bool
}

const (
	factKindInitial = "initial"
	factKindChange  = "change"
	factKindCorrect = "correct"
	factKindLock    = "lock"
	factKindUnlock  = "unlock"
)

var (
	ErrFactQueryMinute    = errors.New("world: invalid fact query minute")
	ErrFactRevisionOrder  = errors.New("world: fact revisions must be consecutive from 1")
	ErrFactIdentity       = errors.New("world: fact revision identity is invalid")
	ErrFactKind           = errors.New("world: unknown fact revision kind")
	ErrFactInterval       = errors.New("world: invalid fact interval")
	ErrFactRecordedAt     = errors.New("world: invalid fact recorded time")
	ErrFactEvidence       = errors.New("world: fact evidence is missing or duplicated")
	ErrFactSpeechSource   = errors.New("world: speech cannot become a fact")
	ErrFactSupersedes     = errors.New("world: fact supersedes must name the previous revision evidence")
	ErrFactValue          = errors.New("world: invalid fact value")
	ErrFactLocked         = errors.New("world: fact is locked")
	ErrFactLockState      = errors.New("world: invalid fact lock transition")
	ErrFactChangeTime     = errors.New("world: fact change must fall inside the previous interval")
	ErrFactChangeValue    = errors.New("world: fact change must alter the value")
	errFactSegmentMissing = errors.New("world: fact history lacks an initial revision")
)

type factSegment struct {
	from   int64
	to     int64
	hasTo  bool
	value  string
	locked bool
	head   int
}

func factSpeechSource(ref string) bool {
	low := strings.ToLower(strings.TrimSpace(ref))
	if low == "speech" {
		return true
	}
	for _, sep := range []string{":", "/", "#"} {
		if strings.HasPrefix(low, "speech"+sep) {
			return true
		}
	}
	return false
}

func factSameTo(seg factSegment, to *int64) bool {
	if to == nil {
		return !seg.hasTo
	}
	return seg.hasTo && *to == seg.to
}

// FactAt validates the complete single-fact history and returns the revision
// effective at minute. Revisions are processed in Revision order, never by
// RecordedAt. Change splits the current segment and inherits its To; Correct
// replaces the current segment value while preserving its full interval and
// history; Lock and Unlock only toggle the lock flag on the same value and
// interval. A locked fact rejects Change, Correct and Lock until Unlocked.
// Speech references are rejected rather than promoted to facts. Empty history
// yields no value. The result never aliases history and errors never echo input.
func FactAt(history []FactRevision, minute int64) (FactRevision, bool, error) {
	if minute < 0 {
		return FactRevision{}, false, ErrFactQueryMinute
	}
	if len(history) == 0 {
		return FactRevision{}, false, nil
	}
	seenEvidence := make(map[string]struct{}, len(history))
	segments := make([]factSegment, 0, len(history))
	for i := range history {
		r := &history[i]
		if r.Revision != int64(i+1) {
			return FactRevision{}, false, ErrFactRevisionOrder
		}
		if !validKey(r.ID) || !validKey(r.Subject) || !validKey(r.Predicate) {
			return FactRevision{}, false, ErrFactIdentity
		}
		if i > 0 {
			first := &history[0]
			if r.ID != first.ID || r.Subject != first.Subject || r.Predicate != first.Predicate {
				return FactRevision{}, false, ErrFactIdentity
			}
		}
		if !validKey(r.Value) {
			return FactRevision{}, false, ErrFactValue
		}
		if !validKey(r.Evidence) {
			return FactRevision{}, false, ErrFactEvidence
		}
		if factSpeechSource(r.Evidence) {
			return FactRevision{}, false, ErrFactSpeechSource
		}
		if _, dup := seenEvidence[r.Evidence]; dup {
			return FactRevision{}, false, ErrFactEvidence
		}
		seenEvidence[r.Evidence] = struct{}{}
		if i == 0 {
			if r.Supersedes != "" {
				return FactRevision{}, false, ErrFactSupersedes
			}
		} else if r.Supersedes != history[i-1].Evidence {
			return FactRevision{}, false, ErrFactSupersedes
		}
		if r.RecordedAt <= 0 {
			return FactRevision{}, false, ErrFactRecordedAt
		}
		if r.From < 0 || (r.To != nil && *r.To <= r.From) {
			return FactRevision{}, false, ErrFactInterval
		}
		next, err := appendFactRevision(history, segments, i)
		if err != nil {
			return FactRevision{}, false, err
		}
		segments = next
	}
	for _, seg := range segments {
		if minute < seg.from || (seg.hasTo && minute >= seg.to) {
			continue
		}
		out := history[seg.head]
		out.From = seg.from
		out.Value = seg.value
		out.Locked = seg.locked
		if seg.hasTo {
			end := seg.to
			out.To = &end
		} else {
			out.To = nil
		}
		return out, true, nil
	}
	return FactRevision{}, false, nil
}

func appendFactRevision(history []FactRevision, segments []factSegment, i int) ([]factSegment, error) {
	r := &history[i]
	cur := (*factSegment)(nil)
	if len(segments) > 0 {
		cur = &segments[len(segments)-1]
	}
	switch r.Kind {
	case factKindInitial:
		if i != 0 {
			return nil, ErrFactKind
		}
		if r.Locked {
			return nil, ErrFactLockState
		}
		seg := factSegment{from: r.From, value: r.Value, head: i}
		if r.To != nil {
			seg.to, seg.hasTo = *r.To, true
		}
		return append(segments, seg), nil
	case factKindChange:
		if cur == nil {
			return nil, ErrFactKind
		}
		if cur.locked {
			return nil, ErrFactLocked
		}
		if r.Locked {
			return nil, ErrFactLockState
		}
		if r.From <= cur.from || (cur.hasTo && r.From >= cur.to) {
			return nil, ErrFactChangeTime
		}
		if !factSameTo(*cur, r.To) {
			return nil, ErrFactInterval
		}
		if r.Value == cur.value {
			return nil, ErrFactChangeValue
		}
		end, hadTo := cur.to, cur.hasTo
		cur.to, cur.hasTo = r.From, true
		next := factSegment{from: r.From, to: end, hasTo: hadTo, value: r.Value, head: i}
		return append(segments, next), nil
	case factKindCorrect:
		if cur == nil {
			return nil, ErrFactKind
		}
		if cur.locked {
			return nil, ErrFactLocked
		}
		if r.Locked {
			return nil, ErrFactLockState
		}
		if r.From != cur.from || !factSameTo(*cur, r.To) {
			return nil, ErrFactInterval
		}
		cur.value, cur.head = r.Value, i
		return segments, nil
	case factKindLock, factKindUnlock:
		if cur == nil {
			return nil, ErrFactKind
		}
		wantLocked := r.Kind == factKindLock
		if wantLocked && cur.locked {
			return nil, ErrFactLocked
		}
		if r.Locked != wantLocked || cur.locked == wantLocked {
			return nil, ErrFactLockState
		}
		if r.From != cur.from || !factSameTo(*cur, r.To) || r.Value != cur.value {
			return nil, ErrFactLockState
		}
		cur.locked, cur.head = wantLocked, i
		return segments, nil
	default:
		return nil, ErrFactKind
	}
}
