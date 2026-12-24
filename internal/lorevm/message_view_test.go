package lorevm

import (
	"fmt"
	"strings"
	"testing"
)

func TestEJSMessagePageSelectorsUseCallback(t *testing.T) {
	msgs := []ChatMessageItem{
		{Role: "user", Content: "u0"},
		{Role: "assistant", Content: "a1"},
		{Role: "system", Content: "sys2"},
	}
	pages := map[int]map[string]any{
		0: {"stat_data": map[string]any{"主角": map[string]any{"弹药": 10}}, "meta": map[string]any{"tag": "p0"}},
		1: {"stat_data": map[string]any{"主角": map[string]any{"弹药": 11}}, "meta": map[string]any{"tag": "p1"}},
		2: {"stat_data": map[string]any{"主角": map[string]any{"弹药": 12}}, "meta": map[string]any{"tag": "p2"}},
	}
	var seen []int
	ec := &EvalContext{
		Vars:     map[string]any{"stat_data": map[string]any{"主角": map[string]any{"弹药": 45}}},
		Messages: msgs,
		MessagePage: func(index int) (map[string]any, bool) {
			seen = append(seen, index)
			p, ok := pages[index]
			return p, ok
		},
	}
	out := ec.Eval(`<%= getMessageVar('stat_data.主角.弹药', 30) %>|<%= getvar('stat_data.主角.弹药', {scope:'message'}) %>|<%= getvar('stat_data.主角.弹药', {type:'message', message_id: 0}) %>|<%= getvar('stat_data.主角.弹药', {scope:'message', message_id: -1}) %>|<%= getvar('stat_data.主角.弹药', {scope:'message', message_id: 'latest'}) %>|<%= getvar('stat_data.主角.弹药', {scope:'message', message_id: '1'}) %>|<%= getVariables({scope:'message', message_id: 0}).meta.tag %>|<%= getVariables({type:'message', message_id: -1}).meta.tag %>|<%= String(getVariables() === variables) %>|<%= getVariables({scope:'message',messageId:' latest '}).meta.tag %>|<%= getvar('meta.tag',{message_id:' latest ',messageId:'latest'}) %>`)
	want := "11|11|10|12|11|11|p0|p2|true|p1|p1"
	if out != want {
		t.Fatalf("unexpected message page reads: got %q want %q", out, want)
	}
	for _, idx := range seen {
		if idx < 0 || idx >= len(msgs) {
			t.Fatalf("callback received out-of-range index %d (seen %v)", idx, seen)
		}
	}
	if len(seen) == 0 {
		t.Fatal("MessagePage callback was not called")
	}
	if ec.VarsChanged {
		t.Fatal("message page reads must not mark session variables dirty")
	}
}

func TestEJSMessagePageMissingNoChatFallback(t *testing.T) {
	ec := &EvalContext{
		Vars: map[string]any{"stat_data": map[string]any{"主角": map[string]any{"弹药": 45}}},
		Messages: []ChatMessageItem{
			{Role: "assistant", Content: "a0"},
		},
		MessagePage: func(index int) (map[string]any, bool) { return nil, false },
	}
	out := ec.Eval(`<%= getvar('stat_data.主角.弹药', {scope:'message', defaults: 77}) %>|<%= getMessageVar('stat_data.主角.弹药', 30) %>|<%= JSON.stringify(getVariables({scope:'message'})) %>|<%= getvar('stat_data.主角.弹药') %>|<%= getvar('stat_data.主角.弹药', {scope:'message', message_id: 9, defaults:'D'}) %>|<%= getvar('stat_data.主角.弹药', {scope:'message', message_id: -2, defaults:'E'}) %>`)
	want := "77|30|{}|45|D|E"
	if out != want {
		t.Fatalf("missing page must return default/empty without chat fallback: got %q want %q", out, want)
	}
	empty := &EvalContext{
		Vars:        map[string]any{"x": 1},
		MessagePage: func(index int) (map[string]any, bool) { return nil, false },
	}
	emptyOut := empty.Eval(`<%= getMessageVar('x', 5) %>|<%= JSON.stringify(getVariables({scope:'message'})) %>|<%= getvar('x', {scope:'message', defaults: 'F'}) %>`)
	if emptyOut != "5|{}|F" {
		t.Fatalf("empty messages with callback must not fall back chat: %q", emptyOut)
	}
}

