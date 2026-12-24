package agent

import (
	"sort"
	"strings"
	"unicode"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

const (
	digestPrefixMinSources = 2
	digestPrefixMaxSources = 8
	digestPrefixMaxKeyLen  = 128
	digestPrefixTitle      = "二级提要"
)

// projectDigestPrefix replaces exact, non-overlapping ranges of 2..8 contiguous
// tier-1 chapters with one virtual tier-2 chapter, only when every source field
// and scope matches and the wrapped chapter block strictly shortens. Invalid,
// stale, out-of-range or overlapping digests fall back to the original chapters.
// Input slices are copied, never mutated; covered floors stay identical so the
// caller's cold cut index is unchanged.
func projectDigestPrefix(chapters []store.SessionChapter, digests []store.ChapterDigest, sid, view, policy string, hasMVU bool) []store.SessionChapter {
	out := append([]store.SessionChapter(nil), chapters...)
	if len(out) == 0 || len(digests) == 0 || !digestPrefixKeyValid(sid) || !digestPrefixKeyValid(view) ||
		!digestPrefixKeyValid(policy) || store.IsEphemeralSession(sid) {
		return out
	}
	cands := append([]store.ChapterDigest(nil), digests...)
	sort.SliceStable(cands, func(i, j int) bool {
		si, sj := cands[i].Sources, cands[j].Sources
		if len(si) == 0 || len(sj) == 0 {
			return len(si) == 0 && len(sj) > 0
		}
		if si[0].StartFloor != sj[0].StartFloor {
			return si[0].StartFloor < sj[0].StartFloor
		}
		if si[0].ChapterIndex != sj[0].ChapterIndex {
			return si[0].ChapterIndex < sj[0].ChapterIndex
		}
		return si[0].ID < sj[0].ID
	})
	type floorRange struct{ start, end int }
	var covered []floorRange
	currentFmt := FormatFrozenChaptersPrefix(out, hasMVU)
	for _, d := range cands {
		if d.SessionID != sid || d.View != view || d.Policy != policy {
			continue
		}
		if !digestPrefixSummaryValid(d.Summary) || len(d.Sources) < digestPrefixMinSources || len(d.Sources) > digestPrefixMaxSources {
			continue
		}
		if !digestPrefixSourcesValid(d.Sources, sid) {
			continue
		}
		start, ok := locateDigestSources(out, d.Sources)
		if !ok {
			continue
		}
		n := len(d.Sources)
		first, last := d.Sources[0], d.Sources[n-1]
		overlap := false
		for _, r := range covered {
			if r.start <= last.EndFloor && first.StartFloor <= r.end {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}
		virtual := store.SessionChapter{
			SessionID: sid, ChapterIndex: first.ChapterIndex,
			StartTurnID: first.StartTurnID, EndTurnID: last.EndTurnID,
			StartFloor: first.StartFloor, EndFloor: last.EndFloor,
			Title: digestPrefixTitle, Summary: d.Summary, Pinned: true,
		}
		cand := make([]store.SessionChapter, 0, len(out)-n+1)
		cand = append(cand, out[:start]...)
		cand = append(cand, virtual)
		cand = append(cand, out[start+n:]...)
		fmtLen := len(FormatFrozenChaptersPrefix(cand, hasMVU))
		if fmtLen >= len(currentFmt) {
			continue
		}
		out = cand
		currentFmt = FormatFrozenChaptersPrefix(out, hasMVU)
		covered = append(covered, floorRange{first.StartFloor, last.EndFloor})
	}
	return out
}

func digestPrefixKeyValid(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || len(s) > digestPrefixMaxKeyLen {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func digestPrefixSummaryValid(summary string) bool {
	return strings.TrimSpace(summary) != "" && len(summary) <= store.MaxDigestSummaryBytes &&
		!strings.ContainsRune(summary, 0)
}

func digestPrefixSourcesValid(sources []store.SessionChapter, sid string) bool {
	seen := make(map[int64]bool, len(sources))
	prevEnd := 0
	for i, c := range sources {
		if c.ID <= 0 || seen[c.ID] || c.SessionID != sid || !c.Pinned ||
			strings.TrimSpace(c.Summary) == "" || c.StartFloor < 1 || c.EndFloor < c.StartFloor ||
			c.StartTurnID <= 0 || c.EndTurnID < c.StartTurnID {
			return false
		}
		if i > 0 && c.StartFloor != prevEnd+1 {
			return false
		}
		seen[c.ID] = true
		prevEnd = c.EndFloor
	}
	return true
}

// locateDigestSources returns the unique position where the exact source
// snapshots appear consecutively in chapters.
func locateDigestSources(chapters, sources []store.SessionChapter) (int, bool) {
	n := len(sources)
	if n == 0 || len(chapters) < n {
		return 0, false
	}
	found := -1
	for i := 0; i+n <= len(chapters); i++ {
		match := true
		for j := range sources {
			if chapters[i+j] != sources[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if found >= 0 {
			return 0, false
		}
		found = i
	}
	return found, found >= 0
}
