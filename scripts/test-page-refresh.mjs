// Contract tests for host-authorized message-page refresh in sandbox-bridge.js.
// Runs with `node scripts/test-page-refresh.mjs` in an in-memory host mock.
import assert from 'node:assert/strict';
import path from 'node:path';
import vm from 'node:vm';
import { TextEncoder } from 'node:util';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { makeBridge } = await import(pathToFileURL(path.join(staticDir, 'sandbox-bridge.js')).href);
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
const plain = value => JSON.parse(JSON.stringify(value));

function makeTurn(id, role, swipes, selected = 0) {
  const items = swipes.map(s => ({ content: s.content, postVarsJson: JSON.stringify(s.vars) }));
  const state = { swipeIndex: selected, swipes: items, postVarsJson: JSON.stringify(swipes[selected].vars) };
  return { id, role, content: swipes[selected].content, stateJson: JSON.stringify(state) };
}

function createHost(turns, messagePage, opts = {}) {
  const messages = [];
  const handlers = new Map();
  const parent = { postMessage(msg) { messages.push(structuredClone(msg)); } };
  const onWindow = (type, fn) => { if (!handlers.has(type)) handlers.set(type, []); handlers.get(type).push(fn); };
  const win = { parent, innerWidth: 800, addEventListener: onWindow };
  const document = {
    addEventListener() {}, documentElement: { style: { setProperty() {} } },
    head: { appendChild() {} }, body: null,
    createElement() { return { style: {}, appendChild() {}, setAttribute() {}, remove() {} }; }
  };
  const timer = (fn, ms) => { const t = setTimeout(fn, ms); t.unref?.(); return t; };
  let context;
  const clone = value => value === undefined ? undefined : vm.runInContext('(' + JSON.stringify(value) + ')', context);
  context = vm.createContext({
    window: win, document, console, structuredClone: clone, TextEncoder,
    setTimeout: timer, clearTimeout
  });
  const meta = { user: 'User', char: 'Char', sessionId: 's1', viewportWidth: 800 };
  const bridgeOpts = {
    turns, isHost: true, iframeName: 'TH-script--global--s1',
    messageDocument: 'doc-1', messagePage, ...opts.bridge
  };
  const html = makeBridge(opts.vars || { stat_data: { hp: 1 } }, {}, turns.length, meta, bridgeOpts);
  const code = html.slice(html.indexOf('<script>') + 8, html.lastIndexOf('</script>'));
  vm.runInContext(code, context);
  const deliver = data => {
    for (const fn of [...(handlers.get('message') || [])]) fn({ source: parent, data });
  };
  const obj = value => vm.runInContext('(' + JSON.stringify(value) + ')', context);
  return { win, messages, deliver, obj };
}

const lastWrite = host => [...host.messages].reverse().find(m => m.type === 'pi-tavern-page-write');
const refreshMessages = host => host.messages.filter(m => m.type === 'pi-tavern-page-refresh');
const ack = (host, msg, result) => host.deliver({ type: 'pi-tavern-ack', reqId: msg.reqId, result });