func TestEJSMessagePageDeepCopyAndWritesStillRejected(t *testing.T) {
	page := map[string]any{
		"stat_data": map[string]any{"主角": map[string]any{"弹药": 10}},
		"meta":      map[string]any{"tag": "orig"},
	}
	vars := map[string]any{"stat_data": map[string]any{"主角": map[string]any{"弹药": 45}}}
	ec := &EvalContext{
		Vars:     vars,
		Messages: []ChatMessageItem{{Role: "assistant", Content: "a0"}},
		MessagePage: func(index int) (map[string]any, bool) {
			if index != 0 {
				return nil, false
			}
			return page, true
		},
	}
	out := ec.Eval(`<%_
const whole = getVariables({scope:'message'});
whole.stat_data.主角.弹药 = 999;
whole.meta.tag = 'mutated';
whole.extra = 'dirty';
const nested = getvar('stat_data', {scope:'message'});
nested.主角.弹药 = 888;
_%><%= getMessageVar('stat_data.主角.弹药', -1) %>|<%= getVariables({scope:'message'}).meta.tag %>|<%= String(getVariables({scope:'message'}).extra) %>|<%= getvar('stat_data.主角.弹药') %>`)
	if out != "10|orig|undefined|45" {
		t.Fatalf("message page reads must return independent deep copies: got %q", out)
	}
	if page["stat_data"].(map[string]any)["主角"].(map[string]any)["弹药"] != 10 {
		t.Fatalf("script mutation polluted host page: %#v", page)
	}
	if _, leaked := page["extra"]; leaked || page["meta"].(map[string]any)["tag"] != "orig" {
		t.Fatalf("script mutation polluted host page root: %#v", page)
	}
	if vars["stat_data"].(map[string]any)["主角"].(map[string]any)["弹药"] != 45 {
		t.Fatalf("message read mutation polluted chat vars: %#v", vars)
	}
	if ec.VarsChanged {
		t.Fatal("reads and rejected writes must not mark vars dirty")
	}

	writeOut := ec.Eval(`<%_
const out = [];
for (const [name, fn] of [
  ['setMessageVar', () => setMessageVar('stat_data.主角.弹药', 1)],
  ['scope-message', () => setvar('stat_data.主角.弹药', 2, {scope:'message', message_id: 0})],
  ['message-id', () => setvar('x', 3, {message_id: 0})],
  ['delvar', () => delvar('stat_data.主角.弹药', {scope:'message'})],
]) {
  try { fn(); out.push(name + ':NO_REJECT'); }
  catch (e) { out.push(name + ':' + String(e && e.message || e)); }
}
setvar('chatOnly', 7);
_%><%= out.join('|') %>|<%= getvar('chatOnly') %>`)
	if strings.Contains(writeOut, "NO_REJECT") || !strings.Contains(writeOut, "不能直接修改剧情快照") || !strings.HasSuffix(writeOut, "|7") {
		t.Fatalf("message writes must stay rejected while chat writes work: %q", writeOut)
	}
	if page["stat_data"].(map[string]any)["主角"].(map[string]any)["弹药"] != 10 {
		t.Fatalf("rejected message write modified host page: %#v", page)
	}
	if fmt.Sprint(vars["chatOnly"]) != "7" {
		t.Fatalf("legal chat write missing: %#v", vars)
	}
}

func TestEJSMessagePageRejectsConflictingOrMixedScopes(t *testing.T) {
	calls := 0
	ec := &EvalContext{
		Vars:       map[string]any{"x": 45},
		GlobalVars: map[string]any{"x": 46},
		Messages:   []ChatMessageItem{{Role: "assistant", Content: "a0"}},
		MessagePage: func(index int) (map[string]any, bool) {
			calls++
			return map[string]any{"x": 10}, true
		},
	}
	out := ec.Eval(`<%= getvar('x', {scope:'message', type:'chat', defaults:'D'}) %>|<%= getvar('x', {scope:'message', type:'local', defaults:'D'}) %>|<%= getvar('x', {scope:'message', type:'global', defaults:'D'}) %>|<%= getvar('x', {scope:'chat', type:'message', defaults:'D'}) %>|<%= getvar('x', {scope:'chat', message_id:0, defaults:'D'}) %>|<%= getvar('x', {scope:'global', message_id:0, defaults:'D'}) %>|<%= getvar('x', {scope:'local', message_id:0, defaults:'D'}) %>|<%= getvar('x', {type:'chat', message_id:0, defaults:'D'}) %>|<%= JSON.stringify(getVariables({scope:'chat', message_id:0})) %>|<%= JSON.stringify(getVariables({scope:'message', type:'global'})) %>|<%= getMessageVar('x', 'D', {scope:'chat'}) %>|<%= getMessageVar('x', 'D', {type:'global'}) %>|<%= getMessageVar('x', 'D', {scope:'message', type:'local'}) %>|<%= getMessageVar('x', 'D', {scope:'global', message_id:0}) %>`)
	want := strings.Repeat("D|", 7) + "D|{}|{}|D|D|D|D"
	if out != want {
		t.Fatalf("conflicting/mixed message reads must return default/empty: got %q want %q", out, want)
	}
	if calls != 0 {
		t.Fatalf("rejected message reads must not call frozen callback, calls=%d", calls)
	}
	if len(ec.GlobalVars) != 1 || ec.GlobalVars["x"] != 46 {
		t.Fatalf("rejected message reads must not touch global vars: %#v", ec.GlobalVars)
	}
}

