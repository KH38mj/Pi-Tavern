package lorevm

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"gopkg.in/yaml.v3"
)

//go:embed vendor/lodash.min.js
var lodashSource string

//go:embed vendor/ejs.js
var ejsSource string

var (
	reUpdateVarBlock = regexp.MustCompile(`(?is)<UpdateVariables?>([\s\S]*?)</UpdateVariables?>`)
	reHTMLComment    = regexp.MustCompile(`(?s)<!--[\s\S]*?-->`)
	reCodeFence      = regexp.MustCompile("(?s)^\\s*```[a-zA-Z0-9_-]*\\s*\\r?\\n([\\s\\S]*?)\\r?\\n?```\\s*$")
	reEmbeddedFence  = regexp.MustCompile("(?s)```(?:yaml|yml|json)[ \\t]*\\r?\\n([\\s\\S]*?)```")

	compileOnce   sync.Once
	lodashProgram *goja.Program
	ejsProgram    *goja.Program
	bootProgram   *goja.Program
	compileErr    error
	vmPool        sync.Pool
)

const bootHelperJS = `
(function(global) {
	global.window = global;
	global.self = global;
	global.globalThis = global;
	global.console = {
		log: function(){}, warn: function(){}, error: function(){}, info: function(){}, debug: function(){}
	};
	const memStore = {};
	global.localStorage = {
		getItem: function(k) { return Object.prototype.hasOwnProperty.call(memStore, k) ? memStore[k] : null; },
		setItem: function(k, v) { memStore[String(k)] = String(v); },
		removeItem: function(k) { delete memStore[String(k)]; },
		clear: function() { for (const k of Object.keys(memStore)) delete memStore[k]; }
	};
	global.sessionStorage = global.localStorage;

	const EJS_CACHE_LIMIT = 256;
	const ejsTemplateCache = new Map();
	const ejsCompileOpts = {
		client: true,
		async: true,
		_with: true,
		localsName: 'locals',
		outputFunctionName: 'print',
		rmWhitespace: false,
		escape: function(x) {
			if (x === undefined || x === null) return '';
			return typeof x === 'string' ? x : JSON.stringify(x);
		}
	};

	global.__renderEJSTemplate = async function(tpl, ctx) {
		let fn = ejsTemplateCache.get(tpl);
		const cached = fn !== undefined;
		if (!cached) {
			fn = global.ejs.compile(tpl, ejsCompileOpts);
		}
		const res = await fn.call(ctx._, ctx);
		if (!cached) {
			if (ejsTemplateCache.size >= EJS_CACHE_LIMIT) {
				const oldestKey = ejsTemplateCache.keys().next().value;
				ejsTemplateCache.delete(oldestKey);
			}
			ejsTemplateCache.set(tpl, fn);
		}
		if (res === undefined || res === null) return '';
		return typeof res === 'string' ? res : JSON.stringify(res);
	};

	const MESSAGE_SCOPE_READONLY_ERROR = '消息和候选的历史变量只读，不能直接修改剧情快照。';
	const messageTargetKeys = ['turn_id', 'turnId', 'swipe_id', 'swipeId', 'swipe_index', 'swipeIndex', 'candidate_id', 'candidateId'];
	const writeRejectTargetKeys = ['message_id', 'messageId', 'turn_id', 'turnId', 'swipe_id', 'swipeId', 'swipe_index', 'swipeIndex', 'candidate_id', 'candidateId'];

	function normalizeScope(v) {
		return typeof v === 'string' ? v.trim().toLowerCase() : '';
	}
	function isMessageScope(n) {
		return n === 'message' || n === 'swipe' || n === 'candidate';
	}
	// Message/candidate variables are historical read-only snapshots until a
	// per-message store exists. Reject unknown/message write options before any
	// read-modify-write so array, object, addvar/insvar and alias paths cannot
	// leak or partially mutate chat vars. Reads stay unchanged.
	function rejectUnsupportedWriteScope(opts) {
		if (opts === undefined || opts === null) return;
		if (typeof opts === 'string') {
			const n = normalizeScope(opts);
			if (isMessageScope(n)) throw new Error(MESSAGE_SCOPE_READONLY_ERROR);
			if (n === 'local' || n === 'chat' || n === 'global' || n === 'cache') return;
			throw new Error('变量作用域无效或不支持: ' + opts);
		}
		if (typeof opts !== 'object') return;
		for (const key of ['scope', 'type']) {
			if (!(key in opts)) continue;
			const v = opts[key];
			if (v === undefined || v === null || v === '') continue;
			const n = normalizeScope(v);
			if (isMessageScope(n)) throw new Error(MESSAGE_SCOPE_READONLY_ERROR);
			if (n === 'local' || n === 'chat' || n === 'global' || n === 'cache') continue;
			throw new Error('变量作用域无效或不支持: ' + String(v));
		}
		for (const key of writeRejectTargetKeys) {
			if (opts[key] !== undefined && opts[key] !== null) throw new Error(MESSAGE_SCOPE_READONLY_ERROR);
		}
	}
	function canonicalMessageIndex(v) {
		if (typeof v === 'string') {
			const trimmed = v.trim();
			if (trimmed === 'latest') return 'latest';
			if (/^-?\d+$/.test(trimmed)) return String(Number(trimmed));
			return 'raw:' + v;
		}
		if (typeof v === 'number' && isFinite(v) && Math.floor(v) === v) return String(v === 0 ? 0 : v);
		return 'raw:' + String(v);
	}
	// Frozen message views have no candidate metadata, so any unresolved or
	// conflicting selector is rejected before the host callback runs. A rejected
	// request returns default/empty and never falls back to live session vars.
	function classifyMessageRead(opts, forceMessage) {
		if (opts === undefined || opts === null) {
			return forceMessage ? { active: true, valid: true, readOpts: {} } : { active: false };
		}
		if (typeof opts === 'string') {
			if (isMessageScope(normalizeScope(opts))) return { active: true, valid: true, readOpts: {} };
			return forceMessage ? { active: true, valid: false } : { active: false };
		}
		if (typeof opts !== 'object') {
			return forceMessage ? { active: true, valid: false } : { active: false };
		}
		const kinds = new Set();
		let invalid = false;
		for (const key of ['scope', 'type']) {
			if (!(key in opts)) continue;
			const v = opts[key];
			if (v === undefined || v === null || v === '') continue;
			if (typeof v !== 'string') { invalid = true; continue; }
			const n = normalizeScope(v);
			if (isMessageScope(n)) kinds.add('message');
			else if (n === 'chat' || n === 'local' || n === 'global' || n === 'cache') kinds.add(n);
			else invalid = true;
		}
		if (forceMessage) kinds.add('message');
		const hasMessageId = opts.message_id !== undefined && opts.message_id !== null || opts.messageId !== undefined && opts.messageId !== null;
		const hasTarget = messageTargetKeys.some(function(k) { return opts[k] !== undefined && opts[k] !== null; });
		const intent = forceMessage || hasMessageId || hasTarget || kinds.has('message');
		if (!intent) return { active: false };
		if (invalid) return { active: true, valid: false };
		let nonMessage = false;
		kinds.forEach(function(k) { if (k !== 'message') nonMessage = true; });
		if (nonMessage || hasTarget) return { active: true, valid: false };
		let chosen;
		let chosenCanon;
		for (const key of ['message_id', 'messageId']) {
			const v = opts[key];
			if (v === undefined || v === null) continue;
			const canon = canonicalMessageIndex(v);
			if (chosen === undefined) { chosen = v; chosenCanon = canon; continue; }
			if (canon !== chosenCanon) return { active: true, valid: false };
		}
		const readOpts = {};
		if (chosen !== undefined) readOpts.message_id = chosenCanon === 'latest' ? chosenCanon : chosen;
		return { active: true, valid: true, readOpts: readOpts };
	}
	function getFromMessagePage(page, path) {
		if (!path) return page;
		let val = global._.get(page, path);
		if (val === undefined && page && page.stat_data && String(path).indexOf('stat_data') !== 0) {
			val = global._.get(page.stat_data, path);
		}
		return val;
	}

	global.__evalLoreTemplate = function(c, tplInput) {
		const _ = c._;
		let chatMsgs = null;
		function loadChatMsgs() {
			if (chatMsgs === null) {
				chatMsgs = JSON.parse(c.__hostGetChatMessagesJSON() || '[]') || [];
			}
			return chatMsgs;
		}

		// Do NOT bind 'stat_data' directly as a property if user writes 'const stat_data = ...' inside with(locals)?
		// Wait: in JS 'with (locals) { const stat_data = ... }' works cleanly in block scope AND bare 'stat_data.xxx' resolves to locals.stat_data!
		if (c.variables && c.variables.stat_data !== undefined) {
			c.stat_data = c.variables.stat_data;
		}

		function resolveScopeRoot(opts) {
			let raw = 'local';
			if (typeof opts === 'string') {
				raw = opts;
			} else if (opts && typeof opts === 'object') {
				const explicit = opts.scope !== undefined && opts.scope !== null && opts.scope !== '' ? opts.scope : opts.type;
				if (explicit !== undefined && explicit !== null && explicit !== '') raw = explicit;
			}
			const scope = normalizeScope(raw);
			if (scope === 'global') return c.global_variables;
			if (scope === 'cache') return c.define;
			return c.variables;
		}

		const hasMessagePage = c.__hostHasMessagePage === true;
		function resolveMessageIndex(opts) {
			const msgs = loadChatMsgs();
			const total = msgs.length;
			if (total <= 0) return -1;
			const obj = (opts && typeof opts === 'object') ? opts : {};
			for (const key of messageTargetKeys) {
				if (obj[key] !== undefined && obj[key] !== null) return -1;
			}
			let raw;
			if (obj.message_id !== undefined && obj.message_id !== null) raw = obj.message_id;
			else if (obj.messageId !== undefined && obj.messageId !== null) raw = obj.messageId;
			if (raw === undefined || raw === null || raw === 'latest') {
				for (let i = total - 1; i >= 0; i--) {
					if (normalizeScope(msgs[i] && msgs[i].role) !== 'system') return i;
				}
				return -1;
			}
			let numeric = raw;
			if (typeof raw === 'string') {
				const trimmed = raw.trim();
				if (!/^-?\d+$/.test(trimmed)) return -1;
				numeric = Number(trimmed);
			}
			if (typeof numeric !== 'number' || !isFinite(numeric) || Math.floor(numeric) !== numeric) return -1;
			const index = numeric < 0 ? total + numeric : numeric;
			return index >= 0 && index < total ? index : -1;
		}
		function readMessagePage(opts) {
			const index = resolveMessageIndex(opts);
			if (index < 0) return undefined;
			let raw;
			try { raw = c.__hostReadMessagePage(index); } catch (e) { return undefined; }
			if (!raw) return undefined;
			try {
				const parsed = JSON.parse(raw);
				if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) return parsed;
			} catch (e) {}
			return undefined;
		}

		c.getvar = function(path, opts) {
			const def = (opts && typeof opts === 'object' && 'defaults' in opts) ? opts.defaults : undefined;
			if (hasMessagePage) {
				const classified = classifyMessageRead(opts, false);
				if (classified.active) {
					if (!classified.valid) return def;
					const page = readMessagePage(classified.readOpts);
					if (page === undefined) return def;
					const val = getFromMessagePage(page, path);
					return val === undefined ? def : val;
				}
			}
			if (!path) return c.variables;
			const root = resolveScopeRoot(opts);
			let val = _.get(root, path);
			if (val === undefined && root === c.variables && c.variables.stat_data && String(path).indexOf('stat_data') !== 0) {
				val = _.get(c.variables.stat_data, path);
			}
			return val === undefined ? def : val;
		};
		c.setvar = function(path, val, opts) {
			rejectUnsupportedWriteScope(opts);
			const root = resolveScopeRoot(opts);
			_.set(root, path, val);
			c.__hostMarkVarsDirty();
			if (opts && opts.output) return val;
			return '';
		};
		c.delvar = function(path, opts) {
			rejectUnsupportedWriteScope(opts);
			const root = resolveScopeRoot(opts);
			_.unset(root, path);
			c.__hostMarkVarsDirty();
			return '';
		};
		c.incvar = function(path, opts) {
			rejectUnsupportedWriteScope(opts);
			const cur = Number(c.getvar(path, opts) || 0) + 1;
			c.setvar(path, cur, opts);
			return cur;
		};
		c.decvar = function(path, opts) {
			rejectUnsupportedWriteScope(opts);
			const cur = Number(c.getvar(path, opts) || 0) - 1;
			c.setvar(path, cur, opts);
			return cur;
		};
		c.addvar = function(path, delta, opts) {
			rejectUnsupportedWriteScope(opts);
			const prev = c.getvar(path, opts);
			let next;
			if ((prev === undefined || typeof prev === 'number' || !isNaN(Number(prev))) && !isNaN(Number(delta))) {
				next = Number(prev || 0) + Number(delta);
			} else if (Array.isArray(prev)) {
				prev.push(delta);
				next = prev;
			} else {
				next = String(prev || '') + String(delta);
			}
			c.setvar(path, next, opts);
			if (opts && opts.output) return next;
			return '';
		};
		c.insvar = function(path, keyOrVal, val, opts) {
			rejectUnsupportedWriteScope(opts);
			const target = c.getvar(path, opts);
			if (Array.isArray(target)) {
				target.push(keyOrVal);
			} else if (target && typeof target === 'object') {
				target[keyOrVal] = val;
			} else {
				c.setvar(path, val !== undefined ? { [keyOrVal]: val } : [keyOrVal], opts);
			}
			c.__hostMarkVarsDirty();
			return '';
		};

		// ST-Prompt-Template standard variable aliases
		c.getLocalVar = function(p, d) { return c.getvar(p, { scope: 'local', defaults: d }); };
		c.setLocalVar = function(p, v) { return c.setvar(p, v, { scope: 'local' }); };
		c.getMessageVar = function(p, d, opts) {
			let res;
			if (hasMessagePage) {
				const classified = classifyMessageRead(opts, true);
				if (classified.valid) {
					const page = readMessagePage(classified.readOpts);
					if (page !== undefined) res = getFromMessagePage(page, p);
				}
			} else {
				res = c.getvar(p, { scope: 'message', defaults: undefined });
				if (res === undefined && (p === 'stat_data' || !p)) {
					res = c.variables.stat_data !== undefined ? c.variables.stat_data : c.variables;
				}
			}
			return res === undefined ? d : res;
		};
		c.setMessageVar = function(p, v) { return c.setvar(p, v, { scope: 'message' }); };
		c.getGlobalVar = function(p, d) { return c.getvar(p, { scope: 'global', defaults: d }); };
		c.setGlobalVar = function(p, v) { return c.setvar(p, v, { scope: 'global' }); };
		c.getVariables = function(opts) {
			if (hasMessagePage) {
				const classified = classifyMessageRead(opts, false);
				if (classified.active) {
					if (!classified.valid) return {};
					const page = readMessagePage(classified.readOpts);
					return page === undefined ? {} : page;
				}
			}
			return c.variables;
		};

		// Worldbook cross-entry functions
		c.getwi = function(a, b) {
			if (b !== undefined && typeof b === 'string') return c.__hostGetWI(String(a || ''), b);
			return c.__hostGetWI('', String(a || ''));
		};
		c.getWorldInfo = c.getwi;
		c.activateWorldInfoByKeywords = function() { return ''; };

		// Chat message inspection functions
		c.getChatMessages = function(range) {
			const msgs = loadChatMsgs();
			if (typeof range === 'number') {
				const idx = range < 0 ? msgs.length + range : range;
				return idx >= 0 && idx < msgs.length ? [msgs[idx]] : [];
			}
			return msgs;
		};
		c.getChatMessage = function(idx, roleFilter) {
			if (chatMsgs === null && typeof c.__hostGetChatMessage === 'function') {
				if (typeof idx !== 'number' || !isFinite(idx) || Math.floor(idx) !== idx) return '';
				if (roleFilter) {
					if (typeof roleFilter !== 'string') return '';
					return c.__hostGetChatMessage(idx, roleFilter);
				}
				return c.__hostGetChatMessage(idx, '');
			}
			const msgs = loadChatMsgs();
			let pool = msgs;
			if (roleFilter) pool = msgs.filter(function(m) { return m.role === roleFilter; });
			const i = idx < 0 ? pool.length + idx : idx;
			return (i >= 0 && i < pool.length) ? (pool[i].mes || '') : '';
		};
		c.matchChatMessages = function(pattern) {
			try {
				const re = pattern instanceof RegExp ? pattern : new RegExp(String(pattern), 'i');
				const msgs = loadChatMsgs();
				return msgs.some(function(m) { return re.test(m.mes || ''); });
			} catch (e) { return false; }
		};

		// Macro & prompt injection helpers
		c.substitudeMacros = function(s) { return c.__hostSubstMacros(String(s || '')); };
		c.substituteMacros = c.substitudeMacros;
		c.executeSlashCommands = function() { return ''; };
		c.injectPrompt = function(content, opts) {
			const o = (opts && typeof opts === 'object') ? opts : {};
			c.__hostInjectPrompt(String(content || ''), String(o.position || 'in_chat'), Number(o.depth ?? 4), String(o.role || 'system'));
			return '';
		};

		// Sync define properties onto context just like ST-Prompt-Template Object.assign(context, define)
		if (c.define && typeof c.define === 'object') {
			Object.assign(c, c.define);
		}

		const state = { settled: '', err: null };
		global.__renderEJSTemplate(tplInput, c).then(
			function(r) { state.settled = r; },
			function(err) { state.err = err ? String(err.message || err) : 'ejs render error'; }
		);
		return state;
	};

	const baselineKeys = new Set(Object.getOwnPropertyNames(global));
	baselineKeys.add('__resetVMState');
	global.__resetVMState = function() {
		global.localStorage.clear();
		for (const k of Object.getOwnPropertyNames(global)) {
			if (!baselineKeys.has(k)) {
				try { delete global[k]; } catch {}
			}
		}
	};
})(this);
`

