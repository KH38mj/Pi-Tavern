// Directed contract tests for the W5 world state panel. Runs against a Node
// mock DOM and injected request transport (`node scripts/test-world-panel.mjs`).
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal', 'webui', 'static');
const jsSource = fs.readFileSync(path.join(staticDir, 'world-panel.js'), 'utf8');
const cssSource = fs.readFileSync(path.join(staticDir, 'world-panel.css'), 'utf8');
const { setupWorld } = await import(pathToFileURL(path.join(staticDir, 'world-panel.js')).href);

class MockEl {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.className = '';
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.hidden = false;
    this.open = false;
    this.attrs = new Map();
    this.children = [];
    this.listeners = new Map();
  }
  appendChild(child) { this.children.push(child); return child; }
  replaceChildren(...nodes) { this.children = nodes; }
  setAttribute(name, value) { this.attrs.set(name, String(value)); }
  getAttribute(name) { return this.attrs.has(name) ? this.attrs.get(name) : null; }
  hasAttribute(name) { return this.attrs.has(name); }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }
  async dispatch(type, extra = {}) {
    const event = { type, target: this, isTrusted: false, ...extra };
    for (const fn of [...(this.listeners.get(type) || [])]) await fn(event);
  }
  async click(extra = {}) { await this.dispatch('click', extra); }
}

function walk(node, out = []) {
  for (const child of node.children) {
    out.push(child);
    walk(child, out);
  }
  return out;
}

const hasClass = (node, cls) => node.className.split(/\s+/).includes(cls);
const byClass = (root, cls, tag) => walk(root).find(n => hasClass(n, cls) && (!tag || n.tagName === tag));
const flush = () => new Promise(resolve => setTimeout(resolve, 0));

function statusOf(sessionId, extra = {}) {
  return {
    sessionId,
    scope: `sc-${sessionId}-v0`,
    minute: 1440,
    version: 3,
    jobs: [{ id: 'task-1', dueAt: 2880, status: 'pending' }],
    items: [{ id: '金币', count: 10 }],
    recent: [
      { rule: 'letter.left', subject: 'letter1', minute: 0, amount: 0 },
      { rule: 'clock.advance', subject: '', minute: 1440, amount: 1440 }
    ],
    ...extra
  };
}

async function boot({ session = () => 's1', busy = () => false, request } = {}) {
  const root = new MockEl('details');
  root.id = 'worldPanel';
  root.hidden = true;
  globalThis.document = { createElement: tag => new MockEl(tag) };
  const calls = [];
  const transport = request || (async body => {
    calls.push(body);
    return body.action === 'status' ? statusOf(body.sessionId) : statusOf(body.sessionId, {
      scope: `sc-${body.sessionId}-next`, version: 9, minute: 2880
    });
  });
  const panel = setupWorld({ root, request: transport, current: session, busy });
  const nodes = {
    root,
    clock: byClass(root, 'world-clock'),
    note: byClass(root, 'world-note'),
    status: byClass(root, 'world-status'),
    refresh: walk(root).find(n => n.tagName === 'BUTTON' && !hasClass(n, 'world-apply')),
    apply: byClass(root, 'world-apply'),
    rule: byClass(root, 'world-input', 'SELECT'),
    inputs: walk(root).filter(n => n.tagName === 'INPUT'),
    jobs: walk(root).filter(n => n.tagName === 'UL')[0],
    items: walk(root).filter(n => n.tagName === 'UL')[1],
    recent: walk(root).filter(n => n.tagName === 'OL')[0]
  };
  return { panel, calls, ...nodes };
}

const listTexts = el => el.children.map(c => c.textContent);

async function openReady(ui) {
  ui.root.open = true;
  await ui.root.dispatch('toggle');
  await flush();
}

async function pickRule(ui, rule, subject, amount) {
  ui.rule.value = rule;
  await ui.rule.dispatch('change');
  ui.inputs[0].value = subject;
  ui.inputs[1].value = amount;
  await ui.apply.click({ isTrusted: true });
  await flush();
}

