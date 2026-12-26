// Pure state helpers for pre-delta stream retry snapshot isolation and
// per-card world_rules.json sidecar editor dirty-draft protection.
import { isTrustedBridgePolicy, bridgeIngressAllowed } from './bridge-policy.js';

export const DEFAULT_SIDECAR_TEMPLATE = JSON.stringify({ version: 1, rules: [], mirrors: [] }, null, 2);

export function cloneImmutableImages(images) {
  if (!Array.isArray(images) || !images.length) return Object.freeze([]);
  return Object.freeze(images.map(im => Object.freeze({
    dataUrl: String(im?.dataUrl || ''),
    mimeType: String(im?.mimeType || ''),
    name: String(im?.name || '')
  })));
}

export function buildRetrySnapshot({
  sessionId = '',
  content = '',
  images = [],
  model = '',
  thinkingLevel = undefined,
  regenerate = false,
  triggerExisting = false,
  fromComposer = false,
  bridgeAuth = null
} = {}) {
  const frozenBridgeAuth = bridgeAuth && typeof bridgeAuth === 'object'
    ? Object.freeze({
      frameRole: String(bridgeAuth.frameRole || ''),
      type: String(bridgeAuth.type || ''),
      capability: String(bridgeAuth.capability || ''),
      authorization: Number(bridgeAuth.authorization) || 0
    })
    : null;

  return Object.freeze({
    sessionId: String(sessionId || ''),
    content: String(content ?? ''),
    images: cloneImmutableImages(images),
    model: String(model || ''),
    thinkingLevel: thinkingLevel === undefined ? undefined : String(thinkingLevel),
    regenerate: Boolean(regenerate),
    triggerExisting: Boolean(triggerExisting),
    fromComposer: Boolean(fromComposer),
    bridgeAuth: frozenBridgeAuth
  });
}

export function validateBridgeAuth(bridgeAuth, { policyRevision = 0, settings = null } = {}) {
  if (!bridgeAuth) return { ok: true, reason: '' };
  if (bridgeAuth.authorization !== policyRevision) {
    return { ok: false, reason: 'policy_revision_changed' };
  }
  const currentPolicy = isTrustedBridgePolicy(settings) ? 'trusted' : 'sandboxed';
  if (currentPolicy === 'sandboxed' && bridgeAuth.frameRole === 'script-host' && bridgeAuth.capability) {
    return { ok: false, reason: 'policy_sandboxed' };
  }
  if (!bridgeIngressAllowed(currentPolicy, bridgeAuth.frameRole, bridgeAuth.type)) {
    return { ok: false, reason: 'ingress_denied' };
  }
  return { ok: true, reason: '' };
}

/**
 * Validates and resolves a retry attempt against the current session and live
 * permissions. Never reads current composer text/pendingImages, and never
 * reuses cached trustedSubmit or catchupScope from the original request.
 */
export function resolveRetryExecution(snapshot, {
  activeSessionId = '',
  policyRevision = 0,
  settings = null,
  eventTrusted = false,
  liveCatchupScope = ''
} = {}) {
  if (!snapshot || typeof snapshot !== 'object') {
    return { ok: false, reason: 'missing_snapshot' };
  }
  if (!activeSessionId || snapshot.sessionId !== activeSessionId) {
    return { ok: false, reason: 'session_mismatch' };
  }
  const bridgeCheck = validateBridgeAuth(snapshot.bridgeAuth, { policyRevision, settings });
  if (!bridgeCheck.ok) {
    return { ok: false, reason: 'bridge_auth_revoked', detail: bridgeCheck.reason };
  }

  const effectiveModel = snapshot.model;
  const effectiveThinkingLevel = snapshot.thinkingLevel;
  const retryTrusted = Boolean(eventTrusted) && Boolean(snapshot.fromComposer) && !snapshot.bridgeAuth;
  const scope = (retryTrusted && effectiveModel === (settings?.defaultModel || '') && liveCatchupScope)
    ? String(liveCatchupScope)
    : '';

  return {
    ok: true,
    reason: '',
    sessionId: snapshot.sessionId,
    content: snapshot.content,
    images: cloneImmutableImages(snapshot.images),
    model: effectiveModel,
    thinkingLevel: effectiveThinkingLevel,
    regenerate: snapshot.regenerate,
    triggerExisting: snapshot.triggerExisting,
    fromComposer: snapshot.fromComposer,
    bridgeAuth: snapshot.bridgeAuth,
    trustedSubmit: retryTrusted,
    catchupScope: scope
  };
}