type pooledVM struct {
	vm        *goja.Runtime
	lodashVal goja.Value
	evalFn    goja.Callable
	resetFn   goja.Callable
}

func ensureCompiled() error {
	compileOnce.Do(func() {
		lodashProgram, compileErr = goja.Compile("lodash.min.js", "var window = this, global = this, self = this;\n"+lodashSource, false)
		if compileErr != nil {
			return
		}
		ejsProgram, compileErr = goja.Compile("ejs.js", ejsSource, false)
		if compileErr != nil {
			return
		}
		bootProgram, compileErr = goja.Compile("boot.js", bootHelperJS, false)
	})
	return compileErr
}

func acquireVM() (*pooledVM, error) {
	if err := ensureCompiled(); err != nil {
		return nil, err
	}
	if pooled := vmPool.Get(); pooled != nil {
		pvm := pooled.(*pooledVM)
		pvm.vm.ClearInterrupt()
		return pvm, nil
	}
	vm := goja.New()
	if _, err := vm.RunProgram(lodashProgram); err != nil {
		return nil, fmt.Errorf("init lodash: %w", err)
	}
	if _, err := vm.RunProgram(ejsProgram); err != nil {
		return nil, fmt.Errorf("init ejs: %w", err)
	}
	if _, err := vm.RunProgram(bootProgram); err != nil {
		return nil, fmt.Errorf("init boot: %w", err)
	}
	evalFn, ok := goja.AssertFunction(vm.Get("__evalLoreTemplate"))
	if !ok {
		return nil, fmt.Errorf("init boot: missing __evalLoreTemplate")
	}
	resetFn, ok := goja.AssertFunction(vm.Get("__resetVMState"))
	if !ok {
		return nil, fmt.Errorf("init boot: missing __resetVMState")
	}
	return &pooledVM{
		vm:        vm,
		lodashVal: vm.Get("_"),
		evalFn:    evalFn,
		resetFn:   resetFn,
	}, nil
}