const pageValue = { stat_data: { coins: 7 } };
const baseTurns = () => [
  makeTurn(1, 'assistant', [{ content: 'old', vars: { stat_data: { coins: 1 } } }]),
  makeTurn(2, 'assistant', [
    { content: 'slot0', vars: { stat_data: { coins: 2 } } },
    { content: 'slot1', vars: { stat_data: { coins: 3 } } }
  ], 1)
];
const storedPage = (patch = {}) => ({ turnId: 2, slot: 1, revision: 3, origin: 'stored', value: pageValue, ...patch });
async function testRefreshPoliciesAndAckOrder() {
  const host = createHost(baseTurns(), storedPage());
  const events = [];
  host.win.eventOn('message_state_committed', p => events.push({ ...p }));
  const chatBefore = JSON.stringify(host.win.__ptVars);
  const doWrite = (opts, value) => {
    const before = lastWrite(host);
    const pending = host.win.replaceVariables(host.obj(value), opts);
    assert.ok(pending && typeof pending.then === 'function', 'message write is asynchronous');
    const msg = lastWrite(host);
    assert.notEqual(msg, before, 'write request is posted');
    return { pending, msg };
  };
  // Default refresh is affected; copy, event and refresh notification wait for ack.
  const first = doWrite({ type: 'message' }, { stat_data: { coins: 8 } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), pageValue, 'copy stays old before ack');
  assert.equal(events.length, 0, 'no event before ack');
  assert.equal(refreshMessages(host).length, 0, 'no refresh before ack');
  assert.equal(first.msg.type, 'pi-tavern-page-write');
  assert.equal(first.msg.documentId, 'doc-1');
  assert.equal(first.msg.turnId, 2);
  assert.equal(first.msg.slot, 1);
  assert.equal(first.msg.baseRevision, 3);
  assert.equal(first.msg.action, 'message.replace');
  ack(host, first.msg, { ok: true, operationId: 'op-1', revision: 4 });
  const copied = await first.pending;
  assert.deepEqual(plain(copied), { stat_data: { coins: 8 } });
  copied.stat_data.coins = 999;
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), { stat_data: { coins: 8 } }, 'returned copy is isolated');
  assert.deepEqual(events, [{ turnId: 2, slot: 1, revision: 4, operationId: 'op-1', action: 'message.replace', refresh: 'affected' }]);
  const notify = refreshMessages(host);
  assert.equal(notify.length, 1);
  assert.deepEqual(notify[0], {
    type: 'pi-tavern-page-refresh', documentId: 'doc-1', operationId: 'op-1', refresh: 'affected', turnId: 2
  });
  assert.deepEqual(Object.keys(notify[0]).sort(), ['documentId', 'operationId', 'refresh', 'turnId', 'type']);
  assert.equal(JSON.stringify(host.win.__ptVars), chatBefore, 'chat vars are untouched');
  // MVU write with refresh none updates copy/event but asks host not to redraw.
  const mvu = host.win.Mvu.replaceMvuData(host.obj({ stat_data: { coins: 9 } }), { type: 'message', refresh: 'none' });
  const mvuMsg = lastWrite(host);
  ack(host, mvuMsg, { ok: true, operationId: 'op-2', revision: 5 });
  await mvu;
  assert.deepEqual(plain(host.win.Mvu.getMvuData({ type: 'message' })), { stat_data: { coins: 9 } });
  assert.equal(events.at(-1).refresh, 'none');
  assert.deepEqual(refreshMessages(host)[1], {
    type: 'pi-tavern-page-refresh', documentId: 'doc-1', operationId: 'op-2', refresh: 'none', turnId: 2
  });
  // updateVariablesWith with refresh all updates copy, event and notification.
  const upd = host.win.updateVariablesWith(v => { v.stat_data.coins = 10; return v; }, { type: 'message', refresh: 'all' });
  await flush();
  const updMsg = lastWrite(host);
  ack(host, updMsg, { ok: true, operationId: 'op-3', revision: 6 });
  await upd;
  assert.equal(host.win.getvar('coins', { type: 'message' }), 10);
  assert.equal(events.at(-1).refresh, 'all');
  assert.equal(refreshMessages(host).length, 3);
  assert.equal(refreshMessages(host)[2].refresh, 'all');
  assert.equal(JSON.stringify(host.win.__ptVars), chatBefore, 'chat vars remain untouched after MVU writes');
  console.log('PASS refresh none/affected/all, ack ordering, event and copy');
}
async function testRejectionsAndOriginalPolicy() {
  // Invalid refresh values reject before any host write.
  const host = createHost(baseTurns(), storedPage());
  for (const refresh of ['bogus', '', 1, true]) {
    const count = host.messages.length;
    await assert.rejects(async () => host.win.replaceVariables(host.obj({ stat_data: { coins: 0 } }), { type: 'message', refresh }), /作用域|索引/);
    await assert.rejects(async () => host.win.Mvu.replaceMvuData(host.obj({ stat_data: { coins: 0 } }), { type: 'message', refresh }), /作用域|索引/);
    await assert.rejects(async () => host.win.updateVariablesWith(v => v, { type: 'message', refresh }), /作用域|索引/);
    assert.equal(host.messages.length, count, 'invalid refresh posts nothing');
  }
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), pageValue);
  // Original rejection policy without host authorization stays intact.
  const readOnlyHost = createHost(baseTurns(), null);
  assert.throws(() => readOnlyHost.win.replaceVariables(readOnlyHost.obj({ a: 1 }), { type: 'message' }), /只读/);
  assert.throws(() => readOnlyHost.win.Mvu.replaceMvuData(readOnlyHost.obj({ a: 1 }), { type: 'message' }), /只读/);
  assert.throws(() => readOnlyHost.win.insertOrAssignVariables({ a: 1 }, { type: 'message' }), /只读/);
  assert.throws(() => readOnlyHost.win.Mvu.replaceCurrentMvuData({ a: 1 }), /只读/);
  await assert.rejects(readOnlyHost.win.Mvu.parseMessage('<UpdateVariable/>'), /只读/);
  assert.equal(readOnlyHost.messages.length, 0);
  // Authorized pages reject old floors, non-selected candidates, invalid indexes and mixed scopes.
  for (const option of [
    { type: 'message', message_id: 0 },
    { type: 'message', message_id: 1, swipe_id: 0 },
    { type: 'message', swipe_id: 0 },
    { type: 'message', message_id: 99 },
    { type: 'message', message_id: 1.5 },
    { type: 'message', swipe_id: 5 },
    { type: 'message', swipe_id: 1, swipe_index: 0 },
    { type: 'message', swipe_index: 0 },
    { type: 'message', scope: 'chat' },
    { type: 'message', refresh: 'none', message_id: -2 }
  ]) {
    const count = host.messages.length;
    if (option.message_id === 1.5 || option.message_id === 99) {
      assert.throws(() => host.win.getVariables(option), /超出/);
    }
    await assert.rejects(async () => host.win.replaceVariables(host.obj({ stat_data: { coins: 0 } }), option));
    assert.equal(host.messages.length, count, 'rejected target posts nothing');
  }
  await assert.rejects(async () => host.win.replaceVariables(host.obj({ a: 1 }), { type: 'message', initialize: true }), /不能重复初始化/);
  assert.equal(lastWrite(host), undefined, 'no write request leaked for rejected calls');
  // Host-supplied page metadata with invalid indexes must not be normalized into a valid page.
  for (const badPage of [
    { turnId: 2, slot: '', revision: 0, origin: 'stored', value: {} },
    { turnId: 2, slot: 0, revision: null, origin: 'stored', value: {} },
    { turnId: 2, slot: 0, revision: 0, origin: 'stored', value: 'x' }
  ]) {
    const badTurns = [makeTurn(2, 'assistant', [{ content: 's0', vars: { a: 1 } }], 0)];
    const bad = createHost(badTurns, badPage);
    assert.throws(() => bad.win.replaceVariables(bad.obj({ a: 2 }), { type: 'message' }), /只读/);
    assert.equal(bad.messages.length, 0);
  }
  console.log('PASS invalid refresh/target/scope/config rejections and original read-only policy');
}
async function testLateAckAndRemoteSync() {
  // Sync away to another turn, then ack the old write late: it must be discarded.
  const host = createHost(baseTurns(), storedPage());
  const events = [];
  host.win.eventOn('message_state_committed', p => events.push({ ...p }));
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: 50 } }), { type: 'message' });
  const write = lastWrite(host);
  const moved = [...baseTurns(), makeTurn(3, 'assistant', [{ content: 'new', vars: { stat_data: { coins: 60 } } }])];
  host.deliver({ type: 'pi-tavern-sync-vars', vars: { stat_data: { scene: 'moved' } }, turns: moved, msgCount: 3 });
  ack(host, write, { ok: true, operationId: 'late-1', revision: 4 });
  await assert.rejects(pending, /迟到|切换|失效/);
  assert.equal(events.length, 0, 'late ack emits no event');
  assert.equal(refreshMessages(host).length, 0, 'late ack sends no refresh');
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), { stat_data: { coins: 60 } }, 'new latest page is read');
  assert.throws(() => host.win.replaceVariables(host.obj({ a: 1 }), { type: 'message' }), /只读/, 'stale page authorization is revoked');
  assert.equal(lastWrite(host), write, 'no new write after revoked page');

  // A -> B -> A revival: switching selection away and back must not resurrect stale ack.
  const revival = createHost(baseTurns(), storedPage());
  const revEvents = [];
  revival.win.eventOn('message_state_committed', p => revEvents.push({ ...p }));
  const revPending = revival.win.replaceVariables(revival.obj({ stat_data: { coins: 51 } }), { type: 'message' });
  const revWrite = lastWrite(revival);
  const swipe0 = [
    makeTurn(1, 'assistant', [{ content: 'old', vars: { stat_data: { coins: 1 } } }]),
    makeTurn(2, 'assistant', [
      { content: 'slot0', vars: { stat_data: { coins: 2 } } },
      { content: 'slot1', vars: { stat_data: { coins: 3 } } }
    ], 0)
  ];
  revival.deliver({ type: 'pi-tavern-sync-vars', vars: {}, turns: swipe0, msgCount: 2 });
  revival.deliver({ type: 'pi-tavern-sync-vars', vars: {}, turns: baseTurns(), msgCount: 2 });
  assert.throws(() => revival.win.replaceVariables(revival.obj({ a: 1 }), { type: 'message' }), /只读/);
  ack(revival, revWrite, { ok: true, operationId: 'revive', revision: 4 });
  await assert.rejects(revPending, /迟到|切换|失效/);
  assert.equal(revEvents.length, 0);
  assert.equal(refreshMessages(revival).length, 0);
  assert.deepEqual(plain(revival.win.getVariables({ type: 'message' })), { stat_data: { coins: 3 } }, 'revived turn reads snapshot, not stale page');

  // Malformed or stale host acks never update copy/event/refresh.
  const strict = createHost(baseTurns(), storedPage());
  for (const result of [null, { ok: false, revision: 4 }, { ok: true, revision: 4 }, { ok: true, operationId: 'x', revision: 5 }, { ok: true, operationId: '', revision: 4 }]) {
    const p = strict.win.replaceVariables(strict.obj({ stat_data: { coins: 70 } }), { type: 'message', refresh: 'all' });
    const req = lastWrite(strict);
    ack(strict, req, result);
    await assert.rejects(p, /未获宿主确认/);
  }
  assert.deepEqual(plain(strict.win.getVariables({ type: 'message' })), pageValue);
  assert.equal(refreshMessages(strict).length, 0);
  console.log('PASS remote late targets, A->B->A revival and malformed ack rejection');
}

