package world

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"sort"
	"unicode"
	"unicode/utf8"
)

// ViewPolicyVersion identifies the rule set that derives view identities.
// A ViewID is a cache and expiry key, never an authorization credential.
const ViewPolicyVersion = "world-v1"

var (
	errViewSession   = errors.New("world: invalid view session")
	errViewHead      = errors.New("world: empty view head")
	errViewCandidate = errors.New("world: invalid view candidate")
	errViewEpoch     = errors.New("world: view epoch must be positive")
	errViewRevision  = errors.New("world: view revision must be non-negative")
	errViewPresent   = errors.New("world: invalid view present set")
)

// ViewID derives the opaque cache and expiry key for one world view.
// Session accepts non-empty valid UTF-8 without control characters, including
// CJK and slashes. Head must be non-empty and candidate must satisfy validKey.
// Epoch must be positive and revision non-negative. A nil or empty present
// slice means unknown presence and hashes identically; otherwise present is
// validated like a private Audience, sorted on a copy, and never mutated.
// Errors and the returned policy:sha256 value never echo input values.
func ViewID(session, head, candidate string, epoch, revision int64, present []string) (string, error) {
	if !validViewSession(session) {
		return "", errViewSession
	}
	if head == "" {
		return "", errViewHead
	}
	if !validKey(candidate) {
		return "", errViewCandidate
	}
	if epoch <= 0 {
		return "", errViewEpoch
	}
	if revision < 0 {
		return "", errViewRevision
	}
	var readers []string
	if len(present) > 0 {
		if !(Audience{Readers: present}).Valid() {
			return "", errViewPresent
		}
		readers = append([]string(nil), present...)
		sort.Strings(readers)
	}
	h := sha256.New()
	writeViewString(h, ViewPolicyVersion)
	writeViewString(h, session)
	writeViewString(h, head)
	writeViewString(h, candidate)
	writeViewInt(h, epoch)
	writeViewInt(h, revision)
	if len(present) == 0 {
		h.Write([]byte{0})
	} else {
		h.Write([]byte{1})
		writeViewInt(h, int64(len(readers)))
		for _, id := range readers {
			writeViewString(h, id)
		}
	}
	return ViewPolicyVersion + ":" + hex.EncodeToString(h.Sum(nil)), nil
}

func validViewSession(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func writeViewString(h hash.Hash, s string) {
	writeViewInt(h, int64(len(s)))
	h.Write([]byte(s))
}

func writeViewInt(h hash.Hash, v int64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(v))
	h.Write(buf[:])
}
