// Directed contract tests for the W3 catchup authorization panel. Runs against
// an in-memory DOM and fake preload transport (`node scripts/test-catchup-panel.mjs`).
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { setupCatchup } = await import(pathToFileURL(path.join(root, 'catchup-panel.js')).href);
Object.defineProperty(globalThis, 'navigator', {
  value: { userActivation: { isActive: true } }, configurable: true
});

const IDS = [
  'catchupPanel', 'btnCatchupGrant', 'btnCatchupRevoke', 'btnCatchupCheck', 'catchupStatus',
  'catchupSummary', 'catchupTier2Input', 'catchupCallsInput', 'catchupBatchInputInput',
  'catchupBatchOutputInput', 'catchupTotalInputInput', 'catchupWallSecondsInput', 'catchupMinutesInput'
];

function makeElement(id) {
  const listeners = new Map();
  return {
    id, hidden: false, disabled: false, textContent: '', value: '', checked: false,
    attrs: new Map(), listeners,
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    setAttribute(name, value) { this.attrs.set(name, String(value)); },
    getAttribute(name) { return this.attrs.get(name) ?? null; },
    async click(extra = {}) {
      const results = [];
      for (const fn of [...(listeners.get('click') || [])]) {
        results.push(fn({ type: 'click', target: this, isTrusted: false, ...extra }));
      }
      await Promise.all(results);
    }
  };
}

async function boot({ session = () => '', transport = null } = {}) {
  const els = new Map(IDS.map(id => [id, makeElement(id)]));
  globalThis.document = { getElementById: id => els.get(id) || null };
  const calls = [], notices = [];
  const send = transport ? async payload => { calls.push(payload); return transport(payload); } : null;
  const panel = setupCatchup({ send, current: session, notice: text => notices.push(text) });
  await new Promise(resolve => setTimeout(resolve, 0));
  return { panel, els, calls, notices };
}

const future = () => Date.now() + 600000;
const status = (scope, active = false, extra = {}) => ({
  ok: true, scope, model: 'gemini-test', protocol: 'gemini', window: 8192,
  active, remainingCalls: active ? 8 : 0, remainingInput: active ? 65536 : 0,
  expiresAt: active ? future() : 0, ...extra
});

// A live reservation is not a spendable balance, but can still be revoked.
{
  let sid = 'first';
  let release;
  const b = await boot({session: () => sid, transport: q => {
    if (q.action === 'revoke') return status('new');
    if (sid === 'first') return status('first-scope',true);
    return new Promise(resolve => { release = () => resolve(status('second-scope',false,{pending:true,expiresAt:future()})); });
  }});
  assert.equal(b.panel.scope(),'first-scope');
  sid = 'second';
  const fresh = b.panel.refresh();
  assert.equal(b.panel.scope(),'');
  release();
  await fresh;
  assert.equal(b.panel.scope(),'');
  assert.equal(b.els.get('btnCatchupGrant').disabled,true);
  assert.equal(b.els.get('btnCatchupRevoke').disabled,false);
  await b.els.get('btnCatchupRevoke').click({isTrusted:true});
  assert.deepEqual(b.calls.at(-1),{action:'revoke',sessionId:'second',scope:'second-scope'});
}

// Without the desktop preload the panel stays hidden and yields no scope.
{
  const { panel, els, calls } = await boot({ session: () => 's1' });
  assert.equal(els.get('catchupPanel').hidden, true);
  assert.equal(panel.scope(), '');
  assert.equal(await panel.refresh(), null);
  assert.equal(calls.length, 0);
  assert.equal(els.get('btnCatchupGrant').disabled, true);
}

// Defaults, automatic status read, and active/inactive rendering.
{
  let active = false;
  let current = 's1';
  const b = await boot({
    session: () => current,
    transport: (payload) => {
      assert.deepEqual(payload, { action: 'status', sessionId: 's1' });
      return status('scope-s1', active, active ? { remainingCalls: 6, remainingInput: 41000 } : {});
    }
  });
  const val = id => b.els.get(id).value;
  assert.deepEqual(IDS.slice(7).map(val), ['8', '8192', '512', '65536', '120', '30']);
  assert.equal(b.els.get('catchupTier2Input').checked, false);
  assert.equal(b.els.get('catchupPanel').hidden, false);
  assert.deepEqual(b.calls, [{ action: 'status', sessionId: 's1' }]);
  assert.equal(b.panel.scope(), '');
  assert.equal(b.els.get('btnCatchupGrant').disabled, false);
  assert.equal(b.els.get('btnCatchupRevoke').disabled, true);
  assert.match(b.els.get('catchupSummary').textContent, /有损提要.*额外费用.*不保证金额上限.*8 次.*120 秒.*30 分钟/);
  active = true;
  await b.panel.refresh();
  assert.equal(b.panel.scope(), 'scope-s1');
  assert.equal(b.els.get('btnCatchupGrant').disabled, true);
  assert.equal(b.els.get('btnCatchupRevoke').disabled, false);
  assert.match(b.els.get('catchupStatus').textContent, /已授权.*6 次.*41000 tokens/);
  current = 's2';
  assert.equal(b.panel.scope(), '', 'switching session drops old scope immediately');
}

