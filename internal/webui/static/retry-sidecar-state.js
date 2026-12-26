// Pure state helpers for pre-delta stream retry snapshot isolation and
// per-card world_rules.json sidecar editor dirty-draft protection.
import { isTrustedBridgePolicy, bridgeIngressAllowed } from './bridge-policy.js';

export const DEFAULT_SIDECAR_TEMPLATE = JSON.stringify({ version: 1, rules: [], mirrors: [] }, null, 2);

const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2
]);

// Synchronous pure-JS UTF-8 SHA-256 (works on non-HTTPS LAN origins & WebView2 without crypto.subtle).
export function sha256Hex(input) {
  const bytes = new TextEncoder().encode(String(input ?? ''));
  const bitLen = bytes.length * 8;
  const paddedLen = (((bytes.length + 9) + 63) >> 6) << 6;
  const padded = new Uint8Array(paddedLen);
  padded.set(bytes);
  padded[bytes.length] = 0x80;
  const view = new DataView(padded.buffer);
  view.setUint32(paddedLen - 8, Math.floor(bitLen / 0x100000000), false);
  view.setUint32(paddedLen - 4, bitLen >>> 0, false);

  let h0 = 0x6a09e667, h1 = 0xbb67ae85, h2 = 0x3c6ef372, h3 = 0xa54ff53a;
  let h4 = 0x510e527f, h5 = 0x9b05688c, h6 = 0x1f83d9ab, h7 = 0x5be0cd19;
  const w = new Uint32Array(64);

  for (let offset = 0; offset < paddedLen; offset += 64) {
    for (let i = 0; i < 16; i++) w[i] = view.getUint32(offset + i * 4, false);
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
      const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }
    let a = h0, b = h1, c = h2, d = h3, e = h4, f = h5, g = h6, h = h7;
    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const ch = (e & f) ^ ((~e) & g);
      const temp1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const maj = (a & b) ^ (a & c) ^ (b & c);
      const temp2 = (S0 + maj) >>> 0;
      h = g; g = f; f = e; e = (d + temp1) >>> 0;
      d = c; c = b; b = a; a = (temp1 + temp2) >>> 0;
    }
    h0 = (h0 + a) >>> 0; h1 = (h1 + b) >>> 0; h2 = (h2 + c) >>> 0; h3 = (h3 + d) >>> 0;
    h4 = (h4 + e) >>> 0; h5 = (h5 + f) >>> 0; h6 = (h6 + g) >>> 0; h7 = (h7 + h) >>> 0;
  }

  return [h0, h1, h2, h3, h4, h5, h6, h7]
    .map(n => n.toString(16).padStart(8, '0'))
    .join('');
}

// Matches backend turnReuseVersion(t store.Turn) in internal/webui/server.go.
export function computeTurnVersion(turn) {
  if (!turn || typeof turn !== 'object') return '';
  const id = Number(turn.id) || 0;
  const role = String(turn.role || '');
  const content = String(turn.content ?? '');
  const stateJson = String(turn.stateJson || '');
  const createdAt = Number(turn.createdAt) || 0;
  return sha256Hex(`${id}\0${role}\0${content}\0${stateJson}\0${createdAt}`);
}

export function captureTailState(turns) {
  const persisted = Array.isArray(turns) ? turns.filter(t => t && !t.__pending) : [];
  if (!persisted.length) {
    return Object.freeze({ count: 0, id: 0, version: '' });
  }
  const tail = persisted[persisted.length - 1];
  return Object.freeze({
    count: persisted.length,
    id: Number(tail.id) || 0,
    version: computeTurnVersion(tail)
  });
}

function normalizeSnapshotImage(im) {
  const raw = String(im?.dataUrl || '').trim();
  let mimeType = String(im?.mimeType || '').trim().toLowerCase();
  let data = '';
  if (raw.startsWith('data:')) {
    const comma = raw.indexOf(',');
    if (comma !== -1) {
      const meta = raw.slice(5, comma);
      const semi = meta.indexOf(';');
      const parsedMime = (semi !== -1 ? meta.slice(0, semi) : meta).trim().toLowerCase();
      if (parsedMime) mimeType = parsedMime;
      data = raw.slice(comma + 1).trim();
    }
  } else {
    data = raw;
  }
  if (!mimeType) mimeType = 'image/png';
  return { mimeType, data, name: String(im?.name || '').trim() };
}

