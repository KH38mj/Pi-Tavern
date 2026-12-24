// W5 world state panel. Builds every node with createElement/textContent (no
// innerHTML), exposes no globals, and writes only through the injected desktop
// request transport. Local rule actions add 0 model calls.

const RULES = Object.freeze({
  'clock.advance': Object.freeze({ label: '推进时钟（分钟）', subject: 'none', min: 1, max: 525600 }),
  'letter.left': Object.freeze({ label: '留下信件（48 小时）', subject: 'text', min: 0, max: 0 }),
  'letter.returned': Object.freeze({ label: '取回信件', subject: 'text', min: 0, max: 0 }),
  'task.scheduled': Object.freeze({ label: '安排定时任务', subject: 'text', min: 1, max: 525600 }),
  'task.cancelled': Object.freeze({ label: '取消定时任务', subject: 'text', min: 0, max: 0 }),
  'item.changed': Object.freeze({ label: '物品数量变更', subject: 'text', min: -1000000, max: 1000000 })
});
const RULE_ORDER = Object.freeze([
  'clock.advance', 'letter.left', 'letter.returned', 'task.scheduled', 'task.cancelled', 'item.changed'
]);
const EVENT_LABELS = Object.freeze({
  'clock.advance': '时钟推进',
  'letter.left': '留下信件',
  'letter.returned': '取回信件',
  'letter.delivered': '信件送达',
  'task.scheduled': '安排任务',
  'task.cancelled': '取消任务',
  'task.settled': '任务到期',
  'item.compensated': '撤销物品变更',
  'item.changed': '物品变更'
});
const JOB_STATUS = Object.freeze({
  pending: '待触发', settled: '已结算', cancelled: '已取消', delivered: '已送达'
});
const SUBJECT_RE = /^[\u4e00-\u9fffA-Za-z0-9_-]{1,48}$/;
const ERRORS = Object.freeze({
  invalid_shape: '参数不合法：请检查所选动作、对象和数量。',
  denied: '当前窗口或存档无权修改世界状态。',
  stale_target: '世界状态已变化，本次未执行；请手动刷新后重试。',
  rule_conflict: '规则冲突，本次未执行；请手动刷新后检查状态。',
  busy: '当前正忙，请稍后再试。',
  default: '世界状态请求失败，请刷新核对结果，避免重复操作。'
});

function errorText(err) {
  const status = Number(err?.status);
  const code = String(err?.code || '');
  if (code === 'rule_conflict') return ERRORS.rule_conflict;
  if (status === 400 || code === 'invalid_shape') return ERRORS.invalid_shape;
  if (status === 403 || code === 'denied') return ERRORS.denied;
  if (status === 409 || code === 'stale_target') return ERRORS.stale_target;
  return ERRORS.default;
}

function safeInt(value) {
  return Number.isSafeInteger(value) ? value : null;
}

function normalize(raw, sessionId) {
  if (!raw || typeof raw !== 'object' || raw.sessionId !== sessionId) throw { status: 500 };
  const scope = typeof raw.scope === 'string' ? raw.scope.trim() : '';
  const minute = safeInt(raw.minute);
  const version = safeInt(raw.version);
  if (!scope || minute === null || minute < 0 || version === null || version < 0) throw { status: 500 };
  const jobs = (Array.isArray(raw.jobs) ? raw.jobs : [])
    .filter(job => job && typeof job === 'object' && job.id !== undefined)
    .map(job => ({
      id: String(job.id),
      dueAt: safeInt(job.dueAt),
      status: typeof job.status === 'string' ? job.status : ''
    }));
  const items = (Array.isArray(raw.items) ? raw.items : [])
    .filter(item => item && typeof item === 'object' && item.id !== undefined && safeInt(item.count) !== null)
    .map(item => ({ id: String(item.id), count: item.count }));
  const recent = (Array.isArray(raw.recent) ? raw.recent : [])
    .filter(ev => ev && typeof ev === 'object')
    .slice(0, 12)
    .map(ev => ({
      rule: typeof ev.rule === 'string' ? ev.rule : '',
      subject: typeof ev.subject === 'string' ? ev.subject : '',
      minute: safeInt(ev.minute) ?? 0,
      amount: safeInt(ev.amount) ?? 0
    }));
  return { session: sessionId, scope, minute, version, jobs, items, recent };
}

export function eventLabel(rule) {
  return EVENT_LABELS[rule] || rule || '未知事件';
}

export function jobStatusLabel(status) {
  return JOB_STATUS[status] || status || '状态未知';
}