// Late status from the previous session must not overwrite the current one.
{
  let current = '';
  let releaseOld;
  const b = await boot({
    session: () => current,
    transport: payload => {
      if (payload.sessionId === 's2') {
        return new Promise(resolve => { releaseOld = () => resolve(status('scope-old', true)); });
      }
      return Promise.resolve(status('scope-new', true));
    }
  });
  current = 's2';
  const stale = b.panel.refresh();
  current = 's3';
  const fresh = await b.panel.refresh();
  assert.equal(fresh.scope, 'scope-new');
  releaseOld();
  assert.equal(await stale, null);
  assert.equal(b.panel.scope(), 'scope-new');
  assert.equal(b.els.get('catchupStatus').textContent.includes('scope-old'), false);
}

// Trusted grants carry the status scope plus every limit; untrusted clicks do nothing.
{
  let current = 's1';
  const b = await boot({
    session: () => current,
    transport: (payload) => {
      if (payload.action === 'status') return Promise.resolve(status('scope-status', false));
      assert.equal(payload.action, 'grant');
      return Promise.resolve(status('scope-grant', true, {
        remainingCalls: payload.calls, remainingInput: payload.totalInput
      }));
    }
  });
  b.calls.length = 0;
  await b.els.get('btnCatchupGrant').click({ isTrusted: false });
  assert.equal(b.calls.length, 0, 'untrusted click must not request a grant');
  const set = (id, value) => { b.els.get(id).value = String(value); };
  set('catchupCallsInput', 12); set('catchupBatchInputInput', 9000);
  set('catchupBatchOutputInput', 640); set('catchupTotalInputInput', 70000);
  set('catchupWallSecondsInput', 180); set('catchupMinutesInput', 45);
  b.els.get('catchupTier2Input').checked = true;
  await b.els.get('btnCatchupGrant').click({ isTrusted: true });
  assert.deepEqual(b.calls, [
    { action: 'status', sessionId: 's1' },
    { action: 'grant', sessionId: 's1', scope: 'scope-status', calls: 12, batchInput: 9000,
      batchOutput: 640, totalInput: 70000, wallSeconds: 180, minutes: 45, tier2: true }
  ]);
  assert.equal(b.panel.scope(), 'scope-grant');
  assert.match(b.notices.at(-1), /有损.*额外费用/);
  assert.equal(b.els.get('btnCatchupGrant').disabled, true);
  assert.equal(b.els.get('btnCatchupRevoke').disabled, false);
}

// Out-of-range or fractional limits are rejected locally before any request.
{
  const b = await boot({
    session: () => 's1',
    transport: (payload) => Promise.resolve(status('scope-i'))
  });
  const initial = b.calls.length;
  const defaults = {
    catchupCallsInput: 8, catchupBatchInputInput: 8192, catchupBatchOutputInput: 512,
    catchupTotalInputInput: 65536, catchupWallSecondsInput: 120, catchupMinutesInput: 30
  };
  const bads = [
    ['catchupCallsInput', 0], ['catchupCallsInput', 65], ['catchupBatchInputInput', 255],
    ['catchupBatchInputInput', 100001], ['catchupBatchOutputInput', 127], ['catchupBatchOutputInput', 2049],
    ['catchupTotalInputInput', 255], ['catchupTotalInputInput', 2000001],
    ['catchupWallSecondsInput', 4], ['catchupWallSecondsInput', 601],
    ['catchupMinutesInput', 0], ['catchupMinutesInput', 1441], ['catchupCallsInput', '8.5']
  ];
  for (const [id, bad] of bads) {
    b.els.get(id).value = String(bad);
    await b.els.get('btnCatchupGrant').click({ isTrusted: true });
    assert.equal(b.calls.length, initial, `bad input ${id}=${bad} must not call send`);
    assert.match(b.notices.at(-1), /额度或参数无效/);
    b.els.get(id).value = String(defaults[id]);
  }
  assert.equal(b.panel.scope(), '');
}