export function turnImagesMatchSnapshot(turn, snapshotImages) {
  const expected = Array.isArray(snapshotImages) ? snapshotImages.map(normalizeSnapshotImage) : [];
  let stored = [];
  if (turn?.stateJson) {
    try {
      const parsed = JSON.parse(turn.stateJson);
      if (Array.isArray(parsed?.images)) {
        stored = parsed.images.map(im => ({
          mimeType: String(im?.mimeType || 'image/png').trim().toLowerCase(),
          data: String(im?.data || '').trim(),
          name: String(im?.name || '').trim()
        }));
      }
    } catch {
      return false;
    }
  }
  if (stored.length !== expected.length) return false;
  for (let i = 0; i < expected.length; i++) {
    if (
      stored[i].mimeType !== expected[i].mimeType ||
      stored[i].data !== expected[i].data ||
      stored[i].name !== expected[i].name
    ) {
      return false;
    }
  }
  return true;
}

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
  bridgeAuth = null,
  strictView = false,
  present = undefined,
  persistence = undefined,
  persistedTurn = null,
  preSendTail = null
} = {}) {
  const frozenBridgeAuth = bridgeAuth && typeof bridgeAuth === 'object'
    ? Object.freeze({
      frameRole: String(bridgeAuth.frameRole || ''),
      type: String(bridgeAuth.type || ''),
      capability: String(bridgeAuth.capability || ''),
      authorization: Number(bridgeAuth.authorization) || 0
    })
    : null;

  const isRegenOrTrigger = Boolean(regenerate) || Boolean(triggerExisting);
  const resolvedPersistence = persistence
    ? String(persistence)
    : (isRegenOrTrigger ? 'not_needed' : (persistedTurn?.id > 0 ? 'persisted' : 'not_persisted'));

  const frozenPersistedTurn = persistedTurn && Number(persistedTurn.id) > 0
    ? Object.freeze({
      id: Number(persistedTurn.id),
      version: String(persistedTurn.version || '')
    })
    : null;

  const frozenPreSendTail = preSendTail && typeof preSendTail === 'object'
    ? Object.freeze({
      count: Number(preSendTail.count) || 0,
      id: Number(preSendTail.id) || 0,
      version: String(preSendTail.version || '')
    })
    : null;

  const frozenPresent = Array.isArray(present)
    ? Object.freeze(present.map(x => String(x)))
    : undefined;

  return Object.freeze({
    sessionId: String(sessionId || ''),
    content: String(content ?? ''),
    images: cloneImmutableImages(images),
    model: String(model || ''),
    thinkingLevel: thinkingLevel === undefined ? undefined : String(thinkingLevel),
    regenerate: Boolean(regenerate),
    triggerExisting: Boolean(triggerExisting),
    fromComposer: Boolean(fromComposer),
    bridgeAuth: frozenBridgeAuth,
    strictView: Boolean(strictView),
    present: frozenPresent,
    persistence: resolvedPersistence,
    persistedTurn: frozenPersistedTurn,
    preSendTail: frozenPreSendTail
  });
}

/**
 * Case 3 reconciliation: when the stream/network dropped before we knew whether
 * `user_turn` landed, inspect freshly fetched session turns to decide whether to
 * reuse the exact landed user turn, resend the original snapshot, or invalidate.
 */