async function startRule(ui, rule, subject, amount) {
  ui.rule.value = rule;
  await ui.rule.dispatch('change');
  ui.inputs[0].value = subject;
  ui.inputs[1].value = amount;
  ui.apply.click({ isTrusted: true });
  await flush();
}

const allText = root => walk(root).map(n => n.textContent).join(' | ');

// Static source constraints: no innerHTML, no global exposure, CSS 360-friendly.
assert.equal(/\.innerHTML\s*=/.test(jsSource), false, 'panel must not assign innerHTML');
assert.equal(/\b(window|globalThis)\s*\./.test(jsSource), false, 'panel must not touch globals');
assert.equal(/\bimport\b/.test(jsSource), false, 'panel stays self-contained');
assert.match(cssSource, /#worldPanel\[hidden\][\s\S]*display:\s*none/, 'collapsed panel hides its body');
assert.match(cssSource, /@media \(max-width: 400px\)[\s\S]*grid-template-columns:\s*minmax\(0, 1fr\)/, '360px stacks form');

// Collapsed without a session stays hidden; expanding with a session loads status.
{
  let sid = '';
  const ui = await boot({ session: () => sid });
  assert.equal(ui.root.hidden, true);
  await openReady(ui);
  assert.deepEqual(ui.calls, []);
  sid = 's1';
  await openReady(ui);
  assert.equal(ui.calls.length, 1);
  assert.deepEqual(ui.calls[0], { action: 'status', sessionId: 's1' });
  assert.equal(ui.root.hidden, false);
  assert.match(ui.clock.textContent, /1440/);
  assert.match(ui.note.textContent, /额外模型调用 0 次/);
  assert.deepEqual(listTexts(ui.jobs), ['task-1 · 待触发 · 到期第 2880 分钟']);
  assert.deepEqual(listTexts(ui.items), ['金币 × 10']);
  assert.equal(ui.recent.children.length, 2);
  assert.match(ui.recent.children[0].textContent, /留下信件 letter1 · 第 0 分钟$/);
  assert.equal(allText(ui.root).includes('sc-s1-v0'), false, 'scope token is never rendered');
}

// Script-forged clicks (isTrusted false) never refresh or write.
{
  const ui = await boot();
  await openReady(ui);
  assert.equal(ui.calls.length, 1);
  ui.refresh.click({ isTrusted: false });
  await flush();
  assert.equal(ui.calls.length, 1);
  ui.rule.value = 'clock.advance';
  await ui.rule.dispatch('change');
  ui.inputs[1].value = '10';
  ui.apply.click({ isTrusted: false });
  await flush();
  assert.equal(ui.calls.length, 1, 'forged apply must not write');
}

// Busy host blocks writes but still allows reading.
{
  let busy = false;
  const ui = await boot({ busy: () => busy });
  await openReady(ui);
  busy = true;
  await pickRule(ui, 'clock.advance', '', '10');
  assert.equal(ui.calls.length, 1, 'busy blocks apply');
  assert.match(ui.status.textContent, /当前正忙/);
  ui.refresh.click({ isTrusted: true });
  await flush();
  assert.equal(ui.calls.length, 2, 'refresh still allowed while busy');
  busy = false;
  await pickRule(ui, 'clock.advance', '', '10');
  assert.equal(ui.calls.length, 3);
}

// Six actions send exact fields with the scope from the latest response.
{
  let applies = 0;
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'status') return statusOf(body.sessionId);
      applies += 1;
      return statusOf(body.sessionId, {
        scope: `sc-apply-${applies}`, version: 3 + applies, minute: 1440 + applies,
        recent: [{ rule: body.rule, subject: body.subject, minute: 1440, amount: body.amount }]
      });
    }
  });
  await openReady(ui);
  const steps = [
    ['clock.advance', '', '60', { rule: 'clock.advance', subject: '', amount: 60 }],
    ['letter.left', 'letter-1', '0', { rule: 'letter.left', subject: 'letter-1', amount: 0 }],
    ['letter.returned', '信使_甲', '0', { rule: 'letter.returned', subject: '信使_甲', amount: 0 }],
    ['task.scheduled', 'task_1', '2880', { rule: 'task.scheduled', subject: 'task_1', amount: 2880 }],
    ['task.cancelled', 'task-1', '0', { rule: 'task.cancelled', subject: 'task-1', amount: 0 }],
    ['item.changed', '金币-甲', '-5', { rule: 'item.changed', subject: '金币-甲', amount: -5 }]
  ];
  const expectedKeys = ['action', 'amount', 'rule', 'scope', 'sessionId', 'subject'];
  for (let i = 0; i < steps.length; i += 1) {
    const [rule, subject, amount, expected] = steps[i];
    await pickRule(ui, rule, subject, amount);
    const body = ui.calls.at(-1);
    assert.deepEqual(Object.keys(body).sort(), expectedKeys, 'exact apply fields');
    assert.deepEqual(body, {
      action: 'apply', sessionId: 's1', scope: i === 0 ? 'sc-s1-v0' : `sc-apply-${i}`,
      ...expected
    });
  }
  assert.equal(applies, 6);
  assert.match(ui.clock.textContent, /1446/);
  assert.match(ui.status.textContent, /版本 9/);
  assert.match(ui.recent.children[0].textContent, /物品变更 金币-甲/);
}

