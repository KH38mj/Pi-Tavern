// Contract tests for message-scoped MVU/Zod schema validation in sandbox-bridge.js.
// Runs with `node scripts/test-mvu-schema.mjs` in an in-memory host mock.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { TextEncoder } from 'node:util';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { makeBridge } = await import(pathToFileURL(path.join(staticDir, 'sandbox-bridge.js')).href);
const zodCode = fs.readFileSync(path.join(staticDir, 'vendor/zod-yaml.min.js'), 'utf8');
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
const plain = value => JSON.parse(JSON.stringify(value));

function makeTurn(id, role, content, vars) {
  const state = { swipeIndex: 0, swipes: [{ content, postVarsJson: JSON.stringify(vars) }], postVarsJson: JSON.stringify(vars) };
  return { id, role, content, stateJson: JSON.stringify(state) };
}

function createHost(turns, messagePage) {
  const messages = [];
  const handlers = new Map();
  const parent = { postMessage(msg) { messages.push(structuredClone(msg)); } };
  const win = { parent, innerWidth: 800, addEventListener(type, fn) { if (!handlers.has(type)) handlers.set(type, []); handlers.get(type).push(fn); } };
  const document = { addEventListener() {}, documentElement: { style: { setProperty() {} } }, head: { appendChild() {} }, body: null, createElement() { return { style: {}, appendChild() {}, setAttribute() {}, remove() {} }; } };
  const timer = (fn, ms) => { const t = setTimeout(fn, ms); t.unref?.(); return t; };
  let context;
  const clone = value => value === undefined ? undefined : vm.runInContext('(' + JSON.stringify(value) + ')', context);
  context = vm.createContext({ window: win, document, console, structuredClone: clone, TextEncoder, setTimeout: timer, clearTimeout });
  vm.runInContext(zodCode, context);
  vm.runInContext('window.z = globalThis.z; window.YAML = globalThis.YAML;', context);
  const meta = { user: 'User', char: 'Char', sessionId: 's1', viewportWidth: 800 };
  const bridgeOpts = { turns, isHost: true, iframeName: 'TH-script--global--s1', messageDocument: 'doc-1', messagePage };
  const html = makeBridge({ stat_data: { hp: 1 } }, {}, turns.length, meta, bridgeOpts);
  vm.runInContext(html.slice(html.indexOf('<script>') + 8, html.lastIndexOf('</script>')), context);
  return {
    win, messages, eval: code => vm.runInContext(code, context), obj: value => clone(value),
    deliver(data) { for (const fn of [...(handlers.get('message') || [])]) fn({ source: parent, data }); }
  };
}

const pageValue = { stat_data: { coins: 7 } };
const baseTurns = () => [
  makeTurn(1, 'assistant', 'old', { stat_data: { coins: 1 } }),
  makeTurn(2, 'assistant', 'latest', { stat_data: { coins: 7 } })
];
const storedPage = (patch = {}) => ({ turnId: 2, slot: 0, revision: 3, origin: 'stored', value: pageValue, ...patch });
const writes = host => host.messages.filter(m => m.type === 'pi-tavern-page-write');
const lastWrite = host => writes(host).at(-1);
const ack = (host, msg, result) => host.deliver({ type: 'pi-tavern-ack', reqId: msg.reqId, result });
const track = host => {
  const events = [];
  host.win.eventOn('message_state_committed', p => events.push({ type: 'commit', ...p }));
  host.win.eventOn('mag_variable_update_ended', (after, before) => events.push({
    type: 'ended', after: plain(after), before: plain(before)
  }));
  return events;
};

{
  const host = createHost(baseTurns(), storedPage());
  const events = track(host);
  host.win.eventOn('mag_variable_update_ended', (after, before) => { after.stat_data.coins = 777; before.stat_data.coins = 666; });
  const schema = host.eval('window.z.object({ coins: window.z.coerce.number().int(), tag: window.z.string().default("ok") })');
  assert.equal(host.win.registerMvuSchema(schema), schema);
  assert.equal(host.win.Mvu.registerMvuSchema, host.win.registerMvuSchema);
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: '8' } }), { type: 'message', refresh: 'none' });
  assert.ok(pending && typeof pending.then === 'function');
  await flush();
  const msg = lastWrite(host);
  assert.ok(msg, 'normalized message write is posted after async schema validation');
  assert.deepEqual(JSON.parse(msg.valueJSON), { stat_data: { coins: 8, tag: 'ok' } });
  assert.equal(events.length, 0, 'no events before ack');
  ack(host, msg, { ok: true, operationId: 'op-1', revision: 4 });
  assert.deepEqual(plain(await pending), { stat_data: { coins: 8, tag: 'ok' } });
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), { stat_data: { coins: 8, tag: 'ok' } });
  assert.equal(events.length, 2);
  assert.equal(events[0].type, 'commit');
  assert.equal(events[0].operationId, 'op-1');
  assert.deepEqual(events[1], { type: 'ended', after: { stat_data: { coins: 8, tag: 'ok' } }, before: { stat_data: { coins: 7 } } });
  console.log('PASS Zod normalization, ack ordering and copy-bound MVU update event');
}