func releaseVM(pvm *pooledVM) {
	if pvm == nil || pvm.vm == nil {
		return
	}
	pvm.vm.ClearInterrupt()
	if _, err := pvm.resetFn(goja.Undefined()); err != nil {
		return
	}
	vmPool.Put(pvm)
}

// InjectedPrompt mirrors ST-Prompt-Template injectPrompt(...) calls made inside EJS entries.
type InjectedPrompt struct {
	Content  string
	Position string
	Depth    int
	Role     string
}

// EvalContext holds the shared per-turn ST-Prompt-Template execution environment
// (shared `define` scope, worldbook lookup for `getwi`, chat history, and mutated variables).
type EvalContext struct {
	Vars            map[string]any
	GlobalVars      map[string]any
	Define          map[string]any
	Entries         []card.LoreEntrySummary
	Messages        []ChatMessageItem
	LastUserMessage string
	LastCharMessage string
	UserName        string
	CharName        string
	ChatID          string
	MessagePage     func(index int) (map[string]any, bool)
	Injected        []InjectedPrompt
	VarsChanged     bool
	wiCallDepth     int
}

// ChatMessageItem mirrors SillyTavern message entries exposed to EJS getChatMessage / matchChatMessages.
type ChatMessageItem struct {
	Role    string `json:"role"`
	Name    string `json:"name"`
	Content string `json:"mes"`
}

