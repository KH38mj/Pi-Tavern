// W6 world knowledge panel. Builds every node with createElement/textContent,
// exposes no globals, and sends all reads and writes through the injected
// desktop request transport to POST /api/sessions/world/knowledge.

const VIEWS = Object.freeze([
  Object.freeze({ key: 'public', label: '公开 / 未知（[]）', present: Object.freeze([]) }),
  Object.freeze({ key: 'clerk', label: '店员（clerk）', present: Object.freeze(['clerk']) }),
  Object.freeze({ key: 'messenger', label: '信使（messenger）', present: Object.freeze(['messenger']) }),
  Object.freeze({ key: 'player_clerk', label: '玩家 + 店员（player,clerk）', present: Object.freeze(['player', 'clerk']) })
]);
const VIEW_BY_KEY = Object.freeze(Object.fromEntries(VIEWS.map(view => [view.key, view])));
const ERRORS = Object.freeze({
  invalid_shape: '参数不合法：请检查所选视角与填写内容。',
  denied: '当前窗口或存档无权执行该操作。',
  stale_target: '世界事实或提议已变化，本次未执行；请手动刷新后重试。',
  revision_conflict: '事实版本冲突，本次未执行；请手动刷新后重试。',
  operation_conflict: '重复操作参数不一致，本次未执行；请手动刷新核对。',
  needs_fork: '当前目标需要先分支，本次未执行。',
  busy: '当前正忙，请稍后再试。',
  default: '知识视图请求失败，请刷新核对结果，避免重复操作。'
});
const PROPOSAL_STATUS = Object.freeze({
  proposed: '待决定', accepted: '已接受', rejected: '已拒绝', expired: '已过期'
});

function errorText(err) {
  const status = Number(err?.status);
  const code = String(err?.code || '');
  if (code === 'stale_target') return ERRORS.stale_target;
  if (code === 'revision_conflict') return ERRORS.revision_conflict;
  if (code === 'operation_conflict') return ERRORS.operation_conflict;
  if (code === 'needs_fork') return ERRORS.needs_fork;
  if (status === 400 || code === 'invalid_shape') return ERRORS.invalid_shape;
  if (status === 403 || code === 'denied') return ERRORS.denied;
  if (status === 409) return ERRORS.stale_target;
  return ERRORS.default;
}

function safeInt(value) {
  return Number.isSafeInteger(value) ? value : null;
}

function stringValue(value) {
  return typeof value === 'string' ? value : '';
}

function normalize(raw, sessionId) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw) || raw.sessionId !== sessionId) {
    throw { status: 500 };
  }
  // Every write echoes the scope token, so a view without one cannot enable writes.
  const scope = stringValue(raw.scope);
  if (!scope) throw { status: 500 };
  const minute = safeInt(raw.minute) ?? 0;
  const version = safeInt(raw.version) ?? 0;
  const facts = (Array.isArray(raw.facts) ? raw.facts : [])
    .filter(fact => fact && typeof fact === 'object')
    .map(fact => ({
      factId: stringValue(fact.factId) || stringValue(fact.id),
      subject: stringValue(fact.subject),
      predicate: stringValue(fact.predicate),
      value: stringValue(fact.value),
      locked: fact.locked === true,
      revision: safeInt(fact.revision) ?? 0
    }))
    .filter(fact => fact.factId);
  const speech = (Array.isArray(raw.speech) ? raw.speech : [])
    .filter(line => line && typeof line === 'object')
    .map(line => ({
      speaker: stringValue(line.speaker),
      text: stringValue(line.text),
      minute: safeInt(line.minute) ?? 0
    }));
  // Private or hidden conflict counts are intentionally ignored and never shown.
  const conflicts = (Array.isArray(raw.conflicts) ? raw.conflicts : [])
    .filter(item => item && typeof item === 'object' && item.visible !== false)
    .map(item => ({
      left: stringValue(item.left),
      right: stringValue(item.right),
      from: safeInt(item.from) ?? 0,
      to: safeInt(item.to)
    }));
  const proposals = (Array.isArray(raw.proposals) ? raw.proposals : [])
    .filter(item => item && typeof item === 'object')
    .map(item => ({
      proposalId: stringValue(item.proposalId) || stringValue(item.id),
      targetFactId: stringValue(item.targetFactId) || stringValue(item.target),
      value: stringValue(item.value) || stringValue(item.proposedValue),
      baseRevision: safeInt(item.baseRevision) ?? 0,
      status: stringValue(item.status) || 'proposed',
      evidence: stringValue(item.evidence)
    }))
    .filter(item => item.proposalId);
  return { sessionId, session: sessionId, scope, minute, version, facts, speech, conflicts, proposals };
}