// Local shape validation rejects before any network write.
{
  const ui = await boot();
  await openReady(ui);
  const cases = [
    ['clock.advance', '', '0'], ['clock.advance', '', '525601'], ['clock.advance', '', '1.5'],
    ['letter.left', '', '0'], ['letter.left', 'a'.repeat(49), '0'], ['letter.left', 'bad subject!', '0'],
    ['letter.left', '信', '1'], ['task.scheduled', '任务', '0'], ['task.cancelled', '任务', '5'],
    ['item.changed', '金币', '0'], ['item.changed', '金币', '1000001'], ['item.changed', '金币', '-1000001']
  ];
  for (const [rule, subject, amount] of cases) {
    await pickRule(ui, rule, subject, amount);
    assert.equal(ui.calls.length, 1, `no request for ${rule} ${subject}/${amount}`);
    assert.match(ui.status.textContent, /参数不合法/, `rejects ${rule} ${subject}/${amount}`);
  }
  await pickRule(ui, 'item.changed', '金币', '1000000');
  assert.equal(ui.calls.length, 2);
}

// Rejections never auto-resend; 400 keeps scope, 403/409 clear it.
for (const [error, pattern, keepsScope] of [
  [{ status: 400 }, /参数不合法/, true],
  [{ status: 403 }, /无权/, false],
  [{ status: 409 }, /世界状态已变化/, false],
  [{ status: 409, code: 'rule_conflict' }, /规则冲突/, false],
  [{ status: 500 }, /世界状态请求失败/, false]
]) {
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'status') return statusOf(body.sessionId);
      throw error;
    }
  });
  await openReady(ui);
  await pickRule(ui, 'clock.advance', '', '30');
  await flush();
  assert.equal(ui.calls.length, 2, 'one apply only, no automatic retry');
  assert.match(ui.status.textContent, pattern);
  assert.equal(ui.apply.disabled, !keepsScope, 'scope retention controls apply readiness');
  if (keepsScope) {
    await pickRule(ui, 'clock.advance', '', '30');
    assert.equal(ui.calls.length, 3, 'manual retry reuses scope after 400');
    assert.equal(ui.calls.at(-1).scope, 'sc-s1-v0');
  }
}