{
  const host = createHost(baseTurns(), storedPage());
  const schema = host.eval('window.z.object({ coins: window.z.coerce.number().int() })');
  assert.equal(host.win.Mvu.registerMvuSchema(schema), schema);
  const mvu = host.win.Mvu.replaceMvuData(host.obj({ stat_data: { coins: '9' } }), { type: 'message' });
  await flush();
  const mvuMsg = lastWrite(host);
  assert.deepEqual(JSON.parse(mvuMsg.valueJSON), { stat_data: { coins: 9 } });
  ack(host, mvuMsg, { ok: true, operationId: 'op-2', revision: 4 });
  assert.deepEqual(plain(await mvu), { stat_data: { coins: 9 } });
  const upd = host.win.updateVariablesWith(v => { v.stat_data.coins = '10'; return v; }, { type: 'message' });
  await flush();
  const updMsg = lastWrite(host);
  assert.deepEqual(JSON.parse(updMsg.valueJSON), { stat_data: { coins: 10 } });
  ack(host, updMsg, { ok: true, operationId: 'op-3', revision: 5 });
  assert.deepEqual(plain(await upd), { stat_data: { coins: 10 } });
  assert.equal(host.win.getvar('coins', { type: 'message' }), 10);
  console.log('PASS Mvu.replaceMvuData and updateVariablesWith message validation');
}

{
  const host = createHost(baseTurns(), storedPage());
  const schema = host.eval('window.z.object({ keep: window.z.number() })');
  assert.equal(host.win.registerVariableSchema(schema), true);
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 8 } }), { type: 'message' }), /schema/);
  assert.equal(writes(host).length, 0, 'vendor mvu_zod registration validates message writes');
  console.log('PASS registerVariableSchema vendor path');
}

{
  const host = createHost(baseTurns(), storedPage());
  const events = track(host);
  host.win.registerMvuSchema(host.eval('window.z.object({ coins: window.z.number() })'));
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 'bad' } }), { type: 'message' }), /schema/);
  assert.equal(writes(host).length, 0);
  assert.equal(events.length, 0);
  host.win.registerMvuSchema(host.eval('({ safeParseAsync() { throw new Error("boom"); } })'));
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 1 } }), { type: 'message' }), /schema/);
  host.win.registerMvuSchema(host.eval('({ safeParseAsync: async () => { throw new Error("boom"); } })'));
  await assert.rejects(host.win.Mvu.replaceMvuData(host.obj({ stat_data: { coins: 1 } }), { type: 'message' }), /schema/);
  assert.equal(writes(host).length, 0, 'schema failure or throw never posts a write');
  assert.equal(events.length, 0);
  assert.deepEqual(plain(host.win.getVariables({ type: 'message' })), pageValue);
  console.log('PASS schema failure, sync throw and async rejection leave page untouched');
}