func TestEJSMessagePageRejectsInconsistentIndexesAndSelectors(t *testing.T) {
	calls := 0
	ec := &EvalContext{
		Vars: map[string]any{"x": 45},
		Messages: []ChatMessageItem{
			{Role: "assistant", Content: "a0"},
			{Role: "assistant", Content: "a1"},
		},
		MessagePage: func(index int) (map[string]any, bool) {
			calls++
			return map[string]any{"x": 10 + index}, true
		},
	}
	out := ec.Eval(`<%= getvar('x', {scope:'message', message_id:0, messageId:1, defaults:'D'}) %>|<%= getvar('x', {message_id:0, messageId:'latest', defaults:'D'}) %>|<%= getvar('x', {swipe_id:0, defaults:'D'}) %>|<%= getvar('x', {message_id:0, swipe_id:0, defaults:'D'}) %>|<%= getvar('x', {message_id:0, swipe_index:0, defaults:'D'}) %>|<%= getvar('x', {message_id:0, candidate_id:'c1', defaults:'D'}) %>|<%= getvar('x', {turn_id:1, defaults:'D'}) %>|<%= JSON.stringify(getVariables({scope:'message', swipe_id:0})) %>|<%= getMessageVar('x', 'D', {swipe_id:0}) %>|<%= getMessageVar('x', 'D', {message_id:0, messageId:1}) %>`)
	want := strings.Repeat("D|", 6) + "D|{}|D|D"
	if out != want {
		t.Fatalf("inconsistent indexes and unsupported selectors must be rejected: got %q want %q", out, want)
	}
	if calls != 0 {
		t.Fatalf("rejected selectors must not call frozen callback, calls=%d", calls)
	}
	okOut := ec.Eval(`<%= getvar('x', {message_id:0, messageId:'0'}) %>|<%= getvar('x', {scope:'message', type:'message', message_id:'latest'}) %>|<%= getMessageVar('x', -1, {scope:'message', type:'message', message_id:1}) %>`)
	if okOut != "10|11|11" {
		t.Fatalf("consistent aliases must still read frozen page: got %q", okOut)
	}
	if calls != 3 {
		t.Fatalf("consistent reads should invoke callback once each, calls=%d", calls)
	}
}

func TestEJSMessagePageNoCallbackKeepsLegacyBehavior(t *testing.T) {
	vars := map[string]any{"x": 45}
	ec := &EvalContext{
		Vars:       vars,
		GlobalVars: map[string]any{"x": 46},
		Messages:   []ChatMessageItem{{Role: "assistant", Content: "a0"}},
	}
	out := ec.Eval(`<%= getvar('x', {scope:'message'}) %>|<%= getvar('x', {scope:'message', type:'chat'}) %>|<%= getvar('x', {scope:'chat', message_id:0}) %>|<%= getvar('x', {swipe_id:0}) %>|<%= getMessageVar('x', 30) %>|<%= getMessageVar('x', 30, {scope:'chat'}) %>|<%= String(getVariables({scope:'message'}) === variables) %>`)
	want := "45|45|45|45|45|45|true"
	if out != want {
		t.Fatalf("no-callback legacy message reads regressed: got %q want %q", out, want)
	}
	if ec.VarsChanged {
		t.Fatal("legacy message reads must not mark vars dirty")
	}
	if vars["x"] != 45 || ec.GlobalVars["x"] != 46 {
		t.Fatalf("legacy reads mutated variables: %#v %#v", vars, ec.GlobalVars)
	}
}
