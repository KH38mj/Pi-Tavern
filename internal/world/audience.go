package world

import (
	"sort"
	"unicode"
	"unicode/utf8"
)

const (
	maxAudienceReaders = 64
	maxAudienceIDBytes = 128
)

// Audience is the trusted visibility scope of world state.
// The zero value means there is no trusted source and is invalid.
// A public audience is visible to everyone and must have no Readers.
// A private audience lists 1..64 unique, well-formed reader IDs.
type Audience struct {
	Public  bool
	Readers []string
}

// Valid reports whether a is a well-formed audience. Reader IDs are compared
// exactly as supplied: no trimming, case folding, or Unicode normalization is
// applied. IDs must be non-empty valid UTF-8 of at most 128 bytes, contain no
// control characters, and have no leading or trailing whitespace.
func (a Audience) Valid() bool {
	if a.Public {
		return len(a.Readers) == 0
	}
	if len(a.Readers) == 0 || len(a.Readers) > maxAudienceReaders {
		return false
	}
	seen := make(map[string]struct{}, len(a.Readers))
	for _, id := range a.Readers {
		if !validAudienceID(id) {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

func validAudienceID(id string) bool {
	if id == "" || len(id) > maxAudienceIDBytes || !utf8.ValidString(id) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(id)
	last, _ := utf8.DecodeLastRuneInString(id)
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// VisibleTo reports whether this audience may be disclosed to present.
// Invalid audiences are never visible. A public audience is visible to all,
// including unknown presence. A private audience requires at least one
// present reader, and every present ID must be valid and authorized; unknown
// or malformed presence is hidden.
func (a Audience) VisibleTo(present []string) bool {
	if !a.Valid() {
		return false
	}
	if a.Public {
		return true
	}
	if len(present) == 0 {
		return false
	}
	allowed := make(map[string]struct{}, len(a.Readers))
	for _, id := range a.Readers {
		allowed[id] = struct{}{}
	}
	for _, id := range present {
		if !validAudienceID(id) {
			return false
		}
		if _, ok := allowed[id]; !ok {
			return false
		}
	}
	return true
}

// CommonAudience returns the audience shared by every source. Public survives
// only when all sources are public; otherwise the result is the sorted
// intersection of the private reader sets. No sources, any invalid source, or
// an empty intersection yields the zero audience. The result never aliases
// source reader slices, and reader IDs are never normalized.
func CommonAudience(sources []Audience) Audience {
	if len(sources) == 0 {
		return Audience{}
	}
	allPublic := true
	for _, s := range sources {
		if !s.Valid() {
			return Audience{}
		}
		if !s.Public {
			allPublic = false
		}
	}
	if allPublic {
		return Audience{Public: true}
	}
	var readers map[string]struct{}
	for _, s := range sources {
		if s.Public {
			continue
		}
		if readers == nil {
			readers = make(map[string]struct{}, len(s.Readers))
			for _, id := range s.Readers {
				readers[id] = struct{}{}
			}
			continue
		}
		next := make(map[string]struct{}, len(readers))
		for _, id := range s.Readers {
			if _, ok := readers[id]; ok {
				next[id] = struct{}{}
			}
		}
		readers = next
		if len(readers) == 0 {
			return Audience{}
		}
	}
	out := make([]string, 0, len(readers))
	for id := range readers {
		out = append(out, id)
	}
	sort.Strings(out)
	return Audience{Readers: out}
}