{
  const host = createHost(baseTurns(), storedPage());
  const tricky = host.eval('(() => { const proto = {}; Object.defineProperty(proto, "safeParseAsync", { get() { window.__touched = true; return async () => ({ success: true, data: { coins: 1 } }); } }); return Object.create(proto); })()');
  host.win.registerMvuSchema(tricky);
  assert.equal(host.win.__touched, undefined, 'schema accessor getter is never invoked');
  assert.equal(host.win.__ptMvuSchema, undefined, 'accessor schema is not accepted');
  const withGetter = host.eval('(() => { const o = { stat_data: { coins: 1 } }; Object.defineProperty(o.stat_data, "coins", { get() { return 5; }, enumerable: true }); return o; })()');
  await assert.rejects(host.win.replaceVariables(withGetter, { type: 'message' }), /普通|可序列化/);
  assert.equal(writes(host).length, 0, 'getter input is rejected before posting');
  host.win.registerMvuSchema(host.eval('({ safeParseAsync() { const d = {}; Object.defineProperty(d, "coins", { get() { return 1; }, enumerable: true }); return Promise.resolve({ success: true, data: d }); } })'));
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 1 } }), { type: 'message' }), /普通|可序列化/);
  assert.equal(writes(host).length, 0, 'getter in schema output is rejected');
  host.win.registerMvuSchema(host.eval('({ safeParseAsync() { return Promise.resolve({ success: true, data: JSON.parse("{\\"__proto__\\":{\\"polluted\\":true},\\"coins\\":1}") }); } })'));
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 1 } }), { type: 'message' }), /普通|可序列化/);
  assert.equal({}.polluted, undefined);
  assert.equal(writes(host).length, 0, 'prototype keys in schema output are rejected');
  console.log('PASS getter and prototype hardening');
}

{
  const host = createHost(baseTurns(), storedPage());
  const events = track(host);
  host.win.registerMvuSchema(host.eval('({ safeParseAsync() { return new Promise((resolve, reject) => { window.__gate = { resolve, reject }; }); } })'));
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: 99 } }), { type: 'message' });
  const rejection = assert.rejects(pending, /版本|切换|失效/);
  await flush();
  assert.equal(writes(host).length, 0, 'no write while schema validation is pending');
  const moved = [...baseTurns(), makeTurn(3, 'assistant', 'new', { stat_data: { coins: 60 } })];
  host.deliver({ type: 'pi-tavern-sync-vars', vars: { stat_data: { hp: 1 } }, turns: moved, msgCount: 3 });
  host.win.__gate.resolve(host.obj({ success: true, data: { coins: 99 } }));
  await rejection;
  assert.equal(writes(host).length, 0, 'revocation during validation cancels the late write');
  assert.equal(events.length, 0, 'revoked validation emits no events');

  const revival = createHost(baseTurns(), storedPage());
  const revEvents = track(revival);
  revival.win.registerMvuSchema(revival.eval('({ safeParseAsync() { return new Promise(resolve => { window.__resolve = resolve; }); } })'));
  const late = revival.win.replaceVariables(revival.obj({ stat_data: { coins: 50 } }), { type: 'message' });
  const lateRejection = assert.rejects(late, /版本|切换|失效/);
  await flush();
  revival.deliver({ type: 'pi-tavern-sync-vars', vars: { stat_data: { hp: 1 } }, turns: moved, msgCount: 3 });
  revival.deliver({ type: 'pi-tavern-sync-vars', vars: { stat_data: { hp: 1 } }, turns: baseTurns(), msgCount: 2 });
  revival.win.__resolve(revival.obj({ success: true, data: { coins: 50 } }));
  await lateRejection;
  assert.equal(writes(revival).length, 0, 'A->B->A revival does not accept the old validated write');
  assert.equal(revEvents.length, 0);
  console.log('PASS pending validation revocation and A->B->A late write');
}

{
  const host = createHost(baseTurns(), storedPage());
  host.win.registerMvuSchema(host.eval('({ safeParse(v) { return typeof v.coins === "number" ? { success: true, data: { coins: v.coins + 1 } } : { success: false }; } })'));
  const pending = host.win.replaceVariables(host.obj({ stat_data: { coins: 4 } }), { type: 'message' });
  const msg = lastWrite(host);
  assert.ok(msg, 'safeParse-only schema keeps synchronous posting');
  assert.deepEqual(JSON.parse(msg.valueJSON), { stat_data: { coins: 5 } });
  ack(host, msg, { ok: true, operationId: 'sp-1', revision: 4 });
  assert.deepEqual(plain(await pending), { stat_data: { coins: 5 } });
  await assert.rejects(host.win.replaceVariables(host.obj({ stat_data: { coins: 'x' } }), { type: 'message' }), /schema/);
  assert.equal(writes(host).length, 1);
  console.log('PASS safeParse fallback');
}

{
  const host = createHost(baseTurns(), storedPage());
  host.win.registerMvuSchema(host.eval('window.z.object({ coins: window.z.number() })'));
  const pending = host.win.replaceVariables(host.obj({ stat_data: { other: 1 } }));
  const chatMsg = host.messages.find(m => m.type === 'pi-tavern-vars');
  assert.ok(chatMsg, 'chat writes are not subject to the message schema');
  ack(host, chatMsg, {});
  await pending;
  assert.deepEqual(plain(host.win.__ptVars), { stat_data: { other: 1 } });
  assert.equal(writes(host).length, 0);
  console.log('PASS message-only schema scope leaves chat writes unchanged');
}

