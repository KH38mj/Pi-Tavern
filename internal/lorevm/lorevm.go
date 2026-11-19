package lorevm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"gopkg.in/yaml.v3"
)

// EvalContext provides variables and chat metadata to worldbook EJS templates.
type EvalContext struct {
	Vars            map[string]any
	LastUserMessage string
	UserName        string
	CharName        string
}

const jsPrelude = `
const _ = (function() {
  function toPath(p) {
    if (Array.isArray(p)) return p.map(String);
    return String(p ?? '').replace(/\[(\d+)\]/g, '.$1').split('.').filter(Boolean);
  }
  function isObj(v) { return v !== null && typeof v === 'object' && !Array.isArray(v); }
  function cloneDeep(v) {
    if (v === null || typeof v !== 'object') return v;
    try { return JSON.parse(JSON.stringify(v)); } catch (e) { return v; }
  }
  function get(obj, path, defVal) {
    if (obj == null) return defVal;
    const parts = toPath(path);
    let cur = obj;
    for (let i = 0; i < parts.length; i++) {
      if (cur == null || typeof cur !== 'object') return defVal;
      cur = cur[parts[i]];
    }
    return cur === undefined ? defVal : cur;
  }
  function set(obj, path, val) {
    if (!obj || typeof obj !== 'object') return obj;
    const parts = toPath(path);
    if (!parts.length) return obj;
    let cur = obj;
    for (let i = 0; i < parts.length - 1; i++) {
      const k = parts[i];
      if (cur[k] == null || typeof cur[k] !== 'object') {
        cur[k] = /^\d+$/.test(parts[i+1]) ? [] : {};
      }
      cur = cur[k];
    }
    cur[parts[parts.length - 1]] = val;
    return obj;
  }
  function unset(obj, path) {
    if (!obj || typeof obj !== 'object') return false;
    const parts = toPath(path);
    if (!parts.length) return false;
    let cur = obj;
    for (let i = 0; i < parts.length - 1; i++) {
      if (cur == null || typeof cur !== 'object') return false;
      cur = cur[parts[i]];
    }
    if (cur && typeof cur === 'object') {
      const last = parts[parts.length - 1];
      if (Array.isArray(cur) && /^\d+$/.test(last)) cur.splice(Number(last), 1);
      else delete cur[last];
      return true;
    }
    return false;
  }
  function has(obj, path) { return get(obj, path, '__UNDEF__') !== '__UNDEF__'; }
  function merge(dst, ...srcs) {
    if (!isObj(dst)) return dst;
    for (const src of srcs) {
      if (!isObj(src)) continue;
      for (const k of Object.keys(src)) {
        if (isObj(src[k]) && isObj(dst[k])) merge(dst[k], src[k]);
        else dst[k] = cloneDeep(src[k]);
      }
    }
    return dst;
  }
  function assign(dst, ...srcs) { return Object.assign(dst || {}, ...srcs); }
  function isEmpty(v) {
    if (v == null) return true;
    if (Array.isArray(v) || typeof v === 'string') return v.length === 0;
    if (typeof v === 'object') return Object.keys(v).length === 0;
    return false;
  }
  function pick(obj, keys) {
    const out = {};
    if (!obj) return out;
    for (const k of (Array.isArray(keys) ? keys : [keys])) {
      if (k in obj) out[k] = obj[k];
    }
    return out;
  }
  function omit(obj, keys) {
    const out = cloneDeep(obj || {});
    for (const k of (Array.isArray(keys) ? keys : [keys])) delete out[k];
    return out;
  }
  function add(obj, path, delta) {
    const cur = Number(get(obj, path, 0)) || 0;
    return set(obj, path, cur + (Number(delta) || 0));
  }
  return {
    get, set, unset, has, merge, assign, cloneDeep, isEmpty, pick, omit, add,
    isObject: v => v !== null && typeof v === 'object',
    isPlainObject: isObj,
    isArray: Array.isArray,
    isNumber: v => typeof v === 'number' && !Number.isNaN(v),
    isString: v => typeof v === 'string',
    keys: v => v && typeof v === 'object' ? Object.keys(v) : [],
    values: v => v && typeof v === 'object' ? Object.values(v) : [],
    entries: v => v && typeof v === 'object' ? Object.entries(v) : [],
    clamp: (n, lo, hi) => Math.min(hi, Math.max(lo, Number(n) || 0)),
    defaults: (dst, src) => {
      dst = dst || {};
      if (isObj(src)) { for (const k of Object.keys(src)) if (dst[k] === undefined) dst[k] = src[k]; }
      return dst;
    }
  };
})();

function getvar(key, opts) {
  const defVal = opts && typeof opts === 'object' && 'defaults' in opts ? opts.defaults : undefined;
  if (!key || key === 'stat_data') {
    const sd = __root.stat_data !== undefined ? __root.stat_data : __root;
    return sd === undefined ? defVal : sd;
  }
  let v = _.get(__root, key, undefined);
  if (v === undefined && __root.stat_data) {
    const stripped = String(key).replace(/^stat_data\./, '');
    v = _.get(__root.stat_data, stripped, undefined);
  }
  return v === undefined ? defVal : v;
}

function setvar(key, val) {
  if (__root.stat_data && !String(key).startsWith('stat_data.')) {
    _.set(__root.stat_data, key, val);
  } else {
    _.set(__root, key, val);
  }
  return val;
}
`