// HasEJS reports whether content contains EJS scriptlet tags (<% ... %>).
func HasEJS(content string) bool {
	return strings.Contains(content, "<%")
}

// BuildInitialSessionVars merges character-card extensions.variables with worldbook [InitVar] / [InitialVariables] / @@initial_variables.
func BuildInitialSessionVars(pc *card.ParsedCard) (map[string]any, bool) {
	if pc == nil {
		return nil, false
	}
	merged := make(map[string]any)
	if len(pc.TavernScriptVars) > 0 {
		deepMergeInto(merged, deepCloneMap(pc.TavernScriptVars))
	}
	if wbVars := ExtractInitVars(pc.LoreEntries); len(wbVars) > 0 {
		deepMergeInto(merged, wbVars)
	}
	if len(merged) == 0 {
		return nil, false
	}
	return merged, true
}

// ExtractInitVars scans worldbook entries for [InitVar], [InitialVariables], or @@initial_variables
// (including YAML/JSON wrapped in markdown code fences or comments) and merges them in order.
func ExtractInitVars(entries []card.LoreEntrySummary) map[string]any {
	var initEntries []card.LoreEntrySummary
	for _, e := range entries {
		titleLower := strings.ToLower(strings.TrimSpace(e.Comment))
		hasInitHeader := strings.Contains(titleLower, "[initvar]") ||
			strings.Contains(titleLower, "[initialvariables]") ||
			hasInitialVarsDecorator(e.Content)
		if !hasInitHeader {
			continue
		}
		// Notice: MVU disables [InitVar] entries in normal prompt flow (`enabled: false`) so raw YAML isn't sent to LLM,
		// while ST-Prompt-Template checks enabled for [InitialVariables] unless it's an MVU [initvar] block.
		if !e.Enabled && !strings.Contains(titleLower, "[initvar]") && !hasInitialVarsDecorator(e.Content) {
			continue
		}
		if strings.TrimSpace(e.Content) != "" {
			initEntries = append(initEntries, e)
		}
	}
	if len(initEntries) == 0 {
		return nil
	}

	statMerged := make(map[string]any)
	topMerged := make(map[string]any)
	hasStatEntry := false
	for _, e := range initEntries {
		body := stripDecoratorsAndFences(e.Content)
		if body == "" {
			continue
		}
		parsed := parseYAMLOrJSONMap(body)
		if len(parsed) == 0 {
			continue
		}
		titleLower := strings.ToLower(strings.TrimSpace(e.Comment))
		if strings.Contains(titleLower, "[initvar]") {
			hasStatEntry = true
			if sd, ok := parsed["stat_data"].(map[string]any); ok {
				deepMergeInto(statMerged, sd)
				for k, v := range parsed {
					if k != "stat_data" {
						topMerged[k] = v
					}
				}
			} else {
				deepMergeInto(statMerged, parsed)
			}
		} else {
			deepMergeInto(topMerged, parsed)
		}
	}
	if len(statMerged) == 0 && len(topMerged) == 0 {
		return nil
	}
	if hasStatEntry && len(statMerged) > 0 {
		if existing, ok := topMerged["stat_data"].(map[string]any); ok {
			deepMergeInto(existing, statMerged)
		} else {
			topMerged["stat_data"] = statMerged
		}
	}
	return topMerged
}

