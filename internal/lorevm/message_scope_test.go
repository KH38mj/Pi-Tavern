package lorevm

import (
	"strings"
	"testing"
)

func TestEJSSetMessageVarAndExplicitMessageScopeWritesRejected(t *testing.T) {
	vars := map[string]any{
		"stat_data": map[string]any{
			"主角": map[string]any{
				"姓名": "千叶",
				"弹药": 45,
			},
		},
		"arr": []any{1, 2},
		"obj": map[string]any{"keep": "yes"},
	}
	globalVars := map[string]any{"g": "keep"}
	define := map[string]any{"d": "keep"}
	ec := &EvalContext{Vars: vars, GlobalVars: globalVars, Define: define}

	tpl := `<%
const attempts = [
  ['setMessageVar', () => setMessageVar('stat_data.主角.弹药', 99)],
  ['setMessageVar-new', () => setMessageVar('stat_data.主角.新增', 'leak')],
  ['scope-message', () => setvar('stat_data.主角.弹药', 100, { scope: 'message' })],
  ['scope-message-upper', () => setvar('sessionUpper', 1, { scope: ' Message ' })],
  ['type-message', () => setvar('sessionType', 1, { type: 'message' })],
  ['message-id', () => setvar('sessionMsgId', 1, { message_id: 0 })],
  ['swipe-index', () => setvar('sessionSwipe', 1, { scope: 'local', swipe_index: 1 })],
  ['delvar', () => delvar('stat_data.主角.弹药', { scope: 'message' })],
  ['incvar', () => incvar('stat_data.主角.弹药', { scope: 'message' })],
  ['decvar', () => decvar('arr.0', { scope: 'message' })],
  ['addvar-number', () => addvar('stat_data.主角.弹药', 5, { scope: 'message' })],
  ['addvar-array', () => addvar('arr', 3, { scope: 'message' })],
  ['insvar-array', () => insvar('arr', 9, undefined, { scope: 'message' })],
  ['insvar-object', () => insvar('obj', 'poison', 'x', { scope: 'message' })],
  ['setvar-array', () => setvar('arr', [9], { scope: 'message' })],
  ['array-opt-carrier', () => setvar('sessionArrayOpt', 1, Object.assign([], { scope: 'message' }))],
];
const out = [];
for (const [name, fn] of attempts) {
  try { fn(); out.push(name + ':NO_REJECT'); }
  catch (e) { out.push(name + ':' + String(e && e.message || e)); }
}
%><%- out.join('\n') %>`

	out := ec.Eval(tpl)
	for _, name := range []string{
		"setMessageVar", "setMessageVar-new", "scope-message", "scope-message-upper",
		"type-message", "message-id", "swipe-index", "delvar", "incvar", "decvar",
		"addvar-number", "addvar-array", "insvar-array", "insvar-object", "setvar-array",
		"array-opt-carrier",
	} {
		prefix := name + ":"
		line := ""
		for _, candidate := range strings.Split(out, "\n") {
			if strings.HasPrefix(candidate, prefix) {
				line = candidate
				break
			}
		}
		if line == "" {
			t.Fatalf("missing rejection result for %s in %q", name, out)
		}
		if strings.Contains(line, "NO_REJECT") || !strings.Contains(line, "不能直接修改剧情快照") {
			t.Fatalf("expected explicit message-write rejection for %s, got %q", name, line)
		}
	}

	invalidOut := ec.Eval(`<%_
const out = [];
for (const [name, fn] of [
  ['unknown-scope', () => setvar('sessionUnknownScope', 1, { scope: 'mesage' })],
  ['unknown-type', () => setvar('sessionUnknownType', 1, { type: 'typo' })],
  ['string-unknown', () => setvar('sessionUnknownString', 1, 'mesage')],
]) {
  try { fn(); out.push(name + ':NO_REJECT'); }
  catch (e) { out.push(name + ':' + String(e && e.message || e)); }
}
_%><%- out.join('\n') %>`)
	for _, name := range []string{"unknown-scope", "unknown-type", "string-unknown"} {
		line := ""
		for _, candidate := range strings.Split(invalidOut, "\n") {
			if strings.HasPrefix(candidate, name+":") {
				line = candidate
				break
			}
		}
		if line == "" || strings.Contains(line, "NO_REJECT") {
			t.Fatalf("expected explicit rejection for %s, got %q (all: %q)", name, line, invalidOut)
		}
	}

	sd := vars["stat_data"].(map[string]any)
	hero := sd["主角"].(map[string]any)
	if hero["弹药"] != 45 {
		t.Fatalf("message write mutated session stat_data: %#v", hero)
	}
	if _, leaked := hero["新增"]; leaked {
		t.Fatalf("setMessageVar leaked new field into session stat_data: %#v", hero)
	}
	arr := vars["arr"].([]any)
	if len(arr) != 2 || arr[0] != 1 || arr[1] != 2 {
		t.Fatalf("message-scope array write partially mutated session array: %#v", arr)
	}
	obj := vars["obj"].(map[string]any)
	if len(obj) != 1 || obj["keep"] != "yes" {
		t.Fatalf("message-scope insvar partially mutated session object: %#v", obj)
	}
	for _, leakedKey := range []string{"sessionUpper", "sessionType", "sessionMsgId", "sessionSwipe", "sessionUnknownScope", "sessionUnknownType", "sessionUnknownString", "sessionArrayOpt"} {
		if _, ok := vars[leakedKey]; ok {
			t.Fatalf("rejected option write leaked session key %s: %#v", leakedKey, vars)
		}
	}
	if ec.VarsChanged {
		t.Fatal("rejected message write must not mark session variables dirty")
	}
	if len(globalVars) != 1 || globalVars["g"] != "keep" {
		t.Fatalf("rejected message write touched global scope: %#v", globalVars)
	}
	if len(define) != 1 || define["d"] != "keep" {
		t.Fatalf("rejected message write touched cache scope: %#v", define)
	}
}