// ExtractInitVars scans worldbook entries (including disabled [initvar] entries per MVU convention)
// and parses YAML or JSON initial state into {"stat_data": ...}.
func ExtractInitVars(entries []card.LoreEntrySummary) (map[string]any, bool) {
	merged := make(map[string]any)
	found := false
	for _, e := range entries {
		low := strings.ToLower(strings.TrimSpace(e.Comment))
		if !strings.Contains(low, "[initvar]") && low != "initvar" {
			continue
		}
		raw := strings.Trim(e.Content, "\r\n")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var parsed map[string]any
		if trimmed := strings.TrimSpace(raw); strings.HasPrefix(trimmed, "{") {
			if json.Unmarshal([]byte(trimmed), &parsed) == nil && len(parsed) > 0 {
				mergeGoMap(merged, parsed)
				found = true
				continue
			}
		}
		var yamlNode any
		if yaml.Unmarshal([]byte(raw), &yamlNode) == nil {
			if norm, ok := normalizeYAML(yamlNode).(map[string]any); ok && len(norm) > 0 {
				mergeGoMap(merged, norm)
				found = true
			}
		}
	}
	if !found {
		return nil, false
	}
	if _, hasStat := merged["stat_data"]; hasStat {
		return merged, true
	}
	return map[string]any{"stat_data": merged}, true
}

func normalizeYAML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAML(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAML(val)
		}
		return out
	default:
		return v
	}
}