var (
	reInitXMLWrapper = regexp.MustCompile(`(?is)^\s*<(?:initvar|initial_variables)\b[^>]*>([\s\S]*?)</(?:initvar|initial_variables)>\s*$`)
	reBareMacroKey   = regexp.MustCompile(`(?m)^([ \t]*)(\{\{[^}\r\n]+\}\})([ \t]*:)`)
	reTrailingComma  = regexp.MustCompile(`,([ \t\r\n]*[\}\]])`)
)

func hasInitialVarsDecorator(content string) bool {
	trimmed := strings.TrimPrefix(content, "\uFEFF")
	for _, line := range strings.Split(trimmed, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "@@") {
			break
		}
		decl := strings.TrimSpace(strings.TrimLeft(t, "@"))
		if strings.HasPrefix(decl, "initial_variables") {
			return true
		}
	}
	return false
}

func stripDecoratorsAndFences(raw string) string {
	s := strings.TrimPrefix(raw, "\uFEFF")
	lines := strings.Split(s, "\n")
	idx := 0
	for idx < len(lines) {
		t := strings.TrimSpace(lines[idx])
		if t == "" || strings.HasPrefix(t, "@@") {
			idx++
			continue
		}
		break
	}
	s = strings.Trim(strings.Join(lines[idx:], "\n"), "\r\n")
	if m := reInitXMLWrapper.FindStringSubmatch(s); len(m) == 2 {
		s = strings.Trim(m[1], "\r\n")
	}
	if m := reCodeFence.FindStringSubmatch(s); len(m) == 2 {
		s = strings.Trim(m[1], "\r\n")
	} else if m := reEmbeddedFence.FindStringSubmatch(s); len(m) == 2 {
		s = strings.Trim(m[1], "\r\n")
	}
	if m := reInitXMLWrapper.FindStringSubmatch(s); len(m) == 2 {
		s = strings.Trim(m[1], "\r\n")
	}
	return s
}

func dedentLines(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	minIndent := -1
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		spaces := len(ln) - len(strings.TrimLeft(ln, " "))
		if minIndent == -1 || spaces < minIndent {
			minIndent = spaces
		}
	}
	if minIndent <= 0 {
		return strings.Join(lines, "\n")
	}
	for i, ln := range lines {
		if len(ln) >= minIndent && strings.TrimSpace(ln) != "" {
			lines[i] = ln[minIndent:]
		}
	}
	return strings.Join(lines, "\n")
}

