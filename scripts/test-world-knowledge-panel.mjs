// Directed mock-DOM contract tests for the W6 world knowledge panel.
// Runs with `node scripts/test-world-knowledge-panel.mjs`.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal', 'webui', 'static');
const jsSource = fs.readFileSync(path.join(staticDir, 'world-knowledge-panel.js'), 'utf8');
const { setupWorldKnowledgePanel } = await import(
  pathToFileURL(path.join(staticDir, 'world-knowledge-panel.js')).href
);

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
const byClass = (root, cls, tag) => walk(root).find(node => hasClass(node, cls) && (!tag || node.tagName === tag));
const flush = () => new Promise(resolve => setTimeout(resolve, 0));
const settle = async () => { for (let i = 0; i < 4; i += 1) await flush(); };
const allText = root => walk(root).map(node => node.textContent).join(' | ');

function baseResponse(sessionId, extra = {}) {
  return {
    sessionId,
    scope: 'k-scope-1',
    minute: 1440,
    version: 4,
    facts: [
      { factId: 'letter.sealed', subject: 'letter', predicate: 'state', value: 'sealed', locked: true, revision: 2 },
      { factId: 'clerk.mood', subject: 'clerk', predicate: 'mood', value: 'calm', locked: false, revision: 1 }
    ],
    speech: [{ speaker: 'clerk', text: '两日内送到。', minute: 0 }],
    conflicts: [{ left: 'f1', right: 'f2', from: 100, to: null }],
    proposals: [
      { proposalId: 'p1', targetFactId: 'clerk.mood', value: 'worried', baseRevision: 1,
        status: 'proposed', evidence: 'e1' }
    ],
    ...extra
  };
}

async function boot({ session = () => 's1', busy = () => false, request } = {}) {
  const root = new MockEl('details');
  root.hidden = true;
  globalThis.document = { createElement: tag => new MockEl(tag) };
  const calls = [];
  const transport = request || (async body => {
    calls.push(body);
    return baseResponse(body.sessionId);
  });
  const panel = setupWorldKnowledgePanel({ root, request: transport, currentSession: session, busy });
  return {
    panel,
    calls,
    root,
    clock: byClass(root, 'world-clock'),
    note: byClass(root, 'world-note'),
    status: byClass(root, 'world-status'),
    refresh: walk(root).find(node => node.tagName === 'BUTTON' && node.textContent === '刷新'),
    view: byClass(root, 'world-knowledge-view', 'SELECT'),
    facts: byClass(root, 'world-knowledge-facts'),
    speech: byClass(root, 'world-knowledge-speech'),
    conflicts: byClass(root, 'world-knowledge-conflicts'),
    proposals: byClass(root, 'world-knowledge-proposals'),
    factId: byClass(root, 'world-knowledge-fact-id', 'INPUT'),
    subject: byClass(root, 'world-knowledge-subject', 'INPUT'),
    predicate: byClass(root, 'world-knowledge-predicate', 'INPUT'),
    value: byClass(root, 'world-knowledge-value', 'INPUT'),
    speaker: byClass(root, 'world-knowledge-speaker', 'INPUT'),
    speechInput: byClass(root, 'world-knowledge-speech', 'INPUT'),
    targetFact: byClass(root, 'world-knowledge-target-fact', 'INPUT'),
    revision: byClass(root, 'world-knowledge-revision', 'INPUT'),
    recordFactBtn: byClass(root, 'world-knowledge-record-fact', 'BUTTON'),
    recordSpeechBtn: byClass(root, 'world-knowledge-record-speech', 'BUTTON'),
    lockBtn: byClass(root, 'world-knowledge-lock', 'BUTTON'),
    unlockBtn: byClass(root, 'world-knowledge-unlock', 'BUTTON'),
    proposeBtn: byClass(root, 'world-knowledge-propose', 'BUTTON')
  };
}

async function openReady(ui) {
  ui.root.open = true;
  await ui.root.dispatch('toggle');
  await settle();
}

// Static source constraints: no innerHTML, no globals, ES module export only.
assert.equal(/\.innerHTML\s*=/.test(jsSource), false, 'panel must not assign innerHTML');
assert.equal(/\b(window|globalThis)\s*\./.test(jsSource), false, 'panel must not touch globals');
assert.match(jsSource, /export\s+function\s+setupWorldKnowledgePanel\b/, 'named ES module export');

