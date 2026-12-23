package worldinfo

import (
	"regexp"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// MatchSingleKey reports whether text matches one world info key. Keys of the
// form /pattern/flags use regular expressions and ignore sensitive and whole;
// plain keys use substring matching unless whole-word boundaries are required.
func MatchSingleKey(text, key string, sensitive, whole bool) bool {
	if strings.HasPrefix(key, "/") && strings.Index(key[1:], "/") >= 0 {
		return matchSingleKeyRegex(text, key)
	}
	return matchSingleKeyPlain(text, key, sensitive, whole)
}

// matchSingleKeyPlain performs ordinary substring or whole-word matching.
func matchSingleKeyPlain(text, key string, sensitive, whole bool) bool {
	if !sensitive {
		text = strings.ToLower(text)
		key = strings.ToLower(key)
	}
	if !whole || !singleKeyWholeBoundary(key) {
		return strings.Contains(text, key)
	}
	for start := 0; start <= len(text); {
		index := strings.Index(text[start:], key)
		if index < 0 {
			return false
		}
		pos := start + index
		end := pos + len(key)
		if (pos == 0 || !isSingleKeyWordByte(text[pos-1])) &&
			(end == len(text) || !isSingleKeyWordByte(text[end])) {
			return true
		}
		// Advance one byte so overlapping occurrences are also examined.
		start = pos + 1
	}
	return false
}

// singleKeyWholeBoundary reports whether key is a single field bounded by
// ASCII word bytes on both ends, which enables whole-word boundary checks.
func singleKeyWholeBoundary(key string) bool {
	if len(key) == 0 || len(strings.Fields(key)) != 1 {
		return false
	}
	return isSingleKeyWordByte(key[0]) && isSingleKeyWordByte(key[len(key)-1])
}

// isSingleKeyWordByte reports whether b is an ASCII letter, digit or underscore.
func isSingleKeyWordByte(b byte) bool {
	return b == '_' ||
		(b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z')
}

// matchSingleKeyRegex handles /pattern/flags keys, preferring Go regexp and
// falling back to JavaScript RegExp via goja when Go cannot compile it.
func matchSingleKeyRegex(text, key string) bool {
	last := strings.LastIndex(key, "/")
	pattern := key[1:last]
	flags := key[last+1:]

	expr := pattern
	if goFlags := singleKeyGoFlags(flags); goFlags != "" {
		// A wrapping group would consume the closing delimiter inside an open \Q quote.
		expr = "(?" + goFlags + ")" + pattern
	}
	if re, err := regexp.Compile(expr); err == nil {
		return re.MatchString(text)
	}
	return matchSingleKeyJSRegExp(text, pattern, flags)
}

// singleKeyGoFlags keeps each of i, m, s at most once and drops other flags.
func singleKeyGoFlags(flags string) string {
	var enabled strings.Builder
	for _, flag := range "ims" {
		if strings.ContainsRune(flags, flag) {
			enabled.WriteRune(flag)
		}
	}
	return enabled.String()
}

// An interrupt is best effort: it does not bound native regex engine work.
func matchSingleKeyJSRegExp(text, pattern, flags string) bool {
	vm := goja.New()
	timer := time.AfterFunc(250*time.Millisecond, func() { vm.Interrupt("keyword deadline") })
	defer timer.Stop()
	// The script source is constant; user data only arrives as call arguments.
	value, err := vm.RunString(`(function (text, pattern, flags) { return new RegExp(pattern, flags).test(text); })`)
	if err != nil {
		return false
	}
	call, ok := goja.AssertFunction(value)
	if !ok {
		return false
	}
	result, err := call(goja.Undefined(), vm.ToValue(text), vm.ToValue(pattern), vm.ToValue(flags))
	if err != nil || result == nil {
		return false
	}
	return result.ToBoolean()
}