func parseYAMLOrJSONMap(raw string) map[string]any {
	s := strings.Trim(raw, "\r\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	trimmed := strings.TrimSpace(s)
	// 1. Strict JSON first (before comment stripping, preserving <!-- --> inside JSON strings)
	var jMap map[string]any
	if err := json.Unmarshal([]byte(trimmed), &jMap); err == nil && len(jMap) > 0 {
		return jMap
	}

	// 2. Strip HTML comments outside JSON and re-try JSON / fenced JSON
	noComments := strings.Trim(reHTMLComment.ReplaceAllString(s, ""), "\r\n")
	if noComments != s {
		if err := json.Unmarshal([]byte(strings.TrimSpace(noComments)), &jMap); err == nil && len(jMap) > 0 {
			return jMap
		}
	}
	if m := reInitXMLWrapper.FindStringSubmatch(strings.TrimSpace(noComments)); len(m) == 2 {
		noComments = strings.Trim(m[1], "\r\n")
	}

	ncTrim := strings.TrimSpace(noComments)
	// 3. Wrap bare JSON property fragment like `"user": {...}, "npc": {...}`
	if strings.HasPrefix(ncTrim, `"`) && !strings.HasPrefix(ncTrim, `{`) {
		wrapped := "{\n" + ncTrim + "\n}"
		wrapped = reTrailingComma.ReplaceAllString(wrapped, "$1")
		if err := json.Unmarshal([]byte(wrapped), &jMap); err == nil && len(jMap) > 0 {
			return jMap
		}
		if res := evalRelaxedJSONObject(wrapped); len(res) > 0 {
			return res
		}
	}

	// 4. Relaxed JSON / JS object literal (trailing commas, missing braces/commas)
	if strings.HasPrefix(ncTrim, "{") {
		if res := evalRelaxedJSONObject(ncTrim); len(res) > 0 {
			return res
		}
	}

	tryYAML := func(candidate string) map[string]any {
		var yMap map[string]any
		if err := yaml.Unmarshal([]byte(candidate), &yMap); err == nil && len(yMap) > 0 {
			if norm, ok := normalizeYAMLValue(yMap).(map[string]any); ok {
				return norm
			}
		}
		return nil
	}
	yamlCand := dedentLines(noComments)
	yamlCand = reBareMacroKey.ReplaceAllString(yamlCand, `$1"$2"$3`)
	if res := tryYAML(yamlCand); len(res) > 0 {
		return res
	}
	if fixed := fixMildYAMLQuirks(yamlCand); fixed != yamlCand {
		if res := tryYAML(fixed); len(res) > 0 {
			return res
		}
	}
	return nil
}

func evalRelaxedJSONObject(src string) map[string]any {
	clean := reTrailingComma.ReplaceAllString(strings.TrimSpace(src), "$1")
	var m map[string]any
	if err := json.Unmarshal([]byte(clean), &m); err == nil && len(m) > 0 {
		return m
	}
	repaired := repairJSONStructure(clean)
	if err := json.Unmarshal([]byte(repaired), &m); err == nil && len(m) > 0 {
		return m
	}
	pvm, err := acquireVM()
	if err != nil {
		return nil
	}
	defer releaseVM(pvm)
	v, err := pvm.vm.RunString("(" + repaired + ")")
	if err != nil || v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if obj, ok := v.Export().(map[string]any); ok && len(obj) > 0 {
		return obj
	}
	return nil
}

func repairJSONStructure(src string) string {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	for i := 0; i+1 < len(lines); i++ {
		cur := strings.TrimSpace(lines[i])
		nxt := strings.TrimSpace(lines[i+1])
		if cur == "" || nxt == "" {
			continue
		}
		last := cur[len(cur)-1]
		if (last == '}' || last == ']' || last == '"' || (last >= '0' && last <= '9') || strings.HasSuffix(cur, "true") || strings.HasSuffix(cur, "false") || strings.HasSuffix(cur, "null")) &&
			strings.HasPrefix(nxt, `"`) && strings.Contains(nxt, `":`) {
			lines[i] = lines[i] + ","
		}
	}
	joined := reTrailingComma.ReplaceAllString(strings.Join(lines, "\n"), "$1")
	var stack []byte
	inStr := false
	esc := false
	for i := 0; i < len(joined); i++ {
		ch := joined[i]
		if esc {
			esc = false
			continue
		}
		if inStr {
			if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) > 0 && stack[len(stack)-1] == ch {
				stack = stack[:len(stack)-1]
			}
		}
	}
	for i := len(stack) - 1; i >= 0; i-- {
		joined += string(stack[i])
	}
	return joined
}

func fixMildYAMLQuirks(src string) string {
	lines := strings.Split(src, "\n")
	hasCol0 := false
	for _, ln := range lines {
		if len(ln) > 0 && ln[0] != ' ' && ln[0] != '\t' && strings.Contains(ln, ":") {
			hasCol0 = true
			break
		}
	}
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasSuffix(t, ": {") && !strings.Contains(t, "}") {
			lines[i] = ln + "}"
		} else if strings.HasSuffix(t, ": [") && !strings.Contains(t, "]") {
			lines[i] = ln + "]"
		} else if hasCol0 && strings.HasPrefix(ln, " ") && !strings.HasPrefix(ln, "  ") && strings.Contains(t, ":") {
			lines[i] = ln[1:]
		}
	}
	return strings.Join(lines, "\n")
}

func deepMergeInto(dst, src map[string]any) {
	for k, v := range src {
		if srcSub, ok := v.(map[string]any); ok {
			if dstSub, ok2 := dst[k].(map[string]any); ok2 {
				deepMergeInto(dstSub, srcSub)
				continue
			}
		}
		dst[k] = v
	}
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLValue(val)
		}
		return out
	default:
		return v
	}
}

// EvalEJS evaluates a single EJS template using the embedded official ST-Prompt-Template ejs.js + lodash runtime.
func EvalEJS(content string, vars map[string]any, lastUserMsg, userName, charName string) string {
	ctx := &EvalContext{
		Vars:            vars,
		LastUserMessage: lastUserMsg,
		UserName:        userName,
		CharName:        charName,
	}
	return ctx.Eval(content)
}