// Collapsed without a session stays hidden; expanding loads the public view.
{
  let sid = '';
  const ui = await boot({ session: () => sid });
  assert.equal(ui.root.hidden, true);
  await openReady(ui);
  assert.deepEqual(ui.calls, []);
  sid = 's1';
  await openReady(ui);
  assert.equal(ui.root.hidden, false);
  assert.deepEqual(ui.calls, [{ action: 'inspect', sessionId: 's1', present: [] }]);
  assert.match(ui.clock.textContent, /1440/);
  assert.match(ui.note.textContent, /额外模型调用 0 次/);
  assert.deepEqual(ui.facts.children.map(node => node.textContent), [
    'letter.sealed · letter.state = sealed · 已锁定',
    'clerk.mood · clerk.mood = calm · 未锁定'
  ]);
  assert.deepEqual(ui.speech.children.map(node => node.textContent), ['clerk · 第 0 分钟：两日内送到。']);
  assert.deepEqual(ui.conflicts.children.map(node => node.textContent), ['f1 ↔ f2 · 第 100 分钟 起']);
  assert.match(ui.proposals.children[0].textContent || allText(ui.root), /p1 → clerk.mood = worried/);
}

// Private conflict counts and invisible conflicts are never rendered.
{
  const ui = await boot({
    request: async body => baseResponse(body.sessionId, {
      hiddenConflictCount: 9137,
      privateConflictCount: 9137,
      conflicts: [
        { left: 'visible-a', right: 'visible-b', from: 10, to: 20 },
        { left: 'SECRET-CONFLICT', right: 'SECRET-RIGHT', from: 0, to: null, visible: false }
      ]
    })
  });
  await openReady(ui);
  const text = allText(ui.root);
  assert.match(text, /visible-a ↔ visible-b · 第 10 分钟 至 20 分钟/);
  assert.equal(text.includes('SECRET-CONFLICT'), false, 'invisible conflict hidden');
  assert.equal(text.includes('9137'), false, 'private conflict count not shown');
}

// View switching sends exact present arrays and renders only that view's data.
{
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      const present = body.present || [];
      const facts = [];
      if (!present.length) facts.push({ factId: 'public', subject: 'letter', predicate: 'status', value: 'public', revision: 1 });
      if (present.includes('clerk')) facts.push({ factId: 'sealed', subject: 'letter', predicate: 'inner', value: 'SENTINEL', locked: true, revision: 2 });
      if (present.includes('messenger')) facts.push({ factId: 'route', subject: 'letter', predicate: 'delivery', value: 'delivered', revision: 1 });
      return baseResponse(body.sessionId, { facts, minute: body.present.includes('clerk') ? 0 : 4320 });
    }
  });
  await openReady(ui);
  assert.equal(allText(ui.root).includes('SENTINEL'), false);
  for (const [key, present, sentinel] of [
    ['clerk', ['clerk'], true],
    ['messenger', ['messenger'], false],
    ['player_clerk', ['player', 'clerk'], true],
    ['public', [], false]
  ]) {
    ui.view.value = key;
    await ui.view.dispatch('change');
    await settle();
    assert.deepEqual(ui.calls.at(-1), { action: 'inspect', sessionId: 's1', present });
    assert.equal(allText(ui.root).includes('SENTINEL'), sentinel, `sentinel visibility ${key}`);
  }
  assert.deepEqual(ui.calls.map(call => call.present), [[], ['clerk'], ['messenger'], ['player', 'clerk'], []]);
}