function proposalStatusLabel(status) {
  return PROPOSAL_STATUS[status] || status || '状态未知';
}

export function setupWorldKnowledgePanel({ root, request, currentSession, busy } = {}) {
  if (!root || typeof request !== 'function' || typeof document === 'undefined') {
    return { refresh: async () => null, reset: () => {} };
  }
  const doc = document;
  const el = (tag, cls, text) => {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = text;
    return node;
  };
  const button = (cls, text) => {
    const node = el('button', cls, text);
    node.setAttribute('type', 'button');
    return node;
  };
  const field = (labelText, control) => {
    const label = el('label', 'world-field');
    label.appendChild(el('span', 'world-field-label', labelText));
    label.appendChild(control);
    return label;
  };

  const body = el('div', 'world-body world-knowledge');
  const head = el('div', 'world-head');
  const clockEl = el('span', 'world-clock', '尚未读取知识视图');
  const refreshBtn = button('world-btn', '刷新');
  head.appendChild(clockEl);
  head.appendChild(refreshBtn);
  const viewSelect = el('select', 'world-input world-knowledge-view');
  for (const view of VIEWS) {
    const option = el('option', '', view.label);
    option.value = view.key;
    viewSelect.appendChild(option);
  }
  viewSelect.value = VIEWS[0].key;
  const viewField = field('查看视角', viewSelect);
  viewField.className = 'world-field world-knowledge-view-field';
  const noteEl = el('p', 'world-note', '按当前视角显示可见知识；查看与视角切换额外模型调用 0 次。');
  const statusEl = el('div', 'world-status', '展开后读取当前存档的可见知识。');
  statusEl.setAttribute('role', 'status');

  const factsTitle = el('h3', 'world-section-title', '可见事实');
  const factsList = el('ul', 'world-list world-knowledge-facts');
  const speechTitle = el('h3', 'world-section-title', '可见台词');
  const speechList = el('ul', 'world-list world-knowledge-speech');
  const conflictsTitle = el('h3', 'world-section-title', '可见冲突');
  const conflictsList = el('ul', 'world-list world-knowledge-conflicts');
  const proposalsTitle = el('h3', 'world-section-title', '可见提议');
  const proposalsList = el('ul', 'world-list world-knowledge-proposals');

  for (const node of [head, viewField, noteEl, statusEl, factsTitle, factsList,
    speechTitle, speechList, conflictsTitle, conflictsList, proposalsTitle, proposalsList]) {
    body.appendChild(node);
  }
  root.appendChild(body);

  const actionsTitle = el('h3', 'world-section-title', '桌面快捷操作');
  const actionsHint = el('p', 'world-hint', '快捷操作仅在桌面可信窗口提交，不调用模型；目标版本留空时沿用已加载事实版本。');
  const factIdInput = el('input', 'world-input world-knowledge-fact-id');
  factIdInput.value = '';
  const subjectInput = el('input', 'world-input world-knowledge-subject');
  subjectInput.value = '';
  const predicateInput = el('input', 'world-input world-knowledge-predicate');
  predicateInput.value = '';
  const valueInput = el('input', 'world-input world-knowledge-value');
  valueInput.value = '';
  const speakerInput = el('input', 'world-input world-knowledge-speaker');
  speakerInput.value = '';
  const speechInput = el('input', 'world-input world-knowledge-speech');
  speechInput.value = '';
  const revisionInput = el('input', 'world-input world-knowledge-revision');
  revisionInput.value = '';
  const targetFactInput = el('input', 'world-input world-knowledge-target-fact');
  targetFactInput.value = '';
  const recordFactBtn = button('world-btn world-knowledge-record-fact', '记录事实');
  const recordSpeechBtn = button('world-btn world-knowledge-record-speech', '记录台词');
  const lockBtn = button('world-btn world-knowledge-lock', '锁定');
  const unlockBtn = button('world-btn world-knowledge-unlock', '解锁');
  const proposeBtn = button('world-btn world-knowledge-propose', '提交提议');
  const factForm = el('div', 'world-form world-knowledge-form');
  for (const node of [field('事实 ID', factIdInput), field('主体', subjectInput),
    field('谓词', predicateInput), field('值', valueInput), recordFactBtn]) factForm.appendChild(node);
  const speechForm = el('div', 'world-form world-knowledge-form');
  for (const node of [field('说话者', speakerInput), field('台词', speechInput), recordSpeechBtn]) speechForm.appendChild(node);
  const mutateForm = el('div', 'world-form world-knowledge-form');
  for (const node of [field('目标事实 ID', targetFactInput), field('目标版本', revisionInput),
    lockBtn, unlockBtn, proposeBtn]) mutateForm.appendChild(node);
  for (const node of [actionsTitle, actionsHint, factForm, speechForm, mutateForm]) {
    body.appendChild(node);
  }

  const writeInputs = [factIdInput, subjectInput, predicateInput, valueInput,
    speakerInput, speechInput, targetFactInput, revisionInput];
  const writeButtons = [recordFactBtn, recordSpeechBtn, lockBtn, unlockBtn, proposeBtn];
  const emptyState = session => ({
    session, scope: '', kind: 'idle', minute: 0, version: 0, facts: [], speech: [], conflicts: [], proposals: []
  });
  let state = emptyState('');
  let notice = '';
  let seq = 0;
  // One desktop channel has one active session. Serialize actual requests and
  // discard superseded reads or writes before they reach the host.
  let inFlight = null;
  let applying = false;
  async function exchange(payload, ticket) {
    while (inFlight) await inFlight;
    if (ticket !== seq || session() !== payload.sessionId) return null;
    const result = Promise.resolve(request(payload));
    inFlight = result.then(() => {}, () => {}).finally(() => { inFlight = null; });
    return result;
  }
  const session = () => {
    try { const value = currentSession?.(); return typeof value === 'string' ? value : ''; } catch { return ''; }
  };
  const isBusy = () => {
    try { return busy?.() === true; } catch { return true; }
  };
  const currentView = () => VIEW_BY_KEY[viewSelect.value] || VIEWS[0];
  const trusted = event => event?.isTrusted === true;
  const keyText = raw => {
    const value = String(raw ?? '').trim();
    return value.length > 0 && value.length <= 256 && !/[\x00-\x1f\x7f]/.test(value) ? value : null;
  };
  const speechText = raw => {
    const value = String(raw ?? '').trim();
    return value.length > 0 && value.length <= 4096 ? value : null;
  };

  function fillList(list, rows, emptyText) {
    const nodes = rows.map(text => el('li', 'world-item', text));
    if (!nodes.length) nodes.push(el('li', 'world-empty', emptyText));
    list.replaceChildren(...nodes);
  }
  function renderProposals(rows, locked, ready) {
    const nodes = rows.map(proposal => {
      const item = el('li', 'world-item world-knowledge-proposal');
      const summary = `${proposal.proposalId} → ${proposal.targetFactId} = ${proposal.value}`
        + ` · 目标版本 ${proposal.baseRevision} · ${proposalStatusLabel(proposal.status)}`
        + (proposal.evidence ? ` · 依据 ${proposal.evidence}` : '');
      item.appendChild(el('span', 'world-knowledge-proposal-text', summary));
      if (proposal.status === 'proposed') {
        const accept = button('world-btn world-knowledge-accept', '接受');
        accept.disabled = locked || !ready;
        accept.addEventListener('click', event => { if (trusted(event)) decide(proposal, 'accepted'); });
        const reject = button('world-btn world-knowledge-reject', '拒绝');
        reject.disabled = locked || !ready;
        reject.addEventListener('click', event => { if (trusted(event)) decide(proposal, 'rejected'); });
        item.appendChild(accept);
        item.appendChild(reject);
      }
      return item;
    });
    if (!nodes.length) nodes.push(el('li', 'world-empty', '暂无可见提议'));
    proposalsList.replaceChildren(...nodes);
  }
  function renderEmptyLists() {
    fillList(factsList, [], '暂无可见事实');
    fillList(speechList, [], '暂无可见台词');
    fillList(conflictsList, [], '暂无可见冲突');
    fillList(proposalsList, [], '暂无可见提议');
  }
  function render() {
    const s = session();
    root.hidden = !s;
    const ready = !!s && state.session === s && state.kind === 'ready';
    const locked = applying || isBusy();
    viewSelect.disabled = applying;
    refreshBtn.disabled = applying;
    for (const control of writeInputs) control.disabled = locked || !ready;
    for (const control of writeButtons) control.disabled = locked || !ready;
    if (!s) {
      clockEl.textContent = '尚未读取知识视图';
      statusEl.textContent = notice || '请选择存档后查看可见知识。';
      renderEmptyLists();
      return;
    }
    if (state.session !== s || state.kind === 'idle') {
      clockEl.textContent = '尚未读取知识视图';
      statusEl.textContent = notice || '展开或刷新后读取当前存档的可见知识。';
      renderEmptyLists();
      return;
    }
    if (state.kind === 'loading') {
      clockEl.textContent = '读取中…';
      statusEl.textContent = notice || '正在读取可见知识…';
      renderEmptyLists();
      return;
    }
    if (state.kind === 'error') {
      clockEl.textContent = '读取失败';
      statusEl.textContent = notice || ERRORS.default;
      renderEmptyLists();
      return;
    }
    clockEl.textContent = `故事时间 第 ${state.minute} 分钟 · 版本 ${state.version}`;
    statusEl.textContent = notice || `视角：${currentView().label} · 仅显示该视角可见内容`;
    fillList(factsList, state.facts.map(fact =>
      `${fact.factId} · ${fact.subject}.${fact.predicate} = ${fact.value} · ${fact.locked ? '已锁定' : '未锁定'}`), '暂无可见事实');
    fillList(speechList, state.speech.map(line =>
      `${line.speaker} · 第 ${line.minute} 分钟：${line.text}`), '暂无可见台词');
    fillList(conflictsList, state.conflicts.map(item =>
      `${item.left} ↔ ${item.right} · 第 ${item.from} 分钟${item.to === null ? ' 起' : ` 至 ${item.to} 分钟`}`), '暂无可见冲突');
    renderProposals(state.proposals, locked, ready);
  }

  async function refresh() {
    const s = session();
    if (applying) return null;
    const ticket = ++seq;
    if (!s) { state = emptyState(''); notice = ''; render(); return null; }
    const view = currentView();
    state = { ...emptyState(s), kind: 'loading' };
    notice = '';
    render();
    try {
      const raw = await exchange({ action: 'inspect', sessionId: s, present: [...view.present] }, ticket);
      if (raw === null || ticket !== seq || session() !== s) return null;
      const parsed = normalize(raw, s);
      if (ticket !== seq || session() !== s) return null;
      state = { ...parsed, kind: 'ready' };
      notice = '';
      render();
      return parsed;
    } catch (err) {
      if (ticket !== seq || session() !== s) return null;
      state = { ...emptyState(s), kind: 'error' };
      notice = errorText(err);
      render();
      return null;
    }
  }

  function reset() {
    seq++;
    viewSelect.value = VIEWS[0].key;
    for (const input of writeInputs) input.value = '';
    applying = false;
    notice = '';
    state = emptyState('');
    render();
  }

  function guardWrite() {
    const s = session();
    if (!s) { notice = '请先选择存档。'; render(); return null; }
    if (applying || isBusy()) { notice = ERRORS.busy; render(); return null; }
    if (state.session !== s || state.kind !== 'ready' || !state.scope) {
      notice = '请先手动刷新知识视图后再操作。';
      render();
      return null;
    }
    return s;
  }
  async function writeAction(build) {
    const s = guardWrite();
    if (!s) return null;
    const payload = build(s);
    if (!payload) { notice = ERRORS.invalid_shape; render(); return null; }
    const ticket = ++seq;
    applying = true;
    notice = '';
    render();
    try {
      const raw = await exchange(payload, ticket);
      if (raw === null || ticket !== seq || session() !== s) return null;
      const parsed = normalize(raw, s);
      if (ticket !== seq || session() !== s) return null;
      state = { ...parsed, kind: 'ready' };
      notice = '';
      return parsed;
    } catch (err) {
      if (ticket !== seq || session() !== s) return null;
      notice = errorText(err);
      return null;
    } finally {
      if (ticket === seq) { applying = false; render(); }
    }
  }
  function parseRevision(raw, factId) {
    const trimmed = String(raw ?? '').trim();
    if (trimmed === '') {
      const fact = state.facts.find(item => item.factId === factId);
      return fact && fact.revision > 0 ? fact.revision : null;
    }
    const parsed = Number(trimmed);
    return Number.isSafeInteger(parsed) && parsed >= 1 ? parsed : null;
  }

  function recordFact() {
    return writeAction(s => {
      const factId = keyText(factIdInput.value);
      const subject = keyText(subjectInput.value);
      const predicate = keyText(predicateInput.value);
      const value = keyText(valueInput.value);
      if (!factId || !subject || !predicate || !value) return null;
      return { action: 'recordFact', sessionId: s, scope: state.scope, present: [...currentView().present],
        factId, subject, predicate, value };
    });
  }
  function recordSpeech() {
    return writeAction(s => {
      const speaker = keyText(speakerInput.value);
      const text = speechText(speechInput.value);
      if (!speaker || !text) return null;
      return { action: 'recordSpeech', sessionId: s, scope: state.scope, present: [...currentView().present],
        speaker, text };
    });
  }
  function mutateFact(action) {
    return writeAction(s => {
      const factId = keyText(targetFactInput.value);
      const baseRevision = factId ? parseRevision(revisionInput.value, factId) : null;
      if (!factId || baseRevision === null) return null;
      return { action, sessionId: s, scope: state.scope, present: [...currentView().present], factId, baseRevision };
    });
  }
  function proposeFact() {
    return writeAction(s => {
      const targetFactId = keyText(targetFactInput.value);
      const baseRevision = targetFactId ? parseRevision(revisionInput.value, targetFactId) : null;
      const value = keyText(valueInput.value);
      if (!targetFactId || baseRevision === null || !value) return null;
      return { action: 'propose', sessionId: s, scope: state.scope, present: [...currentView().present],
        targetFactId, baseRevision, value };
    });
  }
  function decide(proposal, decision) {
    return writeAction(s => {
      if (!proposal || !keyText(proposal.proposalId) || !keyText(proposal.targetFactId)) return null;
      if (decision !== 'accepted' && decision !== 'rejected') return null;
      return { action: 'decide', sessionId: s, scope: state.scope, present: [...currentView().present],
        proposalId: proposal.proposalId, targetFactId: proposal.targetFactId,
        baseRevision: proposal.baseRevision, decision };
    });
  }

  refreshBtn.addEventListener('click', event => { if (trusted(event)) refresh(); });
  viewSelect.addEventListener('change', () => refresh());
  recordFactBtn.addEventListener('click', event => { if (trusted(event)) recordFact(); });
  recordSpeechBtn.addEventListener('click', event => { if (trusted(event)) recordSpeech(); });
  lockBtn.addEventListener('click', event => { if (trusted(event)) mutateFact('lock'); });
  unlockBtn.addEventListener('click', event => { if (trusted(event)) mutateFact('unlock'); });
  proposeBtn.addEventListener('click', event => { if (trusted(event)) proposeFact(); });
  root.addEventListener('toggle', () => {
    const open = root.open === true || root.hasAttribute?.('open') === true;
    if (open) refresh();
  });

  render();
  return { refresh, reset };
}