// Eval executes ST-Prompt-Template EJS with full async/await, top-level return, with(locals), getwi, define, and message/variable APIs.
func (ec *EvalContext) Eval(content string) string {
	if !strings.Contains(content, "<%") {
		return stripLeadingDecorators(content)
	}
	clean := stripLeadingDecorators(content)
	if !strings.Contains(clean, "<%") {
		return clean
	}

	pvm, err := acquireVM()
	if err != nil {
		return clean
	}
	vm := pvm.vm

	if ec.Vars == nil {
		ec.Vars = make(map[string]any)
	}
	if ec.GlobalVars == nil {
		ec.GlobalVars = make(map[string]any)
	}
	if ec.Define == nil {
		ec.Define = make(map[string]any)
	}

	user := ec.UserName
	if user == "" {
		user = "Player"
	}
	char := ec.CharName

	var interrupted atomic.Bool
	timer := time.AfterFunc(350*time.Millisecond, func() {
		interrupted.Store(true)
		vm.Interrupt("ejs execution timeout")
	})
	defer func() {
		stopped := timer.Stop()
		if stopped && !interrupted.Load() {
			releaseVM(pvm)
		}
	}()

	ctxObj := vm.NewObject()
	_ = ctxObj.Set("_", pvm.lodashVal)
	_ = ctxObj.Set("variables", ec.Vars)
	_ = ctxObj.Set("global_variables", ec.GlobalVars)
	_ = ctxObj.Set("message_variables", ec.Vars)
	_ = ctxObj.Set("cache", ec.Define)
	_ = ctxObj.Set("define", ec.Define)
	_ = ctxObj.Set("userName", user)
	_ = ctxObj.Set("charName", char)
	_ = ctxObj.Set("lastUserMessage", ec.LastUserMessage)
	_ = ctxObj.Set("lastCharMessage", ec.LastCharMessage)
	_ = ctxObj.Set("chatId", ec.ChatID)
	_ = ctxObj.Set("runType", "normal")
	_ = ctxObj.Set("isDryRun", false)

	// Recursive getwi(worldOrComment, commentOrOpts) implementation matching ST-Prompt-Template worldinfo.ts
	_ = ctxObj.Set("__hostGetWI", func(arg1, arg2 string) string {
		if ec.wiCallDepth >= 5 || len(ec.Entries) == 0 {
			return ""
		}
		targetWorld := ""
		targetName := strings.TrimSpace(arg1)
		if strings.TrimSpace(arg2) != "" {
			targetWorld = targetName
			targetName = strings.TrimSpace(arg2)
		}
		if targetName == "" {
			return ""
		}
		for _, entry := range ec.Entries {
			if targetWorld != "" && entry.World != "" && !strings.EqualFold(entry.World, targetWorld) {
				continue
			}
			uidStr := fmt.Sprint(entry.UID)
			if strings.EqualFold(strings.TrimSpace(entry.Comment), targetName) || uidStr == targetName {
				ec.wiCallDepth++
				rendered := ec.Eval(entry.Content)
				ec.wiCallDepth--
				return rendered
			}
		}
		return ""
	})

	_ = ctxObj.Set("__hostSubstMacros", func(text string) string {
		env := &macros.Env{
			UserName:        user,
			CharName:        char,
			ChatID:          ec.ChatID,
			Vars:            ec.Vars,
			GlobalVars:      ec.GlobalVars,
			LastUserMessage: ec.LastUserMessage,
			LastCharMessage: ec.LastCharMessage,
		}
		res := macros.SubstituteParams(text, env)
		if env.VarsChanged {
			ec.VarsChanged = true
		}
		return res
	})

	_ = ctxObj.Set("__hostInjectPrompt", func(text, pos string, depth int, role string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		ec.Injected = append(ec.Injected, InjectedPrompt{
			Content:  text,
			Position: pos,
			Depth:    depth,
			Role:     role,
		})
	})

	_ = ctxObj.Set("__hostMarkVarsDirty", func() {
		ec.VarsChanged = true
	})
	_ = ctxObj.Set("__hostHasMessagePage", ec.MessagePage != nil)
	if ec.MessagePage != nil {
		messagePage := ec.MessagePage
		_ = ctxObj.Set("__hostReadMessagePage", func(index int) string {
			page, ok := messagePage(index)
			if !ok {
				return ""
			}
			cloned := deepCloneMap(page)
			if cloned == nil {
				if page != nil {
					return ""
				}
				cloned = make(map[string]any)
			}
			b, err := json.Marshal(cloned)
			if err != nil {
				return ""
			}
			return string(b)
		})
	}

	_ = ctxObj.Set("__hostGetChatMessage", func(idx int, roleFilter string) string {
		if roleFilter == "" {
			i := idx
			if i < 0 {
				i = len(ec.Messages) + i
			}
			if i < 0 || i >= len(ec.Messages) {
				return ""
			}
			return ec.Messages[i].Content
		}
		if idx >= 0 {
			seen := 0
			for _, m := range ec.Messages {
				if m.Role != roleFilter {
					continue
				}
				if seen == idx {
					return m.Content
				}
				seen++
			}
			return ""
		}
		target := -idx
		seen := 0
		for i := len(ec.Messages) - 1; i >= 0; i-- {
			if ec.Messages[i].Role != roleFilter {
				continue
			}
			seen++
			if seen == target {
				return ec.Messages[i].Content
			}
		}
		return ""
	})
	_ = ctxObj.Set("__hostGetChatMessagesJSON", func() string {
		if len(ec.Messages) == 0 {
			return "[]"
		}
		b, err := json.Marshal(ec.Messages)
		if err != nil {
			return "[]"
		}
		return string(b)
	})

	stateVal, err := pvm.evalFn(goja.Undefined(), ctxObj, vm.ToValue(clean))
	if err != nil || stateVal == nil || goja.IsNull(stateVal) || goja.IsUndefined(stateVal) {
		return stripFallbackEJSBlocks(clean)
	}
	stateObj := stateVal.ToObject(vm)
	if errVal := stateObj.Get("err"); errVal != nil && !goja.IsNull(errVal) && !goja.IsUndefined(errVal) && errVal.String() != "" {
		return stripFallbackEJSBlocks(clean)
	}
	settled := stateObj.Get("settled")
	if settled == nil || goja.IsNull(settled) || goja.IsUndefined(settled) {
		return ""
	}
	return strings.Trim(settled.String(), "\r\n")
}

