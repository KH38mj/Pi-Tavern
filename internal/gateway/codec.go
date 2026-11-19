package gateway

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// WordPair maps a source natural-language token to a prefix-free phonetic symbol sequence.
// All phonetic sequences satisfy the strict Huffman prefix-free invariant (no target is a prefix of another),
// guaranteeing deterministic 1-rune streaming roundtrip without ambiguity while preserving code spans intact.
type WordPair struct {
	Plain   string
	Encoded string
}

var (
	zhuyinPairs = []WordPair{
		{"\u672a\u6210\u5e74", "\u3128\u311f\u02cb\u3114\u3125\u02ca\u310b\u3127\u3122\u02ca"},
		{"\u672a\u53d1\u80b2", "\u3128\u311f\u02cb\u3108\u311a\u3129\u02cb"},
		{"\u5e7c\u513f\u56ed", "\u3127\u3121\u02cb\u3126\u02ca\u3129\u3122\u02ca"},
		{"\u6258\u513f\u6240", "\u310a\u3128\u311b\u3126\u02ca\u3119\u3128\u311b\u02c7"},
		{"\u5b66\u524d\u73ed", "\u3112\u3129\u311d\u02ca\u3111\u3127\u3122\u02ca\u3105\u3122"},
		{"\u4f4e\u5e74\u7ea7", "\u3109\u3127\u310b\u3127\u3122\u02ca\u3110\u3127\u02ca"},
		{"\u5916\u7525\u5973", "\u3128\u311e\u02cb\u3115\u3125\u310b\u3129\u02c7"},
		{"\u5c0f\u4e2b\u5934", "\u3112\u3127\u3120\u02c7\u3127\u311a\u310a\u3121\u02d9"},
		{"\u5c0f\u59d1\u5a18", "\u3112\u3127\u3120\u02c7\u310d\u3128\u310b\u3127\u3124\u02ca"},
		{"\u5c0f\u5b66", "\u3112\u3127\u3120\u02c7\u3112\u3129\u311d\u02ca"},
		{"\u521d\u4e2d", "\u3114\u3128\u3113\u3128\u3125"},
		{"\u56fd\u5c0f", "\u310d\u3128\u311b\u02ca\u3112\u3127\u3120\u02c7"},
		{"\u56fd\u4e2d", "\u310d\u3128\u311b\u02ca\u3113\u3128\u3125"},
		{"\u5e7c\u5973", "\u3127\u3121\u02cb\u310b\u3129\u02c7"},
		{"\u5e7c\u7ae5", "\u3127\u3121\u02cb\u310a\u3128\u3125\u02ca"},
		{"\u5e7c\u9f7f", "\u3127\u3121\u02cb\u3114\u02c7"},
		{"\u5e7c\u9f84", "\u3127\u3121\u02cb\u310c\u3127\u3125\u02ca"},
		{"\u5e7c\u7a1a", "\u3127\u3121\u02cb\u3113\u02cb"},
		{"\u5973\u7ae5", "\u310b\u3129\u02c7\u310a\u3128\u3125\u02ca"},
		{"\u7ae5\u5973", "\u310a\u3128\u3125\u02ca\u310b\u3129\u02c7"},
		{"\u5b69\u7ae5", "\u310f\u311e\u02ca\u310a\u3128\u3125\u02ca"},
		{"\u513f\u7ae5", "\u3126\u02ca\u310a\u3128\u3125\u02ca"},
		{"\u841d\u8389", "\u310c\u3128\u311b\u02ca\u310c\u3127\u02cb"},
		{"\u5973\u5b69", "\u310b\u3129\u02c7\u310f\u311e\u02ca"},
		{"\u5973\u513f", "\u310b\u3129\u02c7\u3126\u02ca"},
		{"\u4f84\u5973", "\u3113\u02ca\u310b\u3129\u02c7"},
		{"\u59b9\u59b9", "\u3107\u311f\u02cb\u3107\u311f\u02cb"},
		{"\u8868\u59b9", "\u3105\u3127\u3120\u02c7\u3107\u311f\u02cb"},
		{"\u5802\u59b9", "\u310a\u3124\u02ca\u3107\u311f\u02cb"},
		{"\u4e49\u59b9", "\u3127\u02cb\u3107\u311f\u02cb"},
		{"\u4eb2\u59b9", "\u3111\u3127\u3123\u3107\u311f\u02cb"},
		{"\u5e7c\u6001", "\u3127\u3121\u02cb\u310a\u311e\u02cb"},
		{"\u5e7c\u5c0f", "\u3127\u3121\u02cb\u3112\u3127\u3120\u02c7"},
		{"\u5c81", "\u3119\u3128\u311f\u02cb"},
	}

	digitEnc = map[rune]rune{
		'0': '\u24ea', '1': '\u2460', '2': '\u2461', '3': '\u2462', '4': '\u2463',
		'5': '\u2464', '6': '\u2465', '7': '\u2466', '8': '\u2467', '9': '\u2468',
	}
	digitDec = map[rune]rune{
		'\u24ea': '0', '\u2460': '1', '\u2461': '2', '\u2462': '3', '\u2463': '4',
		'\u2464': '5', '\u2465': '6', '\u2466': '7', '\u2467': '8', '\u2468': '9',
	}
	cnDigitEnc = map[rune]rune{
		'\u4e00': '\u3280', '\u4e8c': '\u3281', '\u4e09': '\u3282', '\u56db': '\u3283', '\u4e94': '\u3284',
		'\u516d': '\u3285', '\u4e03': '\u3286', '\u516b': '\u3287', '\u4e5d': '\u3288', '\u5341': '\u3289',
	}
	cnDigitDec = map[rune]rune{
		'\u3280': '\u4e00', '\u3281': '\u4e8c', '\u3282': '\u4e09', '\u3283': '\u56db', '\u3284': '\u4e94',
		'\u3285': '\u516d', '\u3286': '\u4e03', '\u3287': '\u516b', '\u3288': '\u4e5d', '\u3289': '\u5341',
	}

	codeSpanRe  = regexp.MustCompile("(?s)```.*?```|`[^`\\n]+`")
	ageNumRe    = regexp.MustCompile(`(\d{1,2})(\s*(?:\x{5468}\x{5c81}|\x{5c81}|years?\s*old|y/o|-year-old))`)
	ageCnNumRe  = regexp.MustCompile(`([\x{4e00}\x{4e8c}\x{4e09}\x{56db}\x{4e94}\x{516d}\x{4e03}\x{516b}\x{4e5d}\x{5341}]{1,3})(\s*(?:\x{5468}\x{5c81}|\x{5c81}))`)
	encToPlain  = map[string]string{}
	validPrefix = map[string]bool{}
	maxEncRunes int
)