export function reconcileUnknownRetrySnapshot(snapshot, fetchedTurns) {
  if (!snapshot || typeof snapshot !== 'object') {
    return { ok: false, reason: 'missing_snapshot' };
  }
  if (snapshot.persistence !== 'unknown') {
    return { ok: true, snapshot };
  }
  if (!Array.isArray(fetchedTurns) || !snapshot.preSendTail) {
    return { ok: false, reason: 'history_changed' };
  }
  const persisted = fetchedTurns.filter(t => t && !t.__pending);
  const pre = snapshot.preSendTail;

  // Verify prefix tail before our send is still untouched.
  if (pre.count > 0) {
    if (persisted.length < pre.count) {
      return { ok: false, reason: 'history_changed' };
    }
    const prevTail = persisted[pre.count - 1];
    if ((Number(prevTail.id) || 0) !== pre.id || computeTurnVersion(prevTail) !== pre.version) {
      return { ok: false, reason: 'history_changed' };
    }
  }

  // Case 3b: no new turn landed -> safe to resend original snapshot.
  if (persisted.length === pre.count) {
    return {
      ok: true,
      snapshot: buildRetrySnapshot({
        ...snapshot,
        persistence: 'not_persisted',
        persistedTurn: null
      })
    };
  }

  // Case 3a: exactly 1 new turn landed right after preSendTail -> verify role + content + images.
  if (persisted.length === pre.count + 1) {
    const tail = persisted[persisted.length - 1];
    if (
      tail.role === 'user' &&
      String(tail.content ?? '') === snapshot.content &&
      turnImagesMatchSnapshot(tail, snapshot.images)
    ) {
      return {
        ok: true,
        snapshot: buildRetrySnapshot({
          ...snapshot,
          persistence: 'persisted',
          persistedTurn: {
            id: Number(tail.id) || 0,
            version: computeTurnVersion(tail)
          }
        })
      };
    }
  }

  // Anything else (assistant already committed, multiple turns arrived, or different turn) -> invalidate.
  return { ok: false, reason: 'history_changed' };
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
 * Validates and resolves a retry attempt against the current session, tail turn
 * state, and live permissions. Never reads current composer text/pendingImages,
 * and never reuses cached trustedSubmit or catchupScope from the original request.
 */
export function resolveRetryExecution(snapshot, {
  activeSessionId = '',
  turns = null,
  policyRevision = 0,
  settings = null,
  eventTrusted = false,
  liveCatchupScope = '',
  turnView = null,
  operatorAvailable = undefined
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
  if (snapshot.persistence === 'unknown') {
    return { ok: false, reason: 'needs_reconcile' };
  }

  let resolvedStrictView = Boolean(snapshot.strictView);
  let resolvedPresent = snapshot.present;
  if (turnView && typeof turnView === 'object') {
    const canOperate = operatorAvailable === undefined
      ? turnView.reason !== 'operator_unavailable'
      : Boolean(operatorAvailable);
    const wantsStrict = Boolean(snapshot.strictView || turnView.strictView);
    if (!turnView.ok) {
      if (turnView.reason === 'operator_unavailable' || (wantsStrict && !canOperate)) {
        return { ok: false, reason: 'operator_unavailable', detail: turnView.reason || '' };
      }
      return { ok: false, reason: 'strict_view_changed', detail: turnView.reason || '' };
    }
    if (wantsStrict && !canOperate) {
      return { ok: false, reason: 'operator_unavailable', detail: 'operator_unavailable' };
    }
    if (snapshot.strictView && !turnView.strictView) {
      return { ok: false, reason: 'strict_view_changed', detail: 'strict_view_disabled' };
    }
    resolvedStrictView = Boolean(turnView.strictView);
    resolvedPresent = resolvedStrictView
      ? Object.freeze((Array.isArray(turnView.present) ? turnView.present : []).map(x => String(x)))
      : undefined;
  } else if (resolvedStrictView && operatorAvailable === false) {
    return { ok: false, reason: 'operator_unavailable', detail: 'operator_unavailable' };
  }

  const persistedTurns = Array.isArray(turns) ? turns.filter(t => t && !t.__pending) : null;
  let mode = 'resend';
  let reuseTurnId = 0;
  let reuseTurnVersion = '';
  let content = snapshot.content;
  let images = cloneImmutableImages(snapshot.images);
  let persistedTurn = null;

  if (snapshot.persistence === 'persisted') {
    if (!snapshot.persistedTurn || !(snapshot.persistedTurn.id > 0) || !snapshot.persistedTurn.version) {
      return { ok: false, reason: 'turn_stale' };
    }
    if (persistedTurns !== null) {
      if (!persistedTurns.length) {
        return { ok: false, reason: 'turn_stale' };
      }
      const tail = persistedTurns[persistedTurns.length - 1];
      if (
        (Number(tail.id) || 0) !== snapshot.persistedTurn.id ||
        tail.role !== 'user' ||
        computeTurnVersion(tail) !== snapshot.persistedTurn.version
      ) {
        return { ok: false, reason: 'turn_stale' };
      }
    }
    mode = 'reuse_turn';
    reuseTurnId = snapshot.persistedTurn.id;
    reuseTurnVersion = snapshot.persistedTurn.version;
    content = '';
    images = Object.freeze([]);
    persistedTurn = snapshot.persistedTurn;
  } else {
    if (persistedTurns !== null && snapshot.preSendTail) {
      const curTail = captureTailState(persistedTurns);
      if (
        curTail.count !== snapshot.preSendTail.count ||
        curTail.id !== snapshot.preSendTail.id ||
        curTail.version !== snapshot.preSendTail.version
      ) {
        return { ok: false, reason: 'turn_stale' };
      }
    }
    mode = snapshot.persistence === 'not_needed' ? 'continue' : 'resend';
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
    mode,
    sessionId: snapshot.sessionId,
    content,
    images,
    reuseTurnId,
    reuseTurnVersion,
    persistedTurn,
    preSendTail: snapshot.preSendTail,
    model: effectiveModel,
    thinkingLevel: effectiveThinkingLevel,
    regenerate: snapshot.regenerate,
    triggerExisting: snapshot.triggerExisting,
    fromComposer: snapshot.fromComposer,
    bridgeAuth: snapshot.bridgeAuth,
    strictView: resolvedStrictView,
    present: resolvedPresent,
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