// Proposal accept/reject buttons send action decide; forged clicks are ignored.
{
  let proposals = baseResponse('s1').proposals;
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'inspect') return baseResponse(body.sessionId, { proposals });
      proposals = proposals.map(item => item.proposalId === body.proposalId
        ? { ...item, status: body.decision }
        : item);
      return baseResponse(body.sessionId, { proposals });
    }
  });
  await openReady(ui);
  assert.equal(ui.calls.length, 1);
  const findButtons = () => walk(ui.proposals).filter(node => node.tagName === 'BUTTON');
  assert.equal(findButtons().length, 2);
  await findButtons()[0].click({ isTrusted: false });
  await settle();
  assert.equal(ui.calls.length, 1, 'forged accept does not write');
  await findButtons()[0].click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 2);
  assert.deepEqual(ui.calls[1], {
    action: 'decide', sessionId: 's1', present: [], scope: 'k-scope-1', proposalId: 'p1',
    targetFactId: 'clerk.mood', baseRevision: 1, decision: 'accepted'
  });
  assert.match(allText(ui.proposals), /已接受/);
  assert.equal(findButtons().length, 0, 'terminal proposal has no decision buttons');

  const rejectUi = await boot({
    request: async body => {
      rejectUi.calls.push(body);
      if (body.action === 'inspect') return baseResponse(body.sessionId);
      return baseResponse(body.sessionId, { proposals: [{ ...baseResponse('s1').proposals[0], status: 'rejected' }] });
    }
  });
  await openReady(rejectUi);
  const rejectButton = walk(rejectUi.proposals).find(node => node.tagName === 'BUTTON' && node.textContent === '拒绝');
  await rejectButton.click({ isTrusted: true });
  await settle();
  assert.equal(rejectUi.calls.length, 2);
  assert.equal(rejectUi.calls[1].decision, 'rejected');
  assert.match(allText(rejectUi.proposals), /已拒绝/);
}

// propose, record fact/speech and lock/unlock send exact action payloads,
// each carrying the newest scope returned by the previous response.
{
  let minute = 1440;
  let scopeSeq = 0;
  const nextScope = () => `k-scope-${++scopeSeq}`;
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      minute += 1;
      const scope = nextScope();
      if (body.action === 'recordFact') {
        const facts = baseResponse('s1').facts.concat([{ factId: body.factId, subject: body.subject,
          predicate: body.predicate, value: body.value, locked: false, revision: 1 }]);
        return baseResponse(body.sessionId, { facts, minute, scope });
      }
      if (body.action === 'recordSpeech') {
        return baseResponse(body.sessionId, { speech: [{ speaker: body.speaker, text: body.text, minute: 1 }], minute, scope });
      }
      if (body.action === 'propose') {
        return baseResponse(body.sessionId, { proposals: [{ proposalId: 'p-new', targetFactId: body.targetFactId,
          value: body.value, baseRevision: body.baseRevision, status: 'proposed', evidence: 'e2' }], minute, scope });
      }
      if (body.action === 'lock' || body.action === 'unlock') {
        const facts = baseResponse('s1').facts.map(fact => fact.factId === body.factId
          ? { ...fact, locked: body.action === 'lock', revision: body.baseRevision + 1 }
          : fact);
        return baseResponse(body.sessionId, { facts, minute, scope });
      }
      return baseResponse(body.sessionId, { minute, scope });
    }
  });
  await openReady(ui);
  ui.factId.value = 'f-new';
  ui.subject.value = 'keeper';
  ui.predicate.value = 'mood';
  ui.value.value = 'calm';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(ui.calls.at(-1), {
    action: 'recordFact', sessionId: 's1', present: [], scope: 'k-scope-1',
    factId: 'f-new', subject: 'keeper', predicate: 'mood', value: 'calm'
  });
  assert.match(allText(ui.facts), /f-new · keeper.mood = calm · 未锁定/);
  ui.speaker.value = 'clerk';
  ui.speechInput.value = '信已封好。';
  await ui.recordSpeechBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(ui.calls.at(-1), {
    action: 'recordSpeech', sessionId: 's1', present: [], scope: 'k-scope-2', speaker: 'clerk', text: '信已封好。'
  });
  ui.targetFact.value = 'clerk.mood';
  ui.revision.value = '1';
  ui.value.value = 'worried';
  await ui.proposeBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(ui.calls.at(-1), {
    action: 'propose', sessionId: 's1', present: [], scope: 'k-scope-3',
    targetFactId: 'clerk.mood', baseRevision: 1, value: 'worried'
  });
  assert.match(allText(ui.proposals), /p-new → clerk.mood = worried/);
  ui.revision.value = '';
  await ui.lockBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(ui.calls.at(-1), {
    action: 'lock', sessionId: 's1', present: [], scope: 'k-scope-4', factId: 'clerk.mood', baseRevision: 1
  });
  assert.match(allText(ui.facts), /clerk.mood · clerk.mood = calm · 已锁定/);
  ui.revision.value = '2';
  await ui.unlockBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(ui.calls.at(-1), {
    action: 'unlock', sessionId: 's1', present: [], scope: 'k-scope-5', factId: 'clerk.mood', baseRevision: 2
  });
  assert.match(allText(ui.facts), /clerk.mood · clerk.mood = calm · 未锁定/);
}