// Late status after session switch or reset is discarded.
{
  let sid = 's1';
  let releaseA = null;
  const ui = await boot({
    session: () => sid,
    request: body => new Promise(resolve => {
      ui.calls.push(body);
      if (body.sessionId === 's1') releaseA = () => resolve(statusOf('s1'));
      else resolve(statusOf('s2', { minute: 42 }));
    })
  });
  const pending = ui.panel.refresh();
  sid = 's2';
  releaseA();
  await pending;
  await flush();
  await ui.panel.refresh();
  assert.match(ui.clock.textContent, /42/);
  // Reset discards an in-flight status.
  let releaseB = null;
  const ui2 = await boot({
    request: body => new Promise(resolve => { ui2.calls.push(body); releaseB = () => resolve(statusOf(body.sessionId)); })
  });
  const inFlight = ui2.panel.refresh();
  ui2.panel.reset();
  releaseB();
  await inFlight;
  assert.match(ui2.status.textContent, /展开或刷新后读取/);
  assert.equal(ui2.clock.textContent, '尚未读取世界状态');
}

// Late apply after a session switch or reset never writes the new session.
{
  let sid = 's1';
  let releaseApply = null;
  const ui = await boot({
    session: () => sid,
    request: body => {
      ui.calls.push(body);
      if (body.action === 'status') return Promise.resolve(statusOf(body.sessionId));
      return new Promise(resolve => {
        releaseApply = () => resolve(statusOf('s1', { scope: 'sc-late', minute: 9999, version: 77 }));
      });
    }
  });
  await ui.panel.refresh();
  await startRule(ui, 'clock.advance', '', '30');
  assert.equal(ui.calls.at(-1).action, 'apply');
  sid = 's2';
  releaseApply();
  await flush();
  assert.equal(allText(ui.root).includes('9999'), false, 'late apply result is discarded');
  assert.equal(allText(ui.root).includes('77'), false);
  const next = await ui.panel.refresh();
  assert.equal(next.scope, 'sc-s2-v0');
}
{
  let releaseApply = null;
  let applies = 0;
  const ui = await boot({
    request: body => {
      ui.calls.push(body);
      if (body.action === 'status') return Promise.resolve(statusOf(body.sessionId));
      applies += 1;
      if (applies === 1) {
        return new Promise(resolve => { releaseApply = () => resolve(statusOf('s1', { minute: 7000 })); });
      }
      return Promise.resolve(statusOf('s1', { minute: 8000 }));
    }
  });
  await ui.panel.refresh();
  await startRule(ui, 'clock.advance', '', '30');
  ui.panel.reset();
  releaseApply();
  await flush();
  assert.equal(allText(ui.root).includes('7000'), false, 'reset discards old apply');
  await ui.panel.refresh();
  await pickRule(ui, 'clock.advance', '', '30');
  assert.equal(applies, 2, 'panel recovers after reset');
  assert.match(ui.clock.textContent, /8000/);
}

// Mismatched session responses and oversized recent lists are handled safely.
{
  const ui = await boot({ request: async () => statusOf('someone-else') });
  await openReady(ui);
  assert.match(ui.status.textContent, /世界状态请求失败/);
  const recent13 = Array.from({ length: 13 }, (_, i) => ({
    rule: 'letter.delivered', subject: `信${i}`, minute: i, amount: 1
  }));
  const ui2 = await boot({ request: async body => statusOf(body.sessionId, { recent: recent13 }) });
  await openReady(ui2);
  assert.equal(ui2.recent.children.length, 12);
  assert.match(ui2.recent.children[0].textContent, /信件送达 信0 · 第 0 分钟 · \+1/);
}

// A stale status must not reach the single-scope host after a newer session.
{
  let sid = 's1', release;
  const ui = await boot({ session: () => sid, request: body => {
    ui.calls.push(body.sessionId);
    if (body.sessionId === 's1') return new Promise(resolve => { release = () => resolve(statusOf('s1')); });
    return Promise.resolve(statusOf(body.sessionId));
  }});
  const first = ui.panel.refresh();
  const stale = ui.panel.refresh();
  ui.panel.reset(); sid = 's2';
  const next = ui.panel.refresh();
  assert.deepEqual(ui.calls, ['s1']);
  release();
  await Promise.all([first, stale, next]);
  assert.deepEqual(ui.calls, ['s1', 's2']);
  assert.equal(ui.apply.disabled, false);
}

console.log('PASS world panel status, six apply actions, validation, busy, races and reset');