export function persistedSidecarText(scEntry) {
  if (!scEntry?.loaded) return '';
  return scEntry.manifest ? JSON.stringify(scEntry.manifest, null, 2) : DEFAULT_SIDECAR_TEMPLATE;
}

export function createSidecarEditorStore() {
  const byCard = new Map();

  function get(cardId) {
    const key = String(cardId || '');
    let st = byCard.get(key);
    if (!st) {
      st = {
        open: false,
        draftText: null,
        dirty: false,
        baseText: '',
        error: null,
        errorTitle: '',
        loadSeq: 0
      };
      byCard.set(key, st);
    }
    return st;
  }

  function setOpen(cardId, open) {
    const st = get(cardId);
    st.open = Boolean(open);
    return st;
  }

  function updateDraft(cardId, text, scEntry) {
    const st = get(cardId);
    const val = String(text ?? '');
    st.draftText = val;
    if (scEntry?.loaded) {
      st.baseText = persistedSidecarText(scEntry);
      st.dirty = val !== st.baseText;
    } else {
      st.dirty = true;
    }
    return st;
  }

  function beginLoad(cardId) {
    const st = get(cardId);
    st.loadSeq += 1;
    return st.loadSeq;
  }

  function applyLoaded(cardId, scEntry, loadSeq) {
    const st = get(cardId);
    if (loadSeq !== undefined && loadSeq !== st.loadSeq) {
      return { stale: true, updatedText: false, text: getDisplayText(cardId, scEntry) };
    }
    const persisted = persistedSidecarText(scEntry);
    st.baseText = persisted;
    if (st.dirty) {
      return { stale: false, updatedText: false, text: st.draftText ?? persisted };
    }
    st.draftText = null;
    return { stale: false, updatedText: true, text: persisted };
  }

  function getDisplayText(cardId, scEntry) {
    const st = get(cardId);
    if (st.dirty || st.draftText !== null) {
      return st.draftText ?? '';
    }
    const persisted = persistedSidecarText(scEntry);
    if (scEntry?.loaded) st.baseText = persisted;
    return persisted;
  }

  function recordSaveError(cardId, err, title = 'world_rules.json 校验失败') {
    const st = get(cardId);
    st.error = err || null;
    st.errorTitle = String(title || '');
    return st;
  }

  function clearError(cardId) {
    const st = get(cardId);
    st.error = null;
    st.errorTitle = '';
    return st;
  }

  function applySaved(cardId, manifest) {
    const st = get(cardId);
    const savedText = JSON.stringify(manifest, null, 2);
    st.loadSeq += 1; // Invalidate any older in-flight GET response.
    st.baseText = savedText;
    st.draftText = null;
    st.dirty = false;
    st.error = null;
    st.errorTitle = '';
    return st;
  }

  function discardDraft(cardId, scEntry) {
    const st = get(cardId);
    const persisted = persistedSidecarText(scEntry);
    st.baseText = persisted;
    st.draftText = null;
    st.dirty = false;
    st.error = null;
    st.errorTitle = '';
    return st;
  }

  return {
    get,
    setOpen,
    updateDraft,
    beginLoad,
    applyLoaded,
    getDisplayText,
    recordSaveError,
    clearError,
    applySaved,
    discardDraft
  };
}
