// Contract tests for mvu-apply.js: MVU commands mutate data in place and derive
// legacy display_data / delta_data leaves. Synthetic data only.
// Runs with `node scripts/test-mvu-apply.mjs`.
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { applyMvuCommand } from '../internal/webui/static/mvu-apply.js';

const fresh = () => {
  const stat_data = {
    hp: [100, '体力'],
    player: { name: 'A', mp: [20, '法力'], bag: [{ id: 'x' }, { id: 'y' }] },
    flags: { seen: false }
  };
  const old = JSON.parse(JSON.stringify(stat_data));
  return { stat_data, display_data: old, delta_data: {} };
};
const run = (data, type, args, reason = '') => applyMvuCommand(data, { type, args, reason });
const rejects = fn => assert.throws(fn, /invalid|forbidden|dangerous/i);

// set keeps [value, description], returns leaf values and derives both leaves.
{
  const data = fresh();
  const r = run(data, 'set', ['hp', 80], '受击');
  assert.deepEqual(r, { path: 'hp', oldValue: 100, newValue: 80 });
  assert.deepEqual(data.stat_data.hp, [80, '体力']);
  assert.equal(data.display_data.hp, '100->80 (受击)');
  assert.equal(data.delta_data.hp, '100->80 (受击)');
}
// Three-arg set, stat_data. prefix normalized, missing reason keeps trailing space.
{
  const data = fresh();
  const r = run(data, 'set', ['stat_data.hp', 100, 80]);
  assert.deepEqual(r, { path: 'hp', oldValue: 100, newValue: 80 });
  assert.deepEqual(data.stat_data.hp, [80, '体力']);
  assert.equal(data.display_data.hp, '100->80 ');
  assert.equal(data.delta_data.hp, '100->80 ');
}
// Same value still derives.
{
  const data = fresh();
  run(data, 'set', ['hp', 100]);
  assert.equal(data.delta_data.hp, '100->100 ');
}
// add is numeric, unwraps description, supports nested paths and negative deltas.
{
  const data = fresh();
  const r = run(data, 'add', ['player.mp', -5], '施法');
  assert.deepEqual(r, { path: 'player.mp', oldValue: 20, newValue: 15 });
  assert.deepEqual(data.stat_data.player.mp, [15, '法力']);
  assert.equal(data.display_data.player.mp, '20->15 (施法)');
  assert.equal(data.delta_data.player.mp, '20->15 (施法)');
}
// Nested objects and arrays add/delete by path; arrays splice deleted indexes.
{
  const data = fresh();
  run(data, 'set', ['player.bag.1.id', 'z'], '换');
  assert.equal(data.stat_data.player.bag[1].id, 'z');
  assert.equal(data.delta_data.player.bag[1].id, 'y->z (换)');
  const d = run(data, 'delete', ['player.bag.0'], '丢弃');
  assert.deepEqual(d, {path:'player.bag',oldValue:[{id:'x'},{id:'z'}],newValue:[{id:'z'}]});
  assert.equal(data.stat_data.player.bag.length, 1);
  assert.equal(data.stat_data.player.bag[0].id, 'z');
  assert.equal(data.delta_data.player.bag[0],null);
  assert.equal(data.display_data.player.bag[0].id,'x');
  run(data, 'delete', ['flags.seen'], '忘记');
  assert.equal('seen' in data.stat_data.flags, false);
  assert.equal(data.delta_data.flags.seen, 'false->undefined (忘记)');
}
// assign merges objects, assigns key/index with value, and pushes to arrays.
{
  const data = fresh();
  const r = run(data, 'assign', ['flags', { seen: true, count: 2 }], '发现');
  assert.deepEqual(data.stat_data.flags, { seen: true, count: 2 });
  assert.deepEqual(r, { path: 'flags', oldValue: { seen: false }, newValue: { seen: true, count: 2 } });
  assert.equal(data.delta_data.flags, '{"seen":false}->{"seen":true,"count":2} (发现)');
  run(data, 'assign', ['player', 'name', 'B'], '改名');
  assert.equal(data.stat_data.player.name, 'B');
  assert.equal(data.delta_data.player.name, 'A->B (改名)');
  run(data, 'assign', ['player.bag', 1, { id: 'q' }], '替换');
  assert.equal(data.stat_data.player.bag[1].id, 'q');
  assert.equal(data.stat_data.player.bag[2].id,'y');
  assert.equal(data.delta_data.player.bag, `ASSIGNED {"id":"q"} into 'player.bag' at index 1 (替换)`);
  run(data, 'assign', ['player.bag', { id: 'r' }], '追加');
  assert.equal(data.stat_data.player.bag.length, 4);
  assert.equal(data.stat_data.player.bag[3].id, 'r');
}
// Match MagVarUpdate 008f155: -1 is JS splice(-1), '-' is actual append.
// Two-argument assign targets collections, even a two-string array.
{
  const data = fresh();
  data.stat_data.list = ['x','y'];
  run(data,'assign',['list',-1,'z']);
  assert.deepEqual(data.stat_data.list,['x','z','y']);
  run(data,'assign',['list','-','tail']);
  assert.deepEqual(data.stat_data.list,['x','z','y','tail']);
  data.stat_data.list = ['x','y'];
  run(data,'assign',['list','z']);
  assert.deepEqual(data.stat_data.list,['x','y','z']);
}
// Reject dangerous paths/keys, inherited properties, non-finite values, bad indexes.
{
  rejects(() => run(fresh(), 'set', ['__proto__.polluted', 1]));
  rejects(() => run(fresh(), 'set', ['player.__proto__.x', 1]));
  rejects(() => run(fresh(), 'set', ['player.constructor.x', 1]));
  rejects(() => run(fresh(), 'set', ['a.prototype', 1]));
  rejects(() => run(fresh(), 'assign', ['player', JSON.parse('{"__proto__":{"x":1}}')]));
  rejects(() => run(fresh(), 'assign', ['player', 'constructor', 1]));
  rejects(() => run(fresh(), 'set', ['toString', 1]));
  rejects(() => run(fresh(), 'set', ['player.hasOwnProperty.x', 1]));
  const inherited = fresh();
  inherited.stat_data.proto = Object.create({ secret: 1 });
  rejects(() => run(inherited, 'set', ['proto.secret', 2]));
  rejects(() => run(fresh(), 'set', ['hp', NaN]));
  rejects(() => run(fresh(), 'set', ['hp', Infinity]));
  rejects(() => run(fresh(), 'add', ['hp', Infinity]));
  rejects(() => run(fresh(), 'add', ['hp', '5']));
  rejects(() => run(fresh(), 'assign', ['flags', { n: NaN }]));
  rejects(() => run(fresh(), 'assign', ['player', 'name', -Infinity]));
  rejects(() => run(fresh(), 'set', ['player.bag.99.id', 'x']));
  rejects(() => run(fresh(), 'delete', ['player.bag.99']));
  rejects(() => run(fresh(), 'assign', ['player.bag', 10000, { id: 'z' }]));
  const appended=fresh();run(appended,'assign',['player.bag',99,{id:'z'}]);
  assert.equal(appended.stat_data.player.bag[2].id,'z');
  rejects(() => run(fresh(), 'set', ['player.bag.-1', 'x']));
  rejects(() => applyMvuCommand(fresh(), { type: 'merge', args: ['hp', 1], reason: '' }));
  rejects(() => applyMvuCommand(fresh(), { type: 'set', args: ['hp'], reason: '' }));
  assert.equal({}.polluted, undefined);
}
// Rejected commands leave data untouched.
{
  const data = fresh();
  const snap = JSON.stringify(data.stat_data);
  assert.throws(() => run(data, 'set', ['hp', NaN]));
  assert.equal(JSON.stringify(data.stat_data), snap);
  assert.deepEqual(data.delta_data, {});
}
// Function is self-contained when injected through toString() into srcdoc.
{
  const fn = vm.runInNewContext('(' + applyMvuCommand.toString() + ')', {});
  const data = fresh();
  const r = fn(data, { type: 'set', args: ['hp', 70], reason: '测试' });
  assert.deepEqual(JSON.parse(JSON.stringify(r)), { path: 'hp', oldValue: 100, newValue: 70 });
  assert.equal(data.delta_data.hp, '100->70 (测试)');
}
// Mutates stat_data in place (no replacement of the object).
{
  const data = fresh();
  const statRef = data.stat_data;
  run(data, 'set', ['flags.seen', true], '看');
  assert.equal(data.stat_data, statRef);
  assert.equal(data.stat_data.flags.seen, true);
  assert.equal(data.delta_data.flags.seen, 'false->true (看)');
}
console.log('mvu-apply tests: PASS');