// Server-side scope gate: writes always send the newest scope, a stale scope
// returns 409 stale_target without auto retry, and a manual refresh recovers.
{
  let serverScope = 'k-scope-1';
  let scopeSeq = 1;
  let minute = 1440;
  const missingScope = [];
  const staleScopes = [];
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'inspect') {
        return baseResponse(body.sessionId, { scope: serverScope, minute });
      }
      if (typeof body.scope !== 'string' || body.scope === '') {
        missingScope.push(body.action);
        throw { status: 400, code: 'invalid_shape' };
      }
      if (body.scope !== serverScope) {
        staleScopes.push({ action: body.action, scope: body.scope });
        throw { status: 409, code: 'stale_target' };
      }
      minute += 1;
      serverScope = `k-scope-${++scopeSeq}`;
      return baseResponse(body.sessionId, { scope: serverScope, minute });
    }
  });
  await openReady(ui);
  ui.factId.value = 'f-scope';
  ui.subject.value = 'keeper';
  ui.predicate.value = 'mood';
  ui.value.value = 'calm';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(missingScope, [], 'writes never omit scope');
  assert.deepEqual(staleScopes, []);
  assert.equal(ui.calls.at(-1).scope, 'k-scope-1');
  assert.match(ui.clock.textContent, /1441/);
  // The world anchor advanced on the server; the cached scope is now stale.
  serverScope = 'k-scope-external';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(missingScope, []);
  assert.equal(ui.calls.at(-1).scope, 'k-scope-2');
  assert.deepEqual(staleScopes, [{ action: 'recordFact', scope: 'k-scope-2' }]);
  assert.match(ui.status.textContent, /世界事实或提议已变化/);
  assert.match(ui.status.textContent, /请手动刷新后重试/);
  const staleCalls = ui.calls.length;
  await ui.refresh.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, staleCalls + 1, 'stale write is not retried automatically');
  assert.equal(ui.calls.at(-1).action, 'inspect');
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.deepEqual(staleScopes, [{ action: 'recordFact', scope: 'k-scope-2' }]);
  assert.equal(ui.calls.at(-1).scope, 'k-scope-external');
  assert.match(ui.clock.textContent, /1442/);
}

// A view response without a scope token never enables the write forms.
{
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      return baseResponse(body.sessionId, { scope: '' });
    }
  });
  await openReady(ui);
  assert.equal(ui.calls.length, 1);
  assert.match(ui.status.textContent, /知识视图请求失败/);
  assert.equal(ui.factId.disabled, true, 'unscoped view keeps write form disabled');
}

// Local validation rejects missing fields before any network write.
{
  const ui = await boot();
  await openReady(ui);
  ui.factId.value = 'f1';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 1, 'missing fact fields rejected locally');
  assert.match(ui.status.textContent, /参数不合法/);
  ui.targetFact.value = 'clerk.mood';
  ui.value.value = '';
  await ui.proposeBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 1, 'missing proposal value rejected locally');
  ui.targetFact.value = 'missing-fact';
  ui.revision.value = '';
  await ui.lockBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 1, 'unknown fact without revision rejected locally');
  await ui.recordFactBtn.click({ isTrusted: false });
  await settle();
  assert.equal(ui.calls.length, 1, 'forged write click ignored');
}

// Busy blocks writes but still allows reads.
{
  let busy = false;
  const ui = await boot({ busy: () => busy });
  await openReady(ui);
  busy = true;
  ui.factId.value = 'f-busy';
  ui.subject.value = 'a';
  ui.predicate.value = 'b';
  ui.value.value = 'c';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 1, 'busy blocks write');
  assert.match(ui.status.textContent, /当前正忙/);
  ui.view.value = 'clerk';
  await ui.view.dispatch('change');
  await settle();
  assert.equal(ui.calls.length, 2, 'busy still allows view read');
  assert.deepEqual(ui.calls.at(-1).present, ['clerk']);
  await ui.refresh.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 3, 'busy still allows refresh read');
  busy = false;
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 4, 'write works after busy clears');
}

