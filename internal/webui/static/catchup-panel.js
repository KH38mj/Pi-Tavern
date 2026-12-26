// W3 catchup authorization panel. The desktop preload transport is injected;
// without it the panel stays hidden and never reports a usable scope.
const DEFAULTS = Object.freeze({
  calls: 8, batchInput: 8192, batchOutput: 512, totalInput: 65536, wallSeconds: 120, minutes: 30
});
const BOUNDS = Object.freeze({
  calls: [1, 64], batchInput: [256, 100000], batchOutput: [128, 2048],
  totalInput: [256, 2000000], wallSeconds: [5, 600], minutes: [1, 1440]
});
const INPUT_IDS = Object.freeze({
  calls: 'catchupCallsInput', batchInput: 'catchupBatchInputInput', batchOutput: 'catchupBatchOutputInput',
  totalInput: 'catchupTotalInputInput', wallSeconds: 'catchupWallSecondsInput', minutes: 'catchupMinutesInput'
});
const ERRORS = Object.freeze({
  denied: '仅本机桌面窗口可授权或撤销追赶。',
  invalid_shape: '额度或参数无效，请检查各项范围后重试。',
  unavailable: '当前不可用：请先保存策略、确认已知窗口与默认模型，并选择正式非无痕存档。',
  default: '追赶授权请求失败，请稍后重试。'
});

function errorText(err) {
  const code = String(err?.code || err?.message || '');
  const status = Number(err?.status);
  if (status === 403 || code === 'denied') return ERRORS.denied;
  if (status === 400 || code === 'invalid_shape') return ERRORS.invalid_shape;
  if (status === 409 || code === 'unavailable') return ERRORS.unavailable;
  return ERRORS.default;
}

function parseStatus(raw) {
  if (!raw || typeof raw !== 'object' || raw.ok !== true) {
    throw Object.assign(new Error('unavailable'), { code: 'unavailable' });
  }
  const scope = typeof raw.scope === 'string' ? raw.scope.trim() : '';
  if (!scope) throw Object.assign(new Error('unavailable'), { code: 'unavailable' });
  return {
    scope,
    model: typeof raw.model === 'string' ? raw.model : '',
    protocol: typeof raw.protocol === 'string' ? raw.protocol : '',
    window: Number.isInteger(raw.window) && raw.window > 0 ? raw.window : 0,
    pending: raw.pending === true,
    active: raw.active === true && raw.pending !== true,
    remainingCalls: Number.isInteger(raw.remainingCalls) && raw.remainingCalls >= 0 ? raw.remainingCalls : 0,
    remainingInput: Number.isInteger(raw.remainingInput) && raw.remainingInput >= 0 ? raw.remainingInput : 0,
    expiresAt: Number.isFinite(raw.expiresAt) && raw.expiresAt > 0 ? Number(raw.expiresAt) : 0
  };
}