func TestEJSMessageScopeReadsAndAllowedScopesPreserved(t *testing.T) {
	vars := map[string]any{
		"stat_data": map[string]any{
			"主角": map[string]any{
				"弹药": 45,
			},
		},
	}
	ec := &EvalContext{Vars: vars, GlobalVars: map[string]any{"g": "keep"}, Define: map[string]any{}}

	readOut := ec.Eval(`<%= getMessageVar('stat_data.主角.弹药', 30) %>|<%= getvar('stat_data.主角.弹药', {scope:'message'}) %>|<%= getvar('stat_data.主角.弹药', {type:'message', message_id: 0}) %>|<%= String(getvar('', {scope:'message'}) === variables) %>`)
	if readOut != "45|45|45|true" {
		t.Fatalf("message-scope reads should keep existing behavior, got %q", readOut)
	}
	if ec.VarsChanged {
		t.Fatal("message-scope reads must not mark session variables dirty")
	}

	writeOut := ec.Eval(`<%
setvar('stat_data.主角.弹药', 50);
setLocalVar('localFlag', 'ok');
setGlobalVar('gFlag', 'gv');
setGlobalVar('g', 'changed');
setvar('gNum', 7, {scope:'global'});
setvar('cFlag', 'cv', {scope:'cache'});
define.direct = 'dv';
addvar('counter', 2);
insvar('bag', 'item', 1);
setvar('temp', 'x');
delvar('temp');
incvar('n');
incvar('n');
decvar('n');
%><%= getLocalVar('localFlag') %>|<%= getGlobalVar('gFlag') %>|<%= getvar('stat_data.主角.弹药') %>|<%= getvar('gNum', {scope:'global'}) %>|<%= getvar('cFlag', {scope:'cache'}) %>|<%= getvar('counter') %>|<%= getvar('bag.item') %>|<%= String(getvar('temp')) %>|<%= getvar('n') %>`)
	const want = "ok|gv|50|7|cv|2|1|undefined|1"
	if writeOut != want {
		t.Fatalf("allowed local/global/cache writes regressed: got %q want %q", writeOut, want)
	}
	if !ec.VarsChanged {
		t.Fatal("allowed local writes must still mark vars dirty")
	}
	if ec.GlobalVars["g"] != "changed" || ec.GlobalVars["gFlag"] != "gv" {
		t.Fatalf("global scope writes missing: %#v", ec.GlobalVars)
	}
	if ec.Define["cFlag"] != "cv" || ec.Define["direct"] != "dv" {
		t.Fatalf("cache scope writes missing: %#v", ec.Define)
	}
}

func TestEJSUncaughtMessageWriteRejectedWithoutMutation(t *testing.T) {
	vars := map[string]any{
		"stat_data": map[string]any{
			"主角": map[string]any{"弹药": 45},
		},
	}
	ec := &EvalContext{Vars: vars}
	out := ec.Eval("前<% setMessageVar('stat_data.主角.弹药', 1); %>后")
	if out != "前后" {
		t.Fatalf("unexpected fallback output for rejected EJS write: %q", out)
	}
	sd := vars["stat_data"].(map[string]any)
	hero := sd["主角"].(map[string]any)
	if hero["弹药"] != 45 {
		t.Fatalf("uncaught message write mutated session variables: %#v", hero)
	}
	if ec.VarsChanged {
		t.Fatal("uncaught rejected message write must not mark vars dirty")
	}
}
