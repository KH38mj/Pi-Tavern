// Contract tests for W2 getAllVariables merged view in sandbox-bridge.js.
// Runs with `node scripts/test-page-merge.mjs` in an in-memory host mock.
import assert from 'node:assert/strict';
import path from 'node:path';
import vm from 'node:vm';
import { TextEncoder } from 'node:util';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { makeBridge } = await import(pathToFileURL(path.join(staticDir, 'sandbox-bridge.js')).href);
const plain = value => JSON.parse(JSON.stringify(value));

function makeTurn(id, role, swipes, selected = 0) {
  const items = swipes.map(s => ({ content: s.content, postVarsJson: JSON.stringify(s.vars) }));
  const state = { swipeIndex: selected, swipes: items, postVarsJson: JSON.stringify(swipes[selected].vars) };
  return { id, role, content: swipes[selected].content, stateJson: JSON.stringify(state) };
}

function createHost(turns, vars, opts = {}) {
  const messages = [];
  const handlers = new Map();
  const parent = { postMessage(msg) { messages.push(structuredClone(msg)); } };
  const win = { parent, innerWidth: 800, addEventListener(t, fn) { if (!handlers.has(t)) handlers.set(t, []); handlers.get(t).push(fn); } };
  const document = {
    addEventListener() {}, documentElement: { style: { setProperty() {} } },
    head: { appendChild() {} }, body: null,
    createElement() { return { style: {}, appendChild() {}, setAttribute() {}, remove() {} }; }
  };
  const timer = (fn, ms) => { const t = setTimeout(fn, ms); t.unref?.(); return t; };
  let context;
  const clone = v => v === undefined ? undefined : vm.runInContext('(' + JSON.stringify(v) + ')', context);
  context = vm.createContext({ window: win, document, console, structuredClone: clone, TextEncoder, setTimeout: timer, clearTimeout });
  const meta = { user: 'User', char: 'Char', sessionId: 's1', viewportWidth: 800 };
  const bridgeOpts = { turns, isHost: true, iframeName: 'TH-script--global--s1', messageDocument: 'doc-1', messagePage: null, ...opts.bridge };
  const html = makeBridge(vars, {}, turns.length, meta, bridgeOpts);
  const code = html.slice(html.indexOf('<script>') + 8, html.lastIndexOf('</script>'));
  vm.runInContext(code, context);
  const deliver = data => { for (const fn of [...(handlers.get('message') || [])]) fn({ source: parent, data }); };
  const obj = v => vm.runInContext('(' + JSON.stringify(v) + ')', context);
  const run = src => vm.runInContext(src, context);
  return { win, messages, deliver, obj, run };
}
const lastWrite = host => [...host.messages].reverse().find(m => m.type === 'pi-tavern-page-write');
const ack = (host, msg, result) => host.deliver({ type: 'pi-tavern-ack', reqId: msg.reqId, result });
const chat = { stat_data: { hp: 1, base: true, tags: ['chat'], nested: { keep: 1, over: 'chat' } } };
const views = [
  { turnId: 1, slot: 0, revision: 2, value: { stat_data: { coins: 1, hp: 2, tags: ['a', 'b'], nested: { over: 't1', t1: true } } } },
  { turnId: 2, slot: 0, revision: 2, value: { stat_data: { coins: 999, wrong: 'A' } } },
  { turnId: 2, slot: 1, revision: 2, value: { stat_data: { coins: 3, current: false } } }
];
const turnsAB = () => [
  makeTurn(1, 'assistant', [{ content: 'old', vars: { stat_data: { coins: 50 } } }]),
  makeTurn(2, 'assistant', [
    { content: 'A', vars: { stat_data: { coins: 2, wrong: 'snap' } } },
    { content: 'B', vars: { stat_data: { coins: 4, current: 'snap' } } }
  ], 1)
];
const pageB = () => ({ turnId: 2, slot: 1, revision: 4, origin: 'stored', value: { stat_data: { coins: 7, current: true, nested: { over: 'page' } } } });