// Parsing is local; explicit message replacement is a distinct, versioned operation.
{
  const h = createHost(baseTurns(),storedPage()), w=h.win, m=w.Mvu, order=[];
  const src=h.obj(pageValue), opt={type:'message',refresh:'none'};
  w.eventOnce(m.events.VARIABLE_UPDATE_STARTED, async () => {await flush();order.push('start')});
  w.eventOn(m.events.COMMAND_PARSED, async (_,commands) => {await flush();order.push('parsed');commands[1].args[1]=2});
  w.eventOn(m.events.SINGLE_VARIABLE_UPDATED,async (_,key,from,to)=>{await flush();order.push([key,from,to])});
  w.eventOn(m.events.VARIABLE_UPDATE_ENDED,()=>order.push('end'));
  w.eventOn(m.events.BEFORE_MESSAGE_UPDATE,async info=>{await flush();order.push(info.message_id)});
  w.eventOn('message_state_committed',()=>order.push('commit'));
  const draft=await m.parseMessage(`<UpdateVariable>_.set('coins', 9);\n_.add('coins', 1);//reward\n</UpdateVariable>`,src);
  assert.deepEqual(order,['start','parsed',['coins',7,9],['coins',9,11],'end']);
  assert.deepEqual(plain(src),pageValue); assert.equal(writes(h).length,0);
  assert.equal(draft.delta_data.coins,'9->11 (reward)');
  assert.equal(m.getMvuData(opt).stat_data.coins,7);
  const pending=m.replaceMvuData(draft,opt);await flush();await flush();
  assert.equal(order.at(-1),1);assert.equal(writes(h).length,1);
  ack(h,lastWrite(h),{ok:true,revision:4,operationId:'op_draft'});await pending;
  assert.equal(order.at(-1),'commit');assert.equal(order.filter(v=>v==='end').length,1);
  await assert.rejects(m.replaceMvuData(draft,opt));assert.equal(writes(h).length,1);
  console.log('PASS ordered MVU parse, explicit save, stale draft');
}
{
  const h=createHost(baseTurns(),storedPage()),w=h.win,m=w.Mvu;
  w.registerMvuSchema(h.eval('window.z.object({coins:window.z.number().max(10)})'));
  const parse=n=>m.parseMessage(`<UpdateVariable>_.set('coins', ${n});</UpdateVariable>`,h.obj(pageValue));
  await assert.rejects(parse(11),/schema/);
  const parsed=await parse(10);assert.deepEqual(plain(parsed),{stat_data:{coins:10}});
  w.eventOnce(m.events.COMMAND_PARSED,async ()=>{throw Error('veto')});
  await assert.rejects(parse(9),/veto/);
  w.eventOnce(m.events.COMMAND_PARSED,(_,commands)=>{commands[0].args[0]='__proto__.x'});
  await assert.rejects(parse(9));assert.equal(writes(h).length,0);
  console.log('PASS frame-local Zod parse and listener rejection');
}

for(const origin of ['snapshot','missing']) {
  const h=createHost(baseTurns(),storedPage({origin,revision:0})), m=h.win.Mvu;
  const draft=await m.parseMessage(`<UpdateVariable>_.add('coins',1);</UpdateVariable>`,h.obj(pageValue));
  await assert.rejects(m.replaceCurrentMvuData(draft), /initialize/);
  await assert.rejects(m.replaceMvuData(draft,{type:'message'}),/initialize/);
  assert.equal(writes(h).length,0,'never turn fallback data into an independent page implicitly');
  const pending=m.replaceCurrentMvuData(draft,{initialize:true,refresh:'none'});
  await flush();
  assert.equal(lastWrite(h)?.action,'message.initialize');
  assert.equal(lastWrite(h)?.baseRevision,0);
  assert.equal(lastWrite(h)?.refresh,'none');
  ack(h,lastWrite(h),{ok:true,revision:1,operationId:'init'});
  assert.equal((await pending).stat_data.coins,8);
  await assert.rejects(m.replaceCurrentMvuData(draft,{initialize:true}));
  assert.equal(writes(h).length,1);
  console.log('PASS explicit draft initialization:',origin);
}