// Fixed Chinese error text for 400/403/409/500 and mismatched sessions.
for (const [error, pattern, isRead] of [
  [{ status: 400 }, /参数不合法/, true],
  [{ status: 403 }, /无权/, true],
  [{ status: 409 }, /世界事实或提议已变化/, true],
  [{ status: 409, code: 'revision_conflict' }, /事实版本冲突/, true],
  [{ status: 500 }, /知识视图请求失败/, true],
  [{ status: 400 }, /参数不合法/, false],
  [{ status: 403 }, /无权/, false],
  [{ status: 409 }, /世界事实或提议已变化/, false],
  [{ status: 500 }, /知识视图请求失败/, false]
]) {
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'inspect' && !isRead) return baseResponse(body.sessionId);
      throw error;
    }
  });
  await openReady(ui);
  if (!isRead) {
    ui.factId.value = 'f1';
    ui.subject.value = 'a';
    ui.predicate.value = 'b';
    ui.value.value = 'c';
    await ui.recordFactBtn.click({ isTrusted: true });
    await settle();
  }
  await settle();
  assert.equal(ui.calls.length, isRead ? 1 : 2, 'one request only, no automatic retry');
  assert.match(ui.status.textContent, pattern, `error text for ${JSON.stringify(error)}`);
}
{
  const ui = await boot({
    request: async body => { ui.calls.push(body); return baseResponse('someone-else'); }
  });
  await openReady(ui);
  assert.equal(ui.calls.length, 1);
  assert.match(ui.status.textContent, /知识视图请求失败/);
}
{
  const ui = await boot({
    request: async body => {
      ui.calls.push(body);
      if (body.action === 'inspect') return baseResponse(body.sessionId);
      return baseResponse('someone-else');
    }
  });
  await openReady(ui);
  ui.factId.value = 'f1'; ui.subject.value = 'a'; ui.predicate.value = 'b'; ui.value.value = 'c';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.length, 2, 'one write only despite mismatched response');
  assert.match(ui.status.textContent, /知识视图请求失败/);
  assert.match(allText(ui.facts), /letter.sealed/, 'old ready data kept until manual refresh');
}

// Late inspect after session switch or reset is discarded.
{
  let sid = 's1';
  let releaseA = null;
  const ui = await boot({
    session: () => sid,
    request: body => {
      ui.calls.push(body);
      if (body.sessionId === 's1') return new Promise(resolve => {
        releaseA = () => resolve(baseResponse('s1', { minute: 9999 }));
      });
      return Promise.resolve(baseResponse(body.sessionId, { minute: 42 }));
    }
  });
  const pending = ui.panel.refresh();
  sid = 's2';
  releaseA();
  await pending;
  await settle();
  assert.equal(allText(ui.root).includes('9999'), false, 'late inspect discarded after switch');
  await ui.panel.refresh();
  await settle();
  assert.match(ui.clock.textContent, /42/);

  let releaseB = null;
  const ui2 = await boot({
    request: body => new Promise(resolve => {
      ui2.calls.push(body);
      releaseB = () => resolve(baseResponse(body.sessionId, { minute: 7777 }));
    })
  });
  const inFlight = ui2.panel.refresh();
  ui2.panel.reset();
  releaseB();
  await inFlight;
  await settle();
  assert.equal(allText(ui2.root).includes('7777'), false, 'reset discards late inspect');
  assert.equal(ui2.clock.textContent, '尚未读取知识视图');
  assert.match(ui2.status.textContent, /展开或刷新后读取/);
}

