package worldinfo

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

const (
	maxGoRegexCacheEntries = 4096
)

type cachedGoRegex struct {
	re *regexp.Regexp // nil when Go regexp.Compile failed
}

var (
	goRegexCacheMu sync.RWMutex
	goRegexCache   = make(map[string]cachedGoRegex, 128)

	jsRegexProgramOnce sync.Once
	jsRegexProgram     *goja.Program
	jsRegexProgramErr  error
	jsRegexVMPool      sync.Pool
)

const jsRegexHelperSrc = `
(function() {
	const MAX_CACHE = 256;
	const cache = new Map();
	return function(text, pattern, flags) {
		const k = flags.length + ':' + flags + ':' + pattern;
		let re = cache.get(k);
		if (re === undefined) {
			try {
				re = new RegExp(pattern, flags);
			} catch (e) {
				re = null;
			}
			if (cache.size >= MAX_CACHE) {
				const oldest = cache.keys().next().value;
				cache.delete(oldest);
			}
			cache.set(k, re);
		}
		if (re === null) {
			return false;
		}
		re.lastIndex = 0;
		return re.test(text);
	};
})()
`

type jsRegexRunner struct {
	vm   *goja.Runtime
	test goja.Callable
}

func acquireJSRegexRunner() (*jsRegexRunner, error) {
	jsRegexProgramOnce.Do(func() {
		jsRegexProgram, jsRegexProgramErr = goja.Compile("wi_js_regex.js", jsRegexHelperSrc, false)
	})
	if jsRegexProgramErr != nil {
		return nil, jsRegexProgramErr
	}
	if pooled := jsRegexVMPool.Get(); pooled != nil {
		runner := pooled.(*jsRegexRunner)
		runner.vm.ClearInterrupt()
		return runner, nil
	}
	vm := goja.New()
	val, err := vm.RunProgram(jsRegexProgram)
	if err != nil {
		return nil, err
	}
	fn, ok := goja.AssertFunction(val)
	if !ok {
		return nil, errors.New("js regex helper did not return a function")
	}
	return &jsRegexRunner{vm: vm, test: fn}, nil
}

// MatchSingleKey reports whether text matches one world info key. Keys of the
// form /pattern/flags use regular expressions and ignore sensitive and whole;
// plain keys use substring matching unless whole-word boundaries are required.
func MatchSingleKey(text, key string, sensitive, whole bool) bool {
	if strings.HasPrefix(key, "/") && strings.Index(key[1:], "/") >= 0 {
		return matchSingleKeyRegex(text, key)
	}
	return matchSingleKeyPlain(text, key, sensitive, whole)
}

// matchSingleKeyCached matches one key against a cached haystack, passing raw
// text to regex and case-sensitive plain keys and lazily lowercased text to
// case-insensitive plain keys.
func matchSingleKeyCached(hs *cachedHaystack, key string, sensitive, whole bool) bool {
	if strings.HasPrefix(key, "/") && strings.Index(key[1:], "/") >= 0 {
		return matchSingleKeyRegex(hs.raw, key)
	}
	if !sensitive {
		return matchSingleKeyPlainPrepared(hs.lowered(), strings.ToLower(key), whole)
	}
	return matchSingleKeyPlainPrepared(hs.raw, key, whole)
}

// matchSingleKeyPlain performs ordinary substring or whole-word matching.
func matchSingleKeyPlain(text, key string, sensitive, whole bool) bool {
	if !sensitive {
		text = strings.ToLower(text)
		key = strings.ToLower(key)
	}
	return matchSingleKeyPlainPrepared(text, key, whole)
}

func matchSingleKeyPlainPrepared(text, key string, whole bool) bool {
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

func compileGoRegexCached(expr string) *regexp.Regexp {
	goRegexCacheMu.RLock()
	entry, ok := goRegexCache[expr]
	goRegexCacheMu.RUnlock()
	if ok {
		return entry.re
	}

	re, err := regexp.Compile(expr)
	if err != nil {
		re = nil
	}

	goRegexCacheMu.Lock()
	if len(goRegexCache) >= maxGoRegexCacheEntries {
		clear(goRegexCache)
	}
	goRegexCache[expr] = cachedGoRegex{re: re}
	goRegexCacheMu.Unlock()
	return re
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
	if re := compileGoRegexCached(expr); re != nil {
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
	runner, err := acquireJSRegexRunner()
	if err != nil || runner == nil {
		return false
	}
	var interrupted atomic.Bool
	timer := time.AfterFunc(250*time.Millisecond, func() {
		interrupted.Store(true)
		runner.vm.Interrupt("keyword deadline")
	})
	result, err := runner.test(goja.Undefined(), runner.vm.ToValue(text), runner.vm.ToValue(pattern), runner.vm.ToValue(flags))
	stopped := timer.Stop()
	if stopped && !interrupted.Load() {
		runner.vm.ClearInterrupt()
		jsRegexVMPool.Put(runner)
	}
	if err != nil || result == nil {
		return false
	}
	return result.ToBoolean()
}