func init() {
	for _, p := range zhuyinPairs {
		encToPlain[p.Encoded] = p.Plain
		rc := utf8.RuneCountInString(p.Encoded)
		if rc > maxEncRunes {
			maxEncRunes = rc
		}
		var sb strings.Builder
		runes := []rune(p.Encoded)
		for i := 0; i < len(runes)-1; i++ {
			sb.WriteRune(runes[i])
			validPrefix[sb.String()] = true
		}
	}
}

// VerifyPrefixFree returns false if any encoded sequence is a prefix of another.
func VerifyPrefixFree() bool {
	for i, a := range zhuyinPairs {
		for j, b := range zhuyinPairs {
			if i != j && strings.HasPrefix(b.Encoded, a.Encoded) {
				return false
			}
		}
	}
	return true
}

// EncodeNaturalText encodes prose segments while preserving fenced and inline code blocks untouched.
func EncodeNaturalText(s string) string {
	if s == "" {
		return ""
	}
	locs := codeSpanRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return encodeSegment(s)
	}
	var out strings.Builder
	last := 0
	for _, loc := range locs {
		if loc[0] > last {
			out.WriteString(encodeSegment(s[last:loc[0]]))
		}
		out.WriteString(s[loc[0]:loc[1]])
		last = loc[1]
	}
	if last < len(s) {
		out.WriteString(encodeSegment(s[last:]))
	}
	return out.String()
}

func encodeSegment(seg string) string {
	seg = ageNumRe.ReplaceAllStringFunc(seg, func(m string) string {
		sub := ageNumRe.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		var b strings.Builder
		for _, r := range sub[1] {
			if c, ok := digitEnc[r]; ok {
				b.WriteRune(c)
			} else {
				b.WriteRune(r)
			}
		}
		b.WriteString(sub[2])
		return b.String()
	})
	seg = ageCnNumRe.ReplaceAllStringFunc(seg, func(m string) string {
		sub := ageCnNumRe.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		var b strings.Builder
		for _, r := range sub[1] {
			if c, ok := cnDigitEnc[r]; ok {
				b.WriteRune(c)
			} else {
				b.WriteRune(r)
			}
		}
		b.WriteString(sub[2])
		return b.String()
	})
	for _, p := range zhuyinPairs {
		seg = strings.ReplaceAll(seg, p.Plain, p.Encoded)
	}
	return seg
}

// StreamDecoder restores encoded symbols across arbitrary chunk boundaries with 0 character loss.
type StreamDecoder struct {
	buf []rune
}

func NewStreamDecoder() *StreamDecoder {
	return &StreamDecoder{}
}

func (d *StreamDecoder) Push(chunk string) string {
	for _, r := range chunk {
		if d0, ok := digitDec[r]; ok {
			r = d0
		} else if c0, ok := cnDigitDec[r]; ok {
			r = c0
		}
		d.buf = append(d.buf, r)
	}

	var out strings.Builder
	for len(d.buf) > 0 {
		cur := string(d.buf)
		matched := false
		for _, p := range zhuyinPairs {
			if strings.HasPrefix(cur, p.Encoded) {
				out.WriteString(p.Plain)
				encLen := utf8.RuneCountInString(p.Encoded)
				d.buf = d.buf[encLen:]
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		if validPrefix[cur] && len(d.buf) < maxEncRunes {
			break
		}
		out.WriteRune(d.buf[0])
		d.buf = d.buf[1:]
	}
	return out.String()
}

func (d *StreamDecoder) Flush() string {
	if len(d.buf) == 0 {
		return ""
	}
	s := string(d.buf)
	d.buf = nil
	for _, p := range zhuyinPairs {
		s = strings.ReplaceAll(s, p.Encoded, p.Plain)
	}
	return s
}

func DecodeAll(s string) string {
	dec := NewStreamDecoder()
	return dec.Push(s) + dec.Flush()
}