async function testMergedReadAndAckPriority() {
  const host = createHost(turnsAB(), chat, { bridge: { messagePage: pageB(), messageViews: views } });
  const before = host.messages.length;
  assert.deepEqual(plain(host.win.getAllVariables()), { stat_data: {
    hp: 2, base: true, tags: ['a', 'b'], coins: 7, current: true,
    nested: { keep: 1, over: 'page', t1: true }
  } }, 'chat copy + selected stored pages up to target, current page wins');
  assert.equal(host.messages.length, before, 'merged read posts nothing');
  assert.equal(JSON.stringify(host.win.getAllVariables()).includes('wrong'), false, 'unselected A and snapshots never leak');
  assert.deepEqual(plain(host.win.getAllVariables({ type: 'message' })), plain(pageB().value));
  assert.deepEqual(plain(host.win.getVariables()), plain(chat));
  assert.deepEqual(plain(host.win.getVariables({ type: 'chat' })), plain(chat));
  assert.equal(host.win.getvar('hp'), 1);
  assert.equal(host.win.getvar('coins', { type: 'message' }), 7);
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: 8, current: 'ack' } }), { type: 'message', refresh: 'none' });
  ack(host, lastWrite(host), { ok: true, operationId: 'op-a', revision: 5 });
  await pending;
  assert.deepEqual(plain(host.win.getAllVariables()), { stat_data: {
    hp: 2, base: true, tags: ['a', 'b'], coins: 8, current: 'ack',
    nested: { keep: 1, over: 't1', t1: true }
  } }, 'latest ack on current page wins over bound stored value');
  const view = host.win.getAllVariables();
  view.stat_data.tags.push('mut');
  view.stat_data.nested.keep = 99;
  view.stat_data.coins = -1;
  assert.deepEqual(plain(host.win.getAllVariables()).stat_data.tags, ['a', 'b']);
  assert.equal(host.win.getAllVariables().stat_data.nested.keep, 1);
  assert.equal(host.win.getAllVariables().stat_data.coins, 8);
  assert.deepEqual(plain(host.win.getVariables()), plain(chat));
  assert.deepEqual(plain(host.win.__ptVars), plain(chat));
  console.log('PASS merged read, A/B selection, ack priority and copy isolation');
}
async function testArraysEmptyPagesAndSnapshots() {
  const turns = [
    makeTurn(1, 'assistant', [{ content: 'empty', vars: { stat_data: { snapOne: true, coins: 1 } } }]),
    makeTurn(2, 'assistant', [{ content: 'missing', vars: { stat_data: { snapTwo: true } } }]),
    makeTurn(3, 'assistant', [{ content: 'target', vars: { stat_data: { snapThree: true } } }])
  ];
  const page = { turnId: 3, slot: 0, revision: 2, origin: 'stored', value: { stat_data: { arr: [9, 8] } } };
  const host = createHost(turns, { stat_data: { arr: [1, 2, 3], keep: 'chat' } }, {
    bridge: { messagePage: page, messageViews: [
      { turnId: 1, slot: 0, revision: 1, value: {} },
      { turnId: 3, slot: 0, revision: 1, value: { stat_data: { arr: [9, 8] } } }
    ] }
  });
  assert.deepEqual(plain(host.win.getAllVariables()), { stat_data: { arr: [9, 8], keep: 'chat' } },
    'arrays replace, empty stored page and missing page never resurrect snapshots');
  for (const origin of ['snapshot', 'missing']) {
    const two = [
      makeTurn(1, 'assistant', [{ content: 'a', vars: { stat_data: {} } }]),
      makeTurn(2, 'assistant', [{ content: 'x', vars: { stat_data: { snapOnly: true } } }])
    ];
    const frozen = createHost(two, { stat_data: { hp: 1 } }, { bridge: {
      messagePage: { turnId: 2, slot: 0, revision: 0, origin, value: { stat_data: { snapOnly: true } } },
      messageViews: [{ turnId: 1, slot: 0, revision: 2, value: { stat_data: { coins: 1 } } }]
    } });
    assert.deepEqual(plain(frozen.win.getAllVariables()), { stat_data: { hp: 1, coins: 1 } },
      origin + ' frozen page is not merged');
  }
  console.log('PASS array replacement, empty/missing pages and snapshot/missing origin exclusion');
}
function testUnauthorizedAndExpired() {
  const noPage = createHost(turnsAB(), chat, { bridge: { messagePage: null, messageViews: views } });
  assert.deepEqual(plain(noPage.win.getAllVariables()), plain(chat), 'no frozen page keeps chat copy');
  const nonHost = createHost(turnsAB(), chat, { bridge: { isHost: false, iframeName: 'TH-message--2--0', messagePage: pageB(), messageViews: views } });
  assert.deepEqual(plain(nonHost.win.getAllVariables()), plain(chat), 'non-script-host keeps chat copy');
  const host = createHost(turnsAB(), chat, { bridge: { messagePage: pageB(), messageViews: views } });
  assert.equal(host.win.getAllVariables().stat_data.coins, 7, 'authorized host merges');
  const slotA = turnsAB();
  slotA[1] = makeTurn(2, 'assistant', [
    { content: 'A', vars: { stat_data: { coins: 2 } } },
    { content: 'B', vars: { stat_data: { coins: 4 } } }
  ], 0);
  host.deliver({ type: 'pi-tavern-sync-vars', vars: chat, turns: slotA, msgCount: 2 });
  assert.deepEqual(plain(host.win.getAllVariables()), plain(chat), 'expired frozen page falls back to chat copy');
  host.deliver({ type: 'pi-tavern-sync-vars', vars: chat, turns: turnsAB(), msgCount: 2 });
  assert.deepEqual(plain(host.win.getAllVariables()), plain(chat), 'A->B->A does not revive merged view');
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), { stat_data: { coins: 4, current: 'snap' } }, 'revived page reads snapshot');
  console.log('PASS unauthorized and expired frozen page keep old read semantics');
}
function testPrototypeKeysSkipped() {
  const host = createHost(turnsAB(), { stat_data: { hp: 1 } }, { bridge: {
    messagePage: { turnId: 2, slot: 1, revision: 3, origin: 'stored', value: { stat_data: { coins: 5, prototype: { polluted: true } } } },
    messageViews: [
      { turnId: 1, slot: 0, revision: 2, value: { constructor: { prototype: { polluted: true } }, prototype: { x: 1 }, stat_data: { coins: 1, constructor: { prototype: { polluted: true } } } } },
      { turnId: 2, slot: 1, revision: 2, value: { stat_data: { coins: 2 } } }
    ]
  } });
  const merged = plain(host.win.getAllVariables());
  assert.deepEqual(merged, { stat_data: { hp: 1, coins: 5 } });
  assert.deepEqual(Object.keys(merged.stat_data).sort(), ['coins', 'hp']);
  assert.equal(host.run('({}).polluted === undefined'), true);
  console.log('PASS prototype/constructor keys are skipped in merged view');
}

await testMergedReadAndAckPriority();
await testArraysEmptyPagesAndSnapshots();
testUnauthorizedAndExpired();
testPrototypeKeysSkipped();
