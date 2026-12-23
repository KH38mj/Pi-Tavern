package store

import (
	"sort"
	"strings"
)

// Fixed match reason categories exposed on MemoryItem.MatchReason. They never
// echo the user query so API consumers can render stable hints.
const (
	MemoryMatchPhrase    = "phrase"
	MemoryMatchTerm      = "term"
	MemoryMatchCJKBigram = "cjk_bigram"
	MemoryMatchCategory  = "category"
)

// English function words and single-letter particles carry no retrieval signal.
var memoryEnglishStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "been": true, "but": true, "by": true, "can": true, "could": true,
	"did": true, "do": true, "does": true, "for": true, "from": true, "had": true,
	"has": true, "have": true, "he": true, "her": true, "here": true, "him": true,
	"his": true, "how": true, "i": true, "if": true, "in": true, "into": true,
	"is": true, "it": true, "its": true, "me": true, "my": true, "no": true,
	"not": true, "of": true, "on": true, "or": true, "our": true, "should": true,
	"so": true, "than": true, "that": true, "the": true, "their": true, "them": true,
	"then": true, "there": true, "these": true, "they": true, "this": true, "those": true,
	"to": true, "was": true, "we": true, "were": true, "what": true, "when": true,
	"where": true, "which": true, "who": true, "why": true, "will": true, "with": true,
	"would": true, "you": true, "your": true, "about": true, "after": true, "before": true,
	"over": true, "under": true,
}

// Chinese function characters split query runs so stopword-only queries yield
// no evidence and particles do not glue unrelated bigrams together.
var memoryCJKStopRunes = map[rune]bool{
	'的': true, '了': true, '吗': true, '呢': true, '吧': true, '啊': true, '呀': true,
	'哦': true, '嗯': true, '是': true, '在': true, '有': true, '和': true, '与': true,
	'及': true, '就': true, '都': true, '也': true, '很': true, '不': true, '这': true,
	'那': true, '我': true, '你': true, '他': true, '她': true, '它': true, '们': true,
	'把': true, '被': true, '给': true, '对': true, '从': true, '到': true, '里': true,
	'么': true, '什': true, '怎': true, '哪': true, '谁': true, '着': true, '过': true,
}

type memoryQueryPlan struct {
	normalized string
	hasCJK     bool
	latinTerms []string
	cjkPhrases []string
	cjkBigrams []string
}

func planMemoryQuery(query string) memoryQueryPlan {
	normalized := strings.ToLower(strings.TrimSpace(query))
	plan := memoryQueryPlan{normalized: normalized}
	seenTerms, seenPairs, seenPhrases := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var latin strings.Builder
	var cjk []rune
	flushLatin := func() {
		tok := latin.String()
		latin.Reset()
		if len(tok) < 2 || memoryEnglishStopwords[tok] {
			return
		}
		if seenTerms[tok] {
			return
		}
		seenTerms[tok] = true
		plan.latinTerms = append(plan.latinTerms, tok)
	}
	flushCJK := func() {
		if len(cjk) >= 2 {
			phrase := string(cjk)
			if !seenPhrases[phrase] {
				plan.cjkPhrases = append(plan.cjkPhrases, phrase)
				seenPhrases[phrase] = true
			}
			for i := 0; i+1 < len(cjk); i++ {
				bg := string(cjk[i : i+2])
				if !seenPairs[bg] {
					seenPairs[bg] = true
					plan.cjkBigrams = append(plan.cjkBigrams, bg)
				}
			}
		}
		cjk = cjk[:0]
	}
	for _, r := range normalized {
		switch {
		case r >= 0x4E00 && r <= 0x9FFF:
			plan.hasCJK = true
			flushLatin()
			if memoryCJKStopRunes[r] {
				flushCJK()
			} else {
				cjk = append(cjk, r)
			}
		case isLatinWordRune(r):
			flushCJK()
			latin.WriteRune(r)
		default:
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return plan
}

func isLatinWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
}

func isLatinWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

// containsWholeLatinToken matches ASCII identifiers/words on word boundaries,
// so "cat" does not hit "complicated" and "APPROVED_MEM_OK" stays one token.
func containsWholeLatinToken(content, token string) bool {
	if token == "" {
		return false
	}
	for start := 0; start < len(content); {
		idx := strings.Index(content[start:], token)
		if idx < 0 {
			return false
		}
		abs := start + idx
		end := abs + len(token)
		beforeOK := !isLatinWordByte(token[0]) || abs == 0 || !isLatinWordByte(content[abs-1])
		afterOK := !isLatinWordByte(token[len(token)-1]) || end >= len(content) || !isLatinWordByte(content[end])
		if beforeOK && afterOK {
			return true
		}
		start = abs + 1
	}
	return false
}

// rankMemoryCandidates scores only candidates that already passed visibility,
// candidate, inactive and forget filtering in SQL. Importance/confidence break
// ties among relevant candidates; irrelevant rows never enter the result.
func rankMemoryCandidates(all []MemoryItem, query string, limit int) []MemoryItem {
	plan := planMemoryQuery(query)
	if len(plan.latinTerms) == 0 && len(plan.cjkPhrases) == 0 {
		return []MemoryItem{}
	}
	type scored struct {
		item  MemoryItem
		score int
	}
	ranked := make([]scored, 0)
	for _, m := range all {
		content := strings.ToLower(m.Content)
		category := strings.ToLower(m.Category)
		lexical := 0
		matchedPhrase := false
		matchedTerm := false
		matchedBigram := false
		matchedCategory := false
		if plan.hasCJK && plan.normalized != "" && containsWholeLatinToken(content, plan.normalized) {
			lexical += 12
			matchedPhrase = true
		}
		for _, phrase := range plan.cjkPhrases {
			if strings.Contains(content, phrase) {
				lexical += 6
				matchedPhrase = true
			}
		}
		for _, bg := range plan.cjkBigrams {
			if strings.Contains(content, bg) {
				lexical++
				matchedBigram = true
			}
		}
		for _, tok := range plan.latinTerms {
			if containsWholeLatinToken(content, tok) {
				lexical += 4
				matchedTerm = true
			}
			if containsWholeLatinToken(category, tok) {
				lexical += 2
				matchedCategory = true
			}
		}
		if lexical == 0 {
			continue
		}
		reason := ""
		switch {
		case matchedPhrase:
			reason = MemoryMatchPhrase
		case matchedTerm:
			reason = MemoryMatchTerm
		case matchedBigram:
			reason = MemoryMatchCJKBigram
		case matchedCategory:
			reason = MemoryMatchCategory
		}
		m.MatchReason = reason
		// Scale lexical evidence so importance/confidence only break ties.
		final := lexical * 10
		imp := m.Importance
		if imp <= 0 {
			imp = 50
		}
		final += min(imp, 100) / 25
		if m.Confidence > 0 {
			final += int(min(m.Confidence, 1) * 2)
		}
		ranked = append(ranked, scored{item: m, score: final})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].item.ID > ranked[j].item.ID
		}
		return ranked[i].score > ranked[j].score
	})
	if limit > 0 && len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]MemoryItem, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, r.item)
	}
	return out
}