async function testScopeAndCopyIsolation() {
  const host = createHost(baseTurns(), storedPage());
  // Reads stay per-target: old floor snapshot, selected latest page, chat vars.
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: 0 })), { stat_data: { coins: 1 } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: 1, swipe_id: 0 })), { stat_data: { coins: 2 } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), pageValue);
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: '-2' })), { stat_data: { coins: 1 } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: '-1' })), pageValue);
  assert.deepEqual(plain(host.win.getVariables()), { stat_data: { hp: 1 } });
  assert.throws(() => host.win.getVariables({ type: 'message', swipe_id: 1, swipe_index: 0 }), /作用域|索引/);
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: 88 } }), { type: 'message', refresh: 'none' });
  ack(host, lastWrite(host), { ok: true, operationId: 'copy-1', revision: 4 });
  await pending;
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: 0 })), { stat_data: { coins: 1 } }, 'old floor untouched');
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: 1, swipe_id: 0 })), { stat_data: { coins: 2 } }, 'other candidate untouched');
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), { stat_data: { coins: 88 } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message', message_id: 'latest' })), { stat_data: { coins: 88 } });
  assert.equal(host.win.getvar('coins', { type: 'message' }), 88);
  assert.equal(host.win.Mvu.getMvuVariable('coins', { type: 'message' }), 88);
  assert.deepEqual(plain(host.win.__ptVars), { stat_data: { hp: 1 } }, 'chat variables isolated');
  const listed = host.win.getChatMessages();
  assert.deepEqual(plain(listed.at(-1).data), { stat_data: { coins: 88 } });
  assert.deepEqual(plain(listed[0].data), { stat_data: { coins: 1 } });
  console.log('PASS read/write scope, candidate isolation and copy boundaries');
}