// Late writes after switch or reset are discarded and never auto-resent.
{
  let sid = 's1';
  let releaseWrite = null;
  const ui = await boot({
    session: () => sid,
    request: body => {
      ui.calls.push(body);
      if (body.action === 'inspect') return Promise.resolve(baseResponse(body.sessionId));
      return new Promise(resolve => {
        releaseWrite = () => resolve(baseResponse('s1', {
          minute: 8888,
          facts: [{ factId: 'late-fact', subject: 's', predicate: 'p', value: 'v', locked: false, revision: 1 }]
        }));
      });
    }
  });
  await ui.panel.refresh();
  await settle();
  ui.factId.value = 'f1'; ui.subject.value = 'a'; ui.predicate.value = 'b'; ui.value.value = 'c';
  await ui.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(ui.calls.at(-1).action, 'recordFact');
  sid = 's2';
  releaseWrite();
  await settle();
  assert.equal(allText(ui.root).includes('late-fact'), false, 'late write result discarded');
  assert.equal(allText(ui.root).includes('8888'), false);
  const next = await ui.panel.refresh();
  await settle();
  assert.equal(next.sessionId, 's2');

  let releaseReset = null;
  let writes = 0;
  const ui2 = await boot({
    request: body => {
      ui2.calls.push(body);
      if (body.action === 'inspect') return Promise.resolve(baseResponse(body.sessionId));
      writes += 1;
      if (writes === 1) return new Promise(resolve => {
        releaseReset = () => resolve(baseResponse('s1', { minute: 7000 }));
      });
      return Promise.resolve(baseResponse(body.sessionId, { minute: 8000 }));
    }
  });
  await ui2.panel.refresh();
  await settle();
  ui2.factId.value = 'f1'; ui2.subject.value = 'a'; ui2.predicate.value = 'b'; ui2.value.value = 'c';
  await ui2.recordFactBtn.click({ isTrusted: true });
  await settle();
  ui2.panel.reset();
  releaseReset();
  await settle();
  assert.equal(allText(ui2.root).includes('7000'), false, 'reset discards late write');
  await ui2.panel.refresh();
  await settle();
  ui2.factId.value = 'f2'; ui2.subject.value = 'a'; ui2.predicate.value = 'b'; ui2.value.value = 'c';
  await ui2.recordFactBtn.click({ isTrusted: true });
  await settle();
  assert.equal(writes, 2, 'manual retry after reset works once');
  assert.match(ui2.clock.textContent, /8000/);
}

// Serialized single-session transport drops stale queued reads before host.
{
  let sid = 's1';
  let release;
  const ui = await boot({
    session: () => sid,
    request: body => {
      ui.calls.push(body.sessionId);
      if (body.sessionId === 's1') return new Promise(resolve => {
        release = () => resolve(baseResponse('s1'));
      });
      return Promise.resolve(baseResponse(body.sessionId));
    }
  });
  const first = ui.panel.refresh();
  const stale = ui.panel.refresh();
  ui.panel.reset();
  sid = 's2';
  const next = ui.panel.refresh();
  assert.deepEqual(ui.calls, ['s1']);
  release();
  await Promise.all([first, stale, next]);
  await settle();
  assert.deepEqual(ui.calls, ['s1', 's2']);
}

// Business data is rendered as plain text; payload tags never become elements.
{
  const evil = '<img src=x onerror=alert(1)>';
  const ui = await boot({
    request: async body => baseResponse(body.sessionId, {
      facts: [{ factId: evil, subject: '<script>alert(1)</script>', predicate: 'p',
        value: '" onmouseover="alert(2)', locked: false, revision: 1 }],
      speech: [{ speaker: '<b>sp</b>', text: '<iframe srcdoc="<script>alert(3)</script>"></iframe>', minute: 0 }],
      conflicts: [{ left: '<i>l</i>', right: '<svg onload=alert(4)>', from: 0, to: 1 }],
      proposals: [{ proposalId: '<u>p</u>', targetFactId: '<em>t</em>', value: '<img src=x>',
        baseRevision: 1, status: 'proposed', evidence: '<script>x</script>' }]
    })
  });
  await openReady(ui);
  const text = allText(ui.root);
  for (const literal of [evil, '<script>alert(1)</script>', '<iframe srcdoc="<script>alert(3)</script>"></iframe>',
    '<svg onload=alert(4)>', '<u>p</u>', '<em>t</em>']) {
    assert.equal(text.includes(literal), true, `literal text kept: ${literal}`);
  }
  const tags = new Set(walk(ui.root).map(node => node.tagName));
  for (const banned of ['SCRIPT', 'IMG', 'IFRAME', 'SVG', 'B', 'I', 'U', 'EM']) {
    assert.equal(tags.has(banned), false, `payload must not create ${banned}`);
  }
  for (const node of walk(ui.root)) {
    for (const value of node.attrs.values()) assert.equal(String(value).includes('alert'), false);
  }
}

console.log('PASS world knowledge panel views, proposals, actions, busy, errors, races and XSS');