function formatTime(ms) {
  if (!Number.isFinite(ms) || ms <= 0) return '时间未知';
  const d = new Date(ms);
  const pad = n => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const emptyState = () => ({
  session: '', kind: 'idle', scope: '', model: '', protocol: '', window: 0,
  active: false, remainingCalls: 0, remainingInput: 0, expiresAt: 0, error: ''
});

export function setupCatchup({ send, current, notice } = {}) {
  const enabled = typeof send === 'function';
  const byId = id => (typeof document !== 'undefined' ? document.getElementById(id) : null);
  const panel = byId('catchupPanel');
  const webNotice = byId('catchupWebNotice');
  const grantBtn = byId('btnCatchupGrant');
  const revokeBtn = byId('btnCatchupRevoke');
  const checkBtn = byId('btnCatchupCheck');
  const statusEl = byId('catchupStatus');
  const summaryEl = byId('catchupSummary');
  const tier2El = byId('catchupTier2Input');
  const inputs = {};
  for (const [key, id] of Object.entries(INPUT_IDS)) {
    const el = byId(id);
    inputs[key] = el;
    if (el && enabled && (el.value === '' || el.value === undefined)) el.value = String(DEFAULTS[key]);
  }
  if (tier2El) tier2El.checked = tier2El.checked === true;
  let state = emptyState();
  let busy = false;
  let seq = 0;

  const session = () => {
    let value;
    try { value = current?.(); } catch { value = ''; }
    return typeof value === 'string' ? value.trim() : '';
  };
  const notify = text => { if (typeof notice === 'function') notice(text); };
  const activeNow = () => {
    const s = session();
    return !!(enabled && s && state.session === s && state.active && state.scope &&
      (!state.expiresAt || state.expiresAt > Date.now()));
  };
  const pendingNow = () => state.session === session() && state.pending && state.expiresAt > Date.now();
  const readLimits = () => {
    const limits = { tier2: tier2El?.checked === true };
    for (const [key, [min, max]] of Object.entries(BOUNDS)) {
      const el = inputs[key];
      const value = el ? Number(el.value) : DEFAULTS[key];
      if (!Number.isInteger(value) || value < min || value > max) return null;
      limits[key] = value;
    }
    return limits;
  };
  const trustedClick = e => e?.isTrusted === true && globalThis.navigator?.userActivation?.isActive === true;

  function render() {
    if (panel) panel.hidden = !enabled;
    if (webNotice) webNotice.hidden = enabled;
    const s = session();
    const hasSession = !!s && enabled;
    const same = hasSession && state.session === s;
    const active = activeNow();
    if (grantBtn) {
      grantBtn.disabled = busy || !hasSession || active || pendingNow();
      grantBtn.setAttribute?.('aria-pressed', String(active));
    }
    if (revokeBtn) revokeBtn.disabled = busy || !hasSession || (!active && !pendingNow());
    if (checkBtn) checkBtn.disabled = busy || !hasSession;
    for (const el of Object.values(inputs)) if (el) el.disabled = busy;
    if (tier2El) tier2El.disabled = busy;
    if (statusEl) {
      if (!enabled) statusEl.textContent = '仅桌面窗口可授权长聊追赶。';
      else if (!s) statusEl.textContent = '请选择正式存档后检查本局追赶资格。';
      else if (!same) statusEl.textContent = '请点击「检查」读取本局追赶授权。';
      else if (state.kind === 'loading') statusEl.textContent = '正在读取本局追赶授权…';
      else if (state.kind === 'error') statusEl.textContent = `不可用：${state.error}`;
      else if (pendingNow()) statusEl.textContent = '本局有一批归档正在处理或等待核对。仍可撤销授权，已发请求可能计费。';
      else if (active) {
        statusEl.textContent = `已授权：剩余 ${state.remainingCalls} 次 / ${state.remainingInput} tokens，截止 ${formatTime(state.expiresAt)}（${state.model || '模型未知'} / ${state.protocol || '协议未知'} / 窗口 ${state.window || '未知'}）。`;
      } else if (state.kind === 'ready') {
        statusEl.textContent = `尚未授权（默认关闭）。当前 ${state.model || '模型未知'} / ${state.protocol || '协议未知'} / 窗口 ${state.window || '未知'}。`;
      } else statusEl.textContent = '尚未检查本局授权。';
    }
    if (summaryEl) {
      const limits = readLimits();
      summaryEl.textContent = limits
        ? `摘要为有损提要，可能产生额外费用，不保证金额上限。最坏额外调用 ${limits.calls} 次、单批输入 ${limits.batchInput} / 输出 ${limits.batchOutput} tokens、总输入 ${limits.totalInput} tokens，每次最长等待 ${limits.wallSeconds} 秒，授权时限 ${limits.minutes} 分钟。`
        : '请填写范围内整数额度。摘要为有损提要，可能产生额外费用，不保证金额上限。';
    }
  }
  async function refresh() {
    if (!enabled) { render(); return null; }
    const s = session();
    const ticket = ++seq;
    if (!s) { state = emptyState(); render(); return null; }
    state = { ...(state.session === s ? state : emptyState()), session: s, kind: 'loading', error: '' };
    render();
    try {
      const parsed = parseStatus(await send({ action: 'status', sessionId: s }));
      if (ticket !== seq || session() !== s) return null;
      state = { ...parsed, session: s, kind: 'ready', error: '' };
      render();
      return parsed;
    } catch (err) {
      if (ticket !== seq || session() !== s) return null;
      state = { ...emptyState(), session: s, kind: 'error', error: errorText(err) };
      render();
      return null;
    }
  }

  async function onGrant(e) {
    if (!trustedClick(e) || !enabled || busy) return;
    const s = session();
    if (!s) { notify('请先选择正式存档，再授权追赶。'); return; }
    const limits = readLimits();
    if (!limits) { notify(ERRORS.invalid_shape); return; }
    busy = true;
    const ticket = ++seq;
    render();
    try {
      const status = parseStatus(await send({ action: 'status', sessionId: s }));
      if (ticket !== seq || session() !== s) return;
      if ((status.active || status.pending) && status.scope) {
        state = { ...status, session: s, kind: 'ready', error: '' };
        notify('本局已有有效追赶授权，请先撤销再重新设置。');
        return;
      }
      const parsed = parseStatus(await send({ action: 'grant', sessionId: s, scope: status.scope, ...limits }));
      if (ticket !== seq || session() !== s) return;
      state = { ...parsed, session: s, kind: 'ready', error: '' };
      notify(parsed.active
        ? '已授权本局追赶：摘要有损且可能产生额外费用，注意剩余次数与时限。'
        : '授权未生效，请检查当前配置与额度。');
    } catch (err) {
      if (ticket === seq && session() === s) {
        state = { ...emptyState(), session: s, kind: 'error', error: errorText(err) };
        notify(errorText(err));
      }
    } finally {
      busy = false;
      render();
    }
  }

  async function onRevoke(e) {
    if (!trustedClick(e) || !enabled || busy) return;
    const s = session();
    if (!s || (!activeNow() && !pendingNow())) { notify('当前没有可撤销的本局追赶授权。'); return; }
    const scope = state.scope;
    busy = true;
    const ticket = ++seq;
    render();
    try {
      const parsed = parseStatus(await send({ action: 'revoke', sessionId: s, scope }));
      if (ticket !== seq || session() !== s) return;
      state = { ...parsed, session: s, kind: 'ready', error: '' };
      notify('已撤销本局追赶授权；已产生的旧费用仍保留。');
    } catch (err) {
      if (ticket === seq && session() === s) {
        state = { ...emptyState(), session: s, kind: 'error', error: errorText(err) };
        notify(errorText(err));
      }
    } finally {
      busy = false;
      render();
    }
  }

  if (grantBtn) grantBtn.addEventListener('click', onGrant);
  if (revokeBtn) revokeBtn.addEventListener('click', onRevoke);
  if (checkBtn) {
    checkBtn.addEventListener('click', async () => {
      if (!enabled || busy) return;
      await refresh();
      if (state.kind === 'error') notify(state.error);
    });
  }

  render();
  if (enabled) refresh();
  return {
    refresh,
    scope: () => (activeNow() ? state.scope : '')
  };
}
