package world

import (
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	maxSpeechTextBytes = 4096
	maxSpeechListeners = maxAudienceReaders - 1
)

// Speech is one declared utterance at a story minute. Speaker plus Listeners
// form the complete set of characters allowed to know the exact text.
type Speech struct {
	ID        string
	Speaker   string
	Text      string
	Evidence  string
	Minute    int64
	Listeners []string
}

var (
	ErrSpeechNegativeMinute    = errors.New("world: speech minute must be non-negative")
	ErrSpeechInvalidField      = errors.New("world: speech record has a malformed field")
	ErrDuplicateSpeechID       = errors.New("world: duplicate speech id")
	ErrDuplicateSpeechEvidence = errors.New("world: duplicate speech evidence")
	ErrSpeechDuplicateListener = errors.New("world: duplicate speech listener")
	ErrSpeechListenerIsSpeaker = errors.New("world: speech listener repeats speaker")
	ErrSpeechTooManyListeners  = errors.New("world: speech listener limit exceeded")
	ErrSpeechInvalidAudience   = errors.New("world: speech audience is invalid")
)

// HeardSpeech returns, in input order, every speech at or before minute whose
// entire present set is contained in the speech's speaker-plus-listeners
// audience. Unknown or empty presence never reveals a speech. Speech records
// are witness-only: this function never derives facts or preferences from
// their text or from objective facts. All records are validated even when
// they fall after minute: negative minutes, blank or malformed fields, text
// that is invalid UTF-8, blank, or over 4096 bytes, duplicate IDs or evidence,
// duplicate listeners, listeners repeating the speaker, and more than 63
// listeners are rejected. Returned speech values and listener slices are
// independent copies; errors are fixed categories and never echo input.
func HeardSpeech(records []Speech, minute int64, present []string) ([]Speech, error) {
	if minute < 0 {
		return nil, ErrSpeechNegativeMinute
	}
	seenID := make(map[string]struct{}, len(records))
	seenEvidence := make(map[string]struct{}, len(records))
	out := make([]Speech, 0)
	for i := range records {
		rec := &records[i]
		if rec.Minute < 0 {
			return nil, ErrSpeechNegativeMinute
		}
		if !validAudienceID(rec.ID) {
			return nil, ErrSpeechInvalidField
		}
		if _, dup := seenID[rec.ID]; dup {
			return nil, ErrDuplicateSpeechID
		}
		seenID[rec.ID] = struct{}{}
		if !validAudienceID(rec.Evidence) {
			return nil, ErrSpeechInvalidField
		}
		if _, dup := seenEvidence[rec.Evidence]; dup {
			return nil, ErrDuplicateSpeechEvidence
		}
		seenEvidence[rec.Evidence] = struct{}{}
		if !validAudienceID(rec.Speaker) {
			return nil, ErrSpeechInvalidField
		}
		if len(rec.Text) == 0 || len(rec.Text) > maxSpeechTextBytes ||
			!utf8.ValidString(rec.Text) || strings.TrimSpace(rec.Text) == "" {
			return nil, ErrSpeechInvalidField
		}
		if len(rec.Listeners) > maxSpeechListeners {
			return nil, ErrSpeechTooManyListeners
		}
		readers := make([]string, 0, len(rec.Listeners)+1)
		readers = append(readers, rec.Speaker)
		seenListener := make(map[string]struct{}, len(rec.Listeners))
		for _, listener := range rec.Listeners {
			if listener == rec.Speaker {
				return nil, ErrSpeechListenerIsSpeaker
			}
			if !validAudienceID(listener) {
				return nil, ErrSpeechInvalidField
			}
			if _, dup := seenListener[listener]; dup {
				return nil, ErrSpeechDuplicateListener
			}
			seenListener[listener] = struct{}{}
			readers = append(readers, listener)
		}
		audience := Audience{Readers: readers}
		if !audience.Valid() {
			return nil, ErrSpeechInvalidAudience
		}
		if rec.Minute > minute || !audience.VisibleTo(present) {
			continue
		}
		copied := *rec
		copied.Listeners = make([]string, len(rec.Listeners))
		copy(copied.Listeners, rec.Listeners)
		out = append(out, copied)
	}
	return out, nil
}
