// Contract tests for static MVU UpdateVariable command parsing.
// Runs with `node scripts/test-mvu-commands.mjs`; no browser, network or third-party code.
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { parseMvuCommands } from '../internal/webui/static/mvu-commands.js';

const block = body => '<UpdateVariable>\n' + body + '\n</UpdateVariable>';
const reject = (name, text, pattern) => assert.throws(() => parseMvuCommands(text), pattern, name);

assert.deepEqual(parseMvuCommands('普通正文 _.set("hp", 1); 不在块内'), []);
assert.deepEqual(parseMvuCommands(''), []);
assert.deepEqual(parseMvuCommands(block('// 只有注释\n/* 块注释 */')), []);
assert.deepEqual(parseMvuCommands('<UpdateVariable/>'), []);

const mixed = block(`// 事件结算
_.set('hp', 100, 80);//受击
_.add("mp", -20); // 消耗
_.assign('背包', {"剑": 1, "备注": "a,b(c)", ok: true, empty: null});
_.insert('队伍', ["甲", "乙"]);
_.delete('状态.中毒');
_.remove('物品', 0);`);
assert.deepEqual(parseMvuCommands(mixed), [
  { type: 'set', args: ['hp', 100, 80], reason: '受击' },
  { type: 'add', args: ['mp', -20], reason: '消耗' },
  { type: 'assign', args: ['背包', { 剑: 1, 备注: 'a,b(c)', ok: true, empty: null }], reason: '' },
  { type: 'assign', args: ['队伍', ['甲', '乙']], reason: '' },
  { type: 'delete', args: ['状态.中毒'], reason: '' },
  { type: 'delete', args: ['物品', 0], reason: '' }
]);

const multi = '开场\n<UpdateVariables>\n_.set(\'a\', \'x\\\'y\')\n_.add("b", 1.5e2)\n</UpdateVariables>\n正文 _.set(\'ignored\', 1);\n' +
  '<UpdateVariable>_.set("c", false); // 后续\n_.assign("d", {"k": [1, {"z": 2}]})</UpdateVariable>';
assert.deepEqual(parseMvuCommands(multi), [
  { type: 'set', args: ['a', "x'y"], reason: '' },
  { type: 'add', args: ['b', 150], reason: '' },
  { type: 'set', args: ['c', false], reason: '后续' },
  { type: 'assign', args: ['d', { k: [1, { z: 2 }] }], reason: '' }
]);

reject('malformed-missing-value', block("_.set('hp',);"), /MVU/);
reject('malformed-unclosed-call', block("_.set('hp', 1"), /MVU/);
reject('malformed-bad-string', block("_.set('hp, 1);"), /MVU/);
reject('injected-statement', block("_.set('hp', 1); alert(1);"), /MVU/);
reject('injected-assignment', block("_.set('hp', 1); globalThis.x = 1;"), /MVU/);
reject('injected-comma-expr', block("_.set('hp', 1), console.log(1);"), /MVU/);
reject('missing-separator', block("_.set('hp', 1) _.add('mp', 1);"), /MVU/);
reject('template-literal', block('_.set("hp", `${1}`);'), /MVU/);
reject('unknown-method', block("_.merge('hp', 1);"), /MVU/);
reject('non-string-path', block('_.set(123, 1);'), /MVU/);
reject('empty-path', block("_.set('', 1);"), /MVU/);
reject('dangerous-path-proto', block("_.set('__proto__.polluted', 1);"), /MVU/);
reject('dangerous-path-nested', block("_.set('a.constructor.prototype.x', 1);"), /MVU/);
reject('dangerous-path-bracket', block('_.set(\'a["__proto__"].x\', 1);'), /MVU/);
reject('dangerous-container-key', block('_.assign("a", {"__proto__": {"x": 1}});'), /MVU/);
reject('unclosed-block', '<UpdateVariable>\n_.add("hp", 1);', /MVU/);
reject('stray-closing-tag', '正文\n</UpdateVariable>', /MVU/);

const longLine = block("_.add('hp', 1);") + 'x'.repeat(262144);
reject('oversized-text', longLine, /256/);
reject('oversized-utf8', block("_.add('hp', 1);") + '汉'.repeat(90000), /256/);
const many = Array.from({ length: 129 }, (_, i) => `_.add('x', ${i});`).join('\n');
reject('too-many-commands', block(many), /128/);
const max = Array.from({ length: 128 }, (_, i) => `_.add('x', ${i});`).join('\n');
assert.equal(parseMvuCommands(block(max)).length, 128);

const source = parseMvuCommands.toString();
assert.ok(!/\b(?:eval|Function|import)\b/.test(source), 'parseMvuCommands.toString must stay self-contained');
const standalone = vm.runInNewContext('(' + source + ')', {});
assert.deepEqual(JSON.parse(JSON.stringify(standalone(block("_.add('coins', 5); // 奖励")))), [
  { type: 'add', args: ['coins', 5], reason: '奖励' }
]);
console.log('PASS mvu command parsing, rejection and standalone injection checks');