func stripLeadingDecorators(content string) string {
	trimmed := strings.TrimPrefix(content, "\uFEFF")
	lines := strings.Split(trimmed, "\n")
	idx := 0
	for idx < len(lines) {
		t := strings.TrimSpace(lines[idx])
		if t == "" {
			idx++
			continue
		}
		if strings.HasPrefix(t, "@@") {
			idx++
			continue
		}
		break
	}
	if idx == 0 {
		return trimmed
	}
	return strings.Join(lines[idx:], "\n")
}

var reRawEJSTag = regexp.MustCompile(`(?s)<%[\s\S]*?%>`)

func stripFallbackEJSBlocks(s string) string {
	return strings.TrimSpace(reRawEJSTag.ReplaceAllString(s, ""))
}

// ApplyUpdateVariables executes MVU <UpdateVariable> / <UpdateVariables> JS blocks safely via lodash `_`,
// mutates session vars, and returns (cleanedAssistantText, updatedVars, didMutate).
func ApplyUpdateVariables(assistantText string, vars map[string]any) (string, map[string]any, bool) {
	matches := reUpdateVarBlock.FindAllStringSubmatch(assistantText, -1)
	if len(matches) == 0 {
		return assistantText, vars, false
	}

	cloned := deepCloneMap(vars)
	if cloned == nil {
		cloned = make(map[string]any)
	}

	pvm, err := acquireVM()
	if err != nil {
		return assistantText, vars, false
	}
	vm := pvm.vm

	var interrupted atomic.Bool
	timer := time.AfterFunc(250*time.Millisecond, func() {
		interrupted.Store(true)
		vm.Interrupt("mvu update timeout")
	})
	defer func() {
		stopped := timer.Stop()
		if stopped && !interrupted.Load() {
			releaseVM(pvm)
		}
	}()

	mutated := false
	_ = vm.Set("__vars", cloned)
	_, _ = vm.RunString(`
		var stat_data = (__vars.stat_data && typeof __vars.stat_data === 'object') ? __vars.stat_data : __vars;
		function __normMvuPath(p) {
			p = String(p || '').trim();
			if (__vars.stat_data && p.indexOf('stat_data.') === 0) return p.slice(10);
			return p;
		}
		var __mvuOps = {
			set: function(a, b, c) {
				if (arguments.length >= 3 && typeof a === 'object' && a !== null) { _.set(a, b, c); return a; }
				var p = __normMvuPath(a);
				var val = (arguments.length >= 3) ? c : b;
				_.set(stat_data, p, val);
				return stat_data;
			},
			assign: function(p, keyOrObj, val) {
				var clean = __normMvuPath(p);
				var cur = clean ? _.get(stat_data, clean) : stat_data;
				if (arguments.length >= 3) {
					if (Array.isArray(cur)) cur.push(val);
					else if (cur && typeof cur === 'object') cur[keyOrObj] = val;
					else _.set(stat_data, clean ? (clean + '.' + keyOrObj) : keyOrObj, val);
				} else if (Array.isArray(cur)) {
					cur.push(keyOrObj);
				} else if (cur && typeof cur === 'object' && keyOrObj && typeof keyOrObj === 'object') {
					Object.assign(cur, keyOrObj);
				} else {
					_.set(stat_data, clean, keyOrObj);
				}
				return stat_data;
			},
			insert: function(p, k, v) {
				return __mvuOps.assign.apply(null, arguments);
			},
			unset: function(p) { _.unset(stat_data, __normMvuPath(p)); },
			remove: function(p, target) {
				var clean = __normMvuPath(p);
				if (arguments.length === 1) { _.unset(stat_data, clean); return; }
				var cur = _.get(stat_data, clean);
				if (Array.isArray(cur)) {
					var idx = typeof target === 'number' ? target : cur.indexOf(target);
					if (idx >= 0 && idx < cur.length) cur.splice(idx, 1);
				} else if (cur && typeof cur === 'object') {
					delete cur[target];
				}
			},
			add: function(p, delta) {
				var clean = __normMvuPath(p);
				var cur = _.get(stat_data, clean);
				var nCur = Number(cur || 0), nDelta = Number(delta);
				if (!isNaN(nCur) && !isNaN(nDelta)) _.set(stat_data, clean, nCur + nDelta);
				else if (Array.isArray(cur)) cur.push(delta);
				else _.set(stat_data, clean, String(cur || '') + String(delta));
			}
		};
		var mvuProxy = new Proxy(_, {
			get: function(target, prop) {
				if (Object.prototype.hasOwnProperty.call(__mvuOps, prop)) return __mvuOps[prop];
				return target[prop];
			}
		});
		var setVar = __mvuOps.set;
		var getVar = function(p) { return _.get(stat_data, __normMvuPath(p)); };
	`)

	for _, m := range matches {
		script := reHTMLComment.ReplaceAllString(m[1], "")
		script = stripDecoratorsAndFences(script)
		var jsLines []string
		for _, line := range strings.Split(script, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
				continue
			}
			// Route `_.set('主角.信用点', ...)` through MVU 2-arg/3-arg compatible proxy while keeping full lodash
			replaced := strings.ReplaceAll(trimmed, "_.", "mvuProxy.")
			if strings.Contains(replaced, "mvuProxy.") || strings.Contains(replaced, "setVar(") || strings.Contains(replaced, "stat_data") {
				jsLines = append(jsLines, replaced)
			}
		}
		if len(jsLines) == 0 {
			continue
		}
		if _, err := vm.RunString(strings.Join(jsLines, "\n")); err == nil {
			mutated = true
		}
	}

	cleaned := strings.TrimSpace(reUpdateVarBlock.ReplaceAllString(assistantText, ""))
	if !mutated {
		return cleaned, vars, false
	}
	return cleaned, cloned, true
}

func deepCloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}