func mergeGoMap(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok2 := dst[k].(map[string]any); ok2 {
				mergeGoMap(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

var ejsTagRe = regexp.MustCompile(`(?s)<%([_=-]?)(.*?)([-_]?)%>`)

// HasEJS reports whether a worldbook entry contains EJS template tags or @@private directives.
func HasEJS(s string) bool {
	return strings.Contains(s, "<%") || strings.HasPrefix(strings.TrimSpace(s), "@@private")
}

// EvalEJS evaluates SillyTavern ST-Prompt-Template EJS inside an isolated pure-Go JS VM with 200ms timeout.
func EvalEJS(raw string, env EvalContext) (string, error) {
	trimmed := strings.TrimSpace(raw)
	isPrivate := false
	if strings.HasPrefix(trimmed, "@@private") {
		isPrivate = true
		raw = strings.TrimPrefix(trimmed, "@@private")
		raw = strings.TrimLeft(raw, " \t\r\n")
	}
	if !strings.Contains(raw, "<%") {
		if isPrivate && !strings.Contains(raw, "<") {
			return "", nil
		}
		return strings.TrimSpace(raw), nil
	}

	var jsBuf strings.Builder
	jsBuf.WriteString("var __out = [];\nfunction print(...a){ __out.push(a.join('')); }\n")

	locs := ejsTagRe.FindAllStringSubmatchIndex(raw, -1)
	cursor := 0
	trimNextLeading := false

	for _, loc := range locs {
		lit := raw[cursor:loc[0]]
		if trimNextLeading {
			lit = strings.TrimLeft(lit, " \t")
			if strings.HasPrefix(lit, "\r\n") {
				lit = lit[2:]
			} else if strings.HasPrefix(lit, "\n") {
				lit = lit[1:]
			}
			trimNextLeading = false
		}
		openMod := raw[loc[2]:loc[3]]
		code := raw[loc[4]:loc[5]]
		closeMod := raw[loc[6]:loc[7]]

		if openMod == "_" {
			// Trim trailing horizontal whitespace before <%_
			idx := len(lit)
			for idx > 0 && (lit[idx-1] == ' ' || lit[idx-1] == '\t') {
				idx--
			}
			lit = lit[:idx]
		}
		if lit != "" {
			litJSON, _ := json.Marshal(lit)
			jsBuf.WriteString("__out.push(" + string(litJSON) + ");\n")
		}

		switch openMod {
		case "=", "-":
			jsBuf.WriteString("{ const __v = (" + code + "); if (__v !== undefined && __v !== null) __out.push(String(__v)); }\n")
		default:
			jsBuf.WriteString(code + "\n")
		}

		if closeMod == "_" || closeMod == "-" {
			trimNextLeading = true
		}
		cursor = loc[1]
	}

	tail := raw[cursor:]
	if trimNextLeading {
		tail = strings.TrimLeft(tail, " \t")
		if strings.HasPrefix(tail, "\r\n") {
			tail = tail[2:]
		} else if strings.HasPrefix(tail, "\n") {
			tail = tail[1:]
		}
	}
	if tail != "" {
		tailJSON, _ := json.Marshal(tail)
		jsBuf.WriteString("__out.push(" + string(tailJSON) + ");\n")
	}
	jsBuf.WriteString("__out.join('');")

	vm := goja.New()
	timer := time.AfterFunc(200*time.Millisecond, func() {
		vm.Interrupt("ejs evaluation timeout")
	})
	defer timer.Stop()

	rootVars := env.Vars
	if rootVars == nil {
		rootVars = map[string]any{"stat_data": map[string]any{}}
	}
	rootJSON, _ := json.Marshal(rootVars)
	_ = vm.Set("__root_json", string(rootJSON))
	_ = vm.Set("lastUserMessage", env.LastUserMessage)
	_ = vm.Set("userName", env.UserName)
	_ = vm.Set("charName", env.CharName)
	_ = vm.Set("user", env.UserName)
	_ = vm.Set("char", env.CharName)

	boot := `const __root = JSON.parse(__root_json); const stat_data = __root.stat_data || __root; const variables = __root;` + "\n" + jsPrelude
	if _, err := vm.RunString(boot); err != nil {
		return "", err
	}

	val, err := vm.RunString(jsBuf.String())
	if err != nil {
		return "", err
	}
	rendered := strings.TrimSpace(val.String())
	if isPrivate && rendered == "" {
		return "", nil
	}
	return rendered, nil
}

var updateVarBlockRe = regexp.MustCompile(`(?is)<UpdateVariables?>([\s\S]*?)</UpdateVariables?>`)

// ApplyUpdateVariableBlocks executes MVU <UpdateVariable>_.set(...)</UpdateVariable> scripts safely against session vars.
func ApplyUpdateVariableBlocks(replyText string, currVars map[string]any) (map[string]any, bool) {
	matches := updateVarBlockRe.FindAllStringSubmatch(replyText, -1)
	if len(matches) == 0 {
		return currVars, false
	}

	base := currVars
	if base == nil {
		base = map[string]any{"stat_data": map[string]any{}}
	}
	rawBefore, _ := json.Marshal(base)

	vm := goja.New()
	timer := time.AfterFunc(200*time.Millisecond, func() {
		vm.Interrupt("update_variable timeout")
	})
	defer timer.Stop()

	_ = vm.Set("__root_json", string(rawBefore))
	mvuShim := `
const __root = JSON.parse(__root_json);
if (!__root.stat_data || typeof __root.stat_data !== 'object') {
  __root.stat_data = Object.assign({}, __root);
}
` + jsPrelude + `
const __origSet = _.set;
const __origUnset = _.unset;
const __origAssign = _.assign;
const __origAdd = _.add;
function __target(arg1) {
  if (typeof arg1 === 'string') return [__root.stat_data, arg1.replace(/^stat_data\./, '')];
  return [arg1, null];
}
_.set = function(a, b, c) {
  if (typeof a === 'string') {
    // MVU 2-arg/3-arg shorthand: _.set('世界.当前位置', '旧值', '新值') or _.set('世界.当前位置', '新值')
    const val = arguments.length >= 3 ? c : b;
    return __origSet(__root.stat_data, a.replace(/^stat_data\./, ''), val);
  }
  return __origSet(a, b, c);
};
_.unset = function(a, b) {
  if (typeof a === 'string') return __origUnset(__root.stat_data, a.replace(/^stat_data\./, ''));
  return __origUnset(a, b);
};
_.add = function(a, b, c) {
  if (typeof a === 'string') return __origAdd(__root.stat_data, a.replace(/^stat_data\./, ''), b);
  return __origAdd(a, b, c);
};
_.assign = function(a, b, c) {
  if (typeof a === 'string') {
    const cur = _.get(__root.stat_data, a.replace(/^stat_data\./, ''), {});
    const patch = arguments.length >= 3 ? c : b;
    if (cur && typeof cur === 'object' && patch && typeof patch === 'object') Object.assign(cur, patch);
    else __origSet(__root.stat_data, a.replace(/^stat_data\./, ''), patch);
    return __root.stat_data;
  }
  return __origAssign(a, b, c);
};
function set(p, v) { return _.set(p, v); }
function insert(p, v) {
  const arr = _.get(__root.stat_data, String(p).replace(/^stat_data\./, ''), []);
  if (Array.isArray(arr)) { arr.push(v); _.set(p, arr); }
}
`
	if _, err := vm.RunString(mvuShim); err != nil {
		return currVars, false
	}

	commentRe := regexp.MustCompile(`(?m)^\s*//.*$`)
	for _, m := range matches {
		script := strings.TrimSpace(m[1])
		script = strings.TrimPrefix(script, "```javascript")
		script = strings.TrimPrefix(script, "```js")
		script = strings.TrimPrefix(script, "```")
		script = strings.TrimSuffix(script, "```")
		script = commentRe.ReplaceAllString(script, "")
		if strings.HasPrefix(strings.TrimSpace(script), "{") {
			var patch map[string]any
			if json.Unmarshal([]byte(script), &patch) == nil {
				patchBytes, _ := json.Marshal(patch)
				_, _ = vm.RunString(fmt.Sprintf("_.merge(__root.stat_data, %s);", string(patchBytes)))
				continue
			}
		}
		_, _ = vm.RunString(script)
	}

	outVal, err := vm.RunString("JSON.stringify(__root)")
	if err != nil {
		return currVars, false
	}
	rawAfter := outVal.String()
	if rawAfter == string(rawBefore) {
		return currVars, false
	}
	var updated map[string]any
	if json.Unmarshal([]byte(rawAfter), &updated) != nil {
		return currVars, false
	}
	return updated, true
}
