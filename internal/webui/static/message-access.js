// The frame sees a copy of its page, never a native credential or lease handle.
const send = window.__ptClaimMessageChannel?.();

export function setupMessageAccess({ current, mount, notice }) {
  const button = document.getElementById('btnMessageWrite');
  let lease, bound, timer, busy = false, epoch = 0;
  async function request(payload) {
    const response = await send(JSON.stringify(payload));
    if (!response.ok) throw new Error('消息页授权或版本已失效，请重新打开存档。');
    return response.json();
  }
  function render() {
    const { sessionId, sourceVersion, turnId, sending } = current();
    const visible = !!(send && sessionId && sourceVersion && turnId);
    button.closest('[data-message-access]').hidden = !visible;
    button.hidden = !visible;
    button.disabled = busy || (!lease && sending);
    button.setAttribute('aria-pressed', String(!!lease));
    button.textContent = lease ? '撤销消息页写入' : '允许本局写入消息页';
  }
  function drop(remount = false) {
    epoch++;
    clearTimeout(timer);
    const previous = lease;
    lease = bound = null;
    render();
    if (!previous) return;
    request({ action: 'revoke', grantId: previous.grantId }).catch(() => {
      notice('本窗口已停止转发，未收到服务器撤权确认。');
    });
    if (remount) mount();
  }
  function matches(l) {
    const c = current();
    return l && l.sessionId === c.sessionId && l.generation === c.generation &&
      c.sourceVersion === l.sourceVersion && Date.now() < l.expiresAt;
  }
  async function bind() {
    const l = lease;
    if (!l) return;
    if (!matches(l)) return drop(true);
    const { turnId } = current(), ticket = ++epoch;
    bound = null;
    try {
      const { frameHandle, page } = await request({ action: 'bind', grantId: l.grantId,
        sessionId: l.sessionId, sourceVersion: l.sourceVersion, turnId });
      if (epoch !== ticket) return;
      if (!matches(l) || turnId !== current().turnId) return drop(true);
      // A navigation can keep the same WindowProxy. Bind to this document, not just the iframe.
      const documentId = crypto.randomUUID();
      const frame = mount(page, documentId);
      bound = { page, frameHandle, frame, documentId };
    } catch (err) {
      if (ticket === epoch) { drop(true); notice(err.message); }
    }
  }
  button.addEventListener('click', async e => {
    if (!send || busy || !e.isTrusted || !navigator.userActivation.isActive) return;
    if (lease) return drop(true);
    const c = current();
    if (!c.sessionId || !c.sourceVersion || !c.turnId || c.sending) return;
    const ticket = ++epoch;
    busy = true;
    render();
    try {
      const { grantId, expiresAt } = await request({ action: 'grant', sessionId: c.sessionId,
        sourceVersion: c.sourceVersion, turnId: c.turnId });
      const l = { ...c, grantId, expiresAt };
      if (epoch !== ticket || !matches(l) || current().turnId !== c.turnId || current().sending) {
        await request({ action: 'revoke', grantId });
        return;
      }
      lease = l;
      timer = setTimeout(() => drop(true), Math.max(0, expiresAt - Date.now()));
      await bind();
    } catch (err) { notice(err.message); }
    finally { busy = false; render(); }
  });
  async function write(frame, d) {
    const b = bound, l = lease, denied = { ok: false };
    if (!b || d.documentId !== b.documentId || frame !== b.frame || !matches(l) || current().sending || b.busy) return denied;
    const { turnId, slot, candidateId, selectionEpoch, revision } = b.page;
    if (turnId !== current().turnId || turnId !== d.turnId || slot !== d.slot || revision !== d.baseRevision ||
        !['message.initialize', 'message.replace'].includes(d.action)) return denied;
    b.busy = true;
    try {
      if (typeof d.valueJSON !== 'string' || d.valueJSON.length > 262144) return denied;
      const value = JSON.parse(d.valueJSON);
      if (JSON.stringify(value) !== d.valueJSON) return denied;
      const operationId = crypto.randomUUID();
      const { receipt } = await request({ action: 'write', sourceVersion: l.sourceVersion,
        frameHandle: b.frameHandle, write: { version: 1, sessionId: l.sessionId, turnId, candidateId,
          selectionEpoch, operationId, baseRevision: revision, action: d.action, value } });
      if (bound !== b || !matches(l) || receipt?.operationId !== operationId || receipt.revision !== revision + 1) return denied;
      b.page.revision = receipt.revision;
      return { ok: true, operationId, revision: receipt.revision };
    } catch {
      if (bound === b) { drop(true); notice('未确认消息页写入，已暂停授权。请重新载入核对。'); }
      return denied;
    } finally { b.busy = false; }
  }
  window.addEventListener('pagehide', () => drop());
  return { render, drop, write, bind, enabled: () => !!lease };
}