// Revocation needs a trusted click and sends the active scope; old charges stay noted.
{
  const b = await boot({
    session: () => 's1',
    transport: (payload) => {
      if (payload.action === 'status') return Promise.resolve(status('scope-r', true));
      assert.equal(payload.action, 'revoke');
      return Promise.resolve(status('scope-r', false));
    }
  });
  assert.equal(b.panel.scope(), 'scope-r');
  b.calls.length = 0;
  await b.els.get('btnCatchupRevoke').click({ isTrusted: false });
  assert.equal(b.calls.length, 0, 'untrusted click must not revoke');
  await b.els.get('btnCatchupRevoke').click({ isTrusted: true });
  assert.deepEqual(b.calls, [{ action: 'revoke', sessionId: 's1', scope: 'scope-r' }]);
  assert.equal(b.panel.scope(), '');
  assert.match(b.notices.at(-1), /已撤销.*旧费用/);
  assert.equal(b.els.get('btnCatchupGrant').disabled, false);
}

// Server failures map to fixed messages without echoing raw bodies; expired scopes are empty.
{
  let fail = 'denied';
  const b = await boot({
    session: () => 's1',
    transport: (payload) => {
      if (payload.action === 'grant') {
        return Promise.reject(Object.assign(new Error('SECRET raw body'), { status: 400 }));
      }
      if (fail === 'denied') return Promise.reject(Object.assign(new Error('SECRET C:\\Users\\private'), { status: 403 }));
      if (fail === 'unavailable') return Promise.reject(Object.assign(new Error('scope SECRET'), { code: 'unavailable' }));
      if (fail === 'expired') return Promise.resolve(status('scope-exp', true, { expiresAt: Date.now() - 1000 }));
      return Promise.resolve(status('scope-ok', false));
    }
  });
  assert.match(b.els.get('catchupStatus').textContent, /仅本机桌面窗口/);
  assert.equal(b.els.get('catchupStatus').textContent.includes('SECRET'), false);
  fail = 'unavailable';
  await b.panel.refresh();
  assert.match(b.els.get('catchupStatus').textContent, /当前不可用/);
  assert.equal(b.els.get('catchupStatus').textContent.includes('SECRET'), false);
  fail = 'expired';
  await b.panel.refresh();
  assert.equal(b.panel.scope(), '', 'expired active scope is not usable');
  fail = 'ok';
  await b.panel.refresh();
  await b.els.get('btnCatchupGrant').click({ isTrusted: true });
  assert.match(b.notices.at(-1), /额度或参数无效/);
  assert.equal(b.notices.at(-1).includes('SECRET'), false);
  assert.equal(b.panel.scope(), '');
}

// Static markup places the panel in the memory strategy area with required defaults and wording.
{
  const html = fs.readFileSync(path.join(root, 'index.html'), 'utf8');
  for (const id of ['catchupPanel', 'btnCatchupGrant', 'btnCatchupRevoke', 'btnCatchupCheck',
    'catchupStatus', 'catchupSummary', 'catchupTier2Input']) {
    assert.equal(html.includes(`id="${id}"`), true, `missing #${id}`);
  }
  const panelAt = html.indexOf('id="catchupPanel"');
  assert.equal(panelAt > html.indexOf('id="panelMemory"') && panelAt < html.indexOf('class="mem-flashback-box"'), true);
  for (const [id, value] of [['catchupCallsInput', '8'], ['catchupBatchInputInput', '8192'],
    ['catchupBatchOutputInput', '512'], ['catchupTotalInputInput', '65536'],
    ['catchupWallSecondsInput', '120'], ['catchupMinutesInput', '30']]) {
    assert.match(html, new RegExp(`id="${id}"[^>]*value="${value}"`));
  }
  const tier2Tag = html.match(/<input[^>]*id="catchupTier2Input"[^>]*>/)?.[0] || '';
  assert.equal(tier2Tag.includes('checked'), false, 'tier 2 must default unchecked');
  for (const phrase of ['先保存', '有损提要', '额外费用', '不保证金额上限', '默认关闭']) {
    assert.equal(html.includes(phrase), true, `missing wording ${phrase}`);
  }
  const css = fs.readFileSync(path.join(root, 'styles.css'), 'utf8');
  assert.equal(css.includes('.mem-catchup-box'), true);
  assert.equal(css.includes('.mem-catchup-box[hidden]'), true);
}

console.log('PASS catchup panel defaults, status, trusted grant/revoke, stale session and validation');