export function validateAction(rule, subjectRaw, amountRaw) {
  const def = RULES[rule];
  if (!def) return null;
  const subject = def.subject === 'none' ? '' : String(subjectRaw ?? '').trim();
  if (def.subject === 'text' && !SUBJECT_RE.test(subject)) return null;
  const amount = Number(String(amountRaw ?? '').trim());
  if (!Number.isSafeInteger(amount)) return null;
  if (def.min === 0 && def.max === 0) {
    if (amount !== 0) return null;
  } else if (amount < def.min || amount > def.max) return null;
  if (rule === 'item.changed' && amount === 0) return null;
  return { rule, subject, amount };
}

export function setupWorld({ root, request, current, busy } = {}) {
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

  const body = el('div', 'world-body');
  const head = el('div', 'world-head');
  const clockEl = el('span', 'world-clock', '尚未读取世界状态');
  const refreshBtn = button('world-btn', '刷新');
  head.appendChild(clockEl);
  head.appendChild(refreshBtn);
  const noteEl = el('p', 'world-note', '规则在本地结算，额外模型调用 0 次。');
  const statusEl = el('div', 'world-status', '展开后读取本局世界状态。');
  statusEl.setAttribute('role', 'status');

  const ruleSelect = el('select', 'world-input');
  for (const rule of RULE_ORDER) {
    const option = el('option', '', RULES[rule].label);
    option.value = rule;
    ruleSelect.appendChild(option);
  }
  ruleSelect.value = RULE_ORDER[0];
  const subjectInput = el('input', 'world-input');
  subjectInput.value = '';
  const amountInput = el('input', 'world-input');
  amountInput.value = '1';
  const applyBtn = button('world-btn world-apply', '执行');
  const form = el('div', 'world-form');
  form.appendChild(field('动作', ruleSelect));
  form.appendChild(field('对象 ID', subjectInput));
  form.appendChild(field('数量 / 分钟', amountInput));
  form.appendChild(applyBtn);
  const hintEl = el('p', 'world-hint', '');

  const jobsTitle = el('h3', 'world-section-title', '定时任务');
  const jobsList = el('ul', 'world-list');
  const itemsTitle = el('h3', 'world-section-title', '库存');
  const itemsList = el('ul', 'world-list');
  const recentTitle = el('h3', 'world-section-title', '最近变化');
  const recentList = el('ol', 'world-list world-recent');
  for (const node of [head, noteEl, statusEl, form, hintEl, jobsTitle, jobsList, itemsTitle, itemsList, recentTitle, recentList]) {
    body.appendChild(node);
  }
  root.appendChild(body);

  const emptyState = session => ({
    session, kind: 'idle', scope: '', minute: 0, version: 0, jobs: [], items: [], recent: [], error: ''
  });
  let state = emptyState('');
  let seq = 0;
  // One desktop channel has one active scope. Serialize actual requests, not
  // just rendering, and discard superseded reads before they reach the host.
  let inFlight = null;
  async function exchange(body, ticket) {
    while (inFlight) await inFlight;
    if (seq !== ticket || session() !== body.sessionId) return null;
    const result = Promise.resolve(request(body));
    inFlight = result.then(() => {}, () => {}).finally(() => { inFlight = null; });
    return result;
  }
  let applying = false;
  const session = () => {
    try { const value = current?.(); return typeof value === 'string' ? value : ''; } catch { return ''; }
  };
  const isBusy = () => {
    try { return busy?.() === true; } catch { return true; }
  };
  const trusted = e => e?.isTrusted === true;
  const isOpen = () => root.open === true || root.hasAttribute?.('open') === true;

  function fillList(list, rows, emptyText) {
    const nodes = rows.map(text => el('li', 'world-item', text));
    if (!nodes.length) nodes.push(el('li', 'world-empty', emptyText));
    list.replaceChildren(...nodes);
  }

  function render() {
    const s = session();
    root.hidden = !s;
    const ready = !!s && state.session === s && state.kind === 'ready';
    const locked = applying || isBusy();
    const def = RULES[ruleSelect.value] || RULES[RULE_ORDER[0]];
    ruleSelect.disabled = locked;
    subjectInput.disabled = locked || def.subject === 'none';
    amountInput.disabled = locked || (def.min === 0 && def.max === 0);
    applyBtn.disabled = locked || !ready || !state.scope;
    refreshBtn.disabled = applying;
    hintEl.textContent = def.subject === 'none'
      ? '对象留空；数量为 1–525600 分钟。'
      : def.min === 0 && def.max === 0
        ? '对象为 1–48 位汉字、字母、数字、下划线或短横线；数量固定为 0。'
        : def.min < 0
          ? '填写物品名。正数增加，负数扣除，库存不能小于 0。'
          : '填写任务名和等待分钟数（1–525600）。';
    if (!s) {
      clockEl.textContent = '尚未读取世界状态';
      statusEl.textContent = '请选择存档后查看世界状态。';
      fillList(jobsList, [], '暂无定时任务');
      fillList(itemsList, [], '暂无库存');
      fillList(recentList, [], '暂无因果记录');
      return;
    }
    if (state.session !== s || state.kind === 'idle') {
      clockEl.textContent = '尚未读取世界状态';
      statusEl.textContent = '展开或刷新后读取当前存档的世界状态。';
      fillList(jobsList, [], '暂无定时任务');
      fillList(itemsList, [], '暂无库存');
      fillList(recentList, [], '暂无因果记录');
      return;
    }
    if (state.kind === 'loading') {
      clockEl.textContent = '读取中…';
      statusEl.textContent = '正在读取世界状态…';
    } else if (state.kind === 'error') {
      clockEl.textContent = '读取失败';
      statusEl.textContent = state.error || ERRORS.default;
    } else {
      clockEl.textContent = `故事时间 第 ${state.minute} 分钟`;
      statusEl.textContent = state.error || `版本 ${state.version} · 仅影响当前存档与候选`;
    }
    fillList(jobsList, state.kind === 'ready' ? state.jobs.map(job =>
      `${job.id} · ${jobStatusLabel(job.status)}${job.dueAt === null ? ' · 到期时间未知' : ` · 到期第 ${job.dueAt} 分钟`}`) : [], '暂无定时任务');
    fillList(itemsList, state.kind === 'ready' ? state.items.map(item => `${item.id} × ${item.count}`) : [], '暂无库存');
    fillList(recentList, state.kind === 'ready' ? state.recent.map(ev =>
      `${eventLabel(ev.rule)}${ev.subject ? ` ${ev.subject}` : ''} · 第 ${ev.minute} 分钟${ev.amount ? ` · ${ev.amount > 0 ? '+' : ''}${ev.amount}` : ''}`) : [], '暂无因果记录');
  }

  async function refresh() {
    const s = session();
    if (applying) return null;
    const ticket = ++seq;
    if (!s) { state = emptyState(''); render(); return null; }
    state = { ...emptyState(s), kind: 'loading' };
    render();
    try {
      const parsed = normalize(await exchange({ action: 'status', sessionId: s }, ticket), s);
      if (ticket !== seq || session() !== s) return null;
      state = { ...parsed, kind: 'ready', error: '' };
      render();
      return parsed;
    } catch (err) {
      if (ticket !== seq || session() !== s) return null;
      state = { ...emptyState(s), kind: 'error', error: errorText(err) };
      render();
      return null;
    }
  }

  function reset() {
    seq++;
    ruleSelect.value = RULE_ORDER[0];
    subjectInput.value = '';
    amountInput.value = '1';
    applying = false;
    state = emptyState('');
    render();
  }

  async function onApply(e) {
    if (!trusted(e)) return;
    const s = session();
    if (!s) { render(); statusEl.textContent = '请先选择存档。'; return; }
    if (applying || isBusy()) { statusEl.textContent = ERRORS.busy; return; }
    if (state.session !== s || state.kind !== 'ready' || !state.scope) {
      statusEl.textContent = '请先手动刷新世界状态后再执行。';
      return;
    }
    const action = validateAction(ruleSelect.value, subjectInput.value, amountInput.value);
    if (!action) { statusEl.textContent = ERRORS.invalid_shape; return; }
    const scope = state.scope;
    const ticket = ++seq;
    applying = true;
    render();
    try {
      const raw = await exchange({
        action: 'apply', sessionId: s, scope, rule: action.rule, subject: action.subject, amount: action.amount
      }, ticket);
      if (ticket !== seq || session() !== s) return;
      state = { ...normalize(raw, s), kind: 'ready', error: '' };
    } catch (err) {
      if (ticket !== seq || session() !== s) return;
      const keepScope = Number(err?.status) === 400 && !!state.scope;
      state = { ...state, scope: keepScope ? state.scope : '', kind: 'ready', error: errorText(err) };
    } finally {
      if (ticket === seq) { applying = false; render(); }
    }
  }

  refreshBtn.addEventListener('click', e => {
    if (!trusted(e)) return;
    refresh();
  });
  applyBtn.addEventListener('click', onApply);
  ruleSelect.addEventListener('change', () => {
    const def = RULES[ruleSelect.value] || RULES[RULE_ORDER[0]];
    if (def.subject === 'none') subjectInput.value = '';
    if (def.min === 0 && def.max === 0) amountInput.value = '0';
    else if (amountInput.value === '0' || amountInput.value === '') amountInput.value = '1';
    render();
  });
  root.addEventListener('toggle', () => {
    if (isOpen()) refresh();
  });

  render();
  return { refresh, reset };
}