await testRefreshPoliciesAndAckOrder();
await testRejectionsAndOriginalPolicy();
await testLateAckAndRemoteSync();
await testScopeAndCopyIsolation();
// __APPEND_TESTS__

{
  const history = [{turnId:1,slot:0,revision:4,value:{}},
    {turnId:2,slot:0,revision:2,value:{stat_data:{coins:118}}}];
  const h=createHost(baseTurns(),storedPage(),{bridge:{messageViews:history}});
  const read=(message_id,swipe_id)=>plain(h.win.getVariables({type:'message',message_id,swipe_id}));
  assert.deepEqual(read(0,0),{},'stored empty page must not fall through to root');
  assert.equal(read(1,0).stat_data.coins,118);
  assert.equal(h.win.Mvu.getMvuVariable('coins',{type:'message',message_id:-1,swipe_id:0}),118);
  const pages=h.win.getChatMessages(1,{include_swipes:true})[0];
  assert.deepEqual(plain(pages.swipes_data),[history[1].value,pageValue]);
  pages.variables[0].stat_data.coins=0;pages.swipes_data[0].stat_data.coins=1;
  assert.equal(read(1,0).stat_data.coins,118);
  const h2=createHost(baseTurns(),null,{bridge:{messageViews:history}});
  assert.equal(h2.win.getvar('coins',{message_id:0}),1,'unbound frame cannot see projection');
  console.log('PASS stored historical empty, non-selected candidate, copies and unbound frame');
}

{
  const turns = [...baseTurns(), makeTurn(3, 'system', [{content: 'notice', vars: {systemOnly: true}}])];
  const host = createHost(turns, storedPage());
  const read = message_id => plain(host.win.getVariables({type: 'message', message_id}));
  assert.deepEqual(read(), pageValue);
  assert.deepEqual(read('latest'), pageValue);
  assert.deepEqual(read(-1), {systemOnly: true});
  await assert.rejects(host.win.replaceVariables(host.obj({}), {type: "message", message_id: -1}), /非系统/);
  assert.equal(lastWrite(host), undefined);
  console.log('PASS latest skips trailing system; -1 reads it but cannot write it');
}
