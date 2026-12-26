// Directed unit & negative contract tests for retry-sidecar-state.js
// Run: node scripts/test-retry-sidecar-state.mjs
import assert from 'node:assert/strict';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const {
  DEFAULT_SIDECAR_TEMPLATE,
  cloneImmutableImages,
  buildRetrySnapshot,
  validateBridgeAuth,
  resolveRetryExecution,
  persistedSidecarText,
  createSidecarEditorStore
} = await import(pathToFileURL(path.join(root, 'retry-sidecar-state.js')).href);

// 1. Immutable retry snapshot: plain text -> explicit empty images, immune to later mutations
{
  const srcImages = [{ dataUrl: 'data:image/png;base64,AAAA', mimeType: 'image/png', name: 'a.png' }];
  const emptySnap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'old text',
    images: [],
    model: 'model-a',
    thinkingLevel: 'high',
    fromComposer: true
  });
  assert.deepEqual(emptySnap.images, []);
  assert.equal(Object.isFrozen(emptySnap), true);
  assert.equal(Object.isFrozen(emptySnap.images), true);

  const imgASnap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'with image A',
    images: srcImages,
    model: 'model-a',
    thinkingLevel: 'medium',
    fromComposer: true
  });
  // Mutating caller array/object after snapshot creation must not affect snapshot.
  srcImages[0].name = 'mutated.png';
  srcImages.push({ dataUrl: 'data:image/png;base64,BBBB', mimeType: 'image/png', name: 'b.png' });
  assert.equal(imgASnap.images.length, 1);
  assert.equal(imgASnap.images[0].name, 'a.png');
  assert.equal(imgASnap.images[0].dataUrl, 'data:image/png;base64,AAAA');
}

// 2. Session mismatch (切档) must refuse retry
{
  const snap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'hello',
    images: [],
    model: 'model-a',
    fromComposer: true
  });
  const res = resolveRetryExecution(snap, {
    activeSessionId: 'sess-2',
    policyRevision: 0,
    settings: { defaultModel: 'model-a', cardScriptPolicy: 'sandboxed' },
    eventTrusted: true,
    liveCatchupScope: 'scope-live'
  });
  assert.equal(res.ok, false);
  assert.equal(res.reason, 'session_mismatch');
}

// 3. Model / thinkingLevel preserved from snapshot; live catchupScope & eventTrusted checked fresh
{
  const snap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'old text',
    images: [],
    model: 'model-original',
    thinkingLevel: 'low',
    fromComposer: true
  });

  // Trusted click + matching defaultModel + active live catchupScope -> uses live scope
  const activeRes = resolveRetryExecution(snap, {
    activeSessionId: 'sess-1',
    settings: { defaultModel: 'model-original' },
    eventTrusted: true,
    liveCatchupScope: 'live-scope-1'
  });
  assert.equal(activeRes.ok, true);
  assert.equal(activeRes.model, 'model-original');
  assert.equal(activeRes.thinkingLevel, 'low');
  assert.deepEqual(activeRes.images, []);
  assert.equal(activeRes.catchupScope, 'live-scope-1');

  // Revoked catchupScope -> empty catchupScope (no stale scope reused)
  const revokedRes = resolveRetryExecution(snap, {
    activeSessionId: 'sess-1',
    settings: { defaultModel: 'model-original' },
    eventTrusted: true,
    liveCatchupScope: ''
  });
  assert.equal(revokedRes.ok, true);
  assert.equal(revokedRes.catchupScope, '');

  // Untrusted synthetic click -> trustedSubmit=false, catchupScope=''
  const untrustedRes = resolveRetryExecution(snap, {
    activeSessionId: 'sess-1',
    settings: { defaultModel: 'model-original' },
    eventTrusted: false,
    liveCatchupScope: 'live-scope-1'
  });
  assert.equal(untrustedRes.ok, true);
  assert.equal(untrustedRes.trustedSubmit, false);
  assert.equal(untrustedRes.catchupScope, '');

  // Default model changed since original failure -> catchupScope='' while keeping original model
  const modelChangedRes = resolveRetryExecution(snap, {
    activeSessionId: 'sess-1',
    settings: { defaultModel: 'model-other' },
    eventTrusted: true,
    liveCatchupScope: 'live-scope-1'
  });
  assert.equal(modelChangedRes.ok, true);
  assert.equal(modelChangedRes.model, 'model-original');
  assert.equal(modelChangedRes.catchupScope, '');
}

// 4. Bridge authorization revocation (including revoke + re-enable bumping policyRevision)
{
  const bridgeSnap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'script send',
    images: [],
    model: 'model-a',
    fromComposer: false,
    bridgeAuth: { frameRole: 'script-host', type: 'pi-tavern-send', capability: 'llm.send', authorization: 2 }
  });

  // Still valid when policyRevision matches and trusted
  const okRes = resolveRetryExecution(bridgeSnap, {
    activeSessionId: 'sess-1',
    policyRevision: 2,
    settings: { defaultModel: 'model-a', cardScriptPolicy: 'trusted' },
    eventTrusted: true,
    liveCatchupScope: 'scope-1'
  });
  assert.equal(okRes.ok, true);
  assert.equal(okRes.catchupScope, '', 'bridge-originated retry must never attach catchupScope');

  // Revoked to sandboxed (policyRevision bumped to 3) -> blocked
  const sandboxedRes = resolveRetryExecution(bridgeSnap, {
    activeSessionId: 'sess-1',
    policyRevision: 3,
    settings: { defaultModel: 'model-a', cardScriptPolicy: 'sandboxed' },
    eventTrusted: true
  });
  assert.equal(sandboxedRes.ok, false);
  assert.equal(sandboxedRes.reason, 'bridge_auth_revoked');

  // Even if re-enabled to trusted later, old authorization revision 2 !== 3 -> still blocked!
  const reenabledRes = resolveRetryExecution(bridgeSnap, {
    activeSessionId: 'sess-1',
    policyRevision: 3,
    settings: { defaultModel: 'model-a', cardScriptPolicy: 'trusted' },
    eventTrusted: true
  });
  assert.equal(reenabledRes.ok, false);
  assert.equal(reenabledRes.reason, 'bridge_auth_revoked');
  assert.equal(validateBridgeAuth(bridgeSnap.bridgeAuth, { policyRevision: 3, settings: { cardScriptPolicy: 'trusted' } }).reason, 'policy_revision_changed');
}

// 5. Per-card sidecar editor store: dirty preservation across mode switch, export refresh,
//    late async load, validation error, card switching, and explicit discard.
{
  const store = createSidecarEditorStore();
  const emptyLoaded = { loaded: true, exists: false, manifest: null };
  const persistedA = { loaded: true, exists: true, manifest: { version: 1, rules: [{ id: 'r1' }], mirrors: [] } };

  // Card A: expand, start async load, type dirty draft BEFORE load completes (异步加载迟到)
  store.setOpen('card-a', true);
  const seq1 = store.beginLoad('card-a');
  const dirtyText = '{"version":1,"rules":[{"id":"unsaved-draft"}],"mirrors":[]}';
  store.updateDraft('card-a', dirtyText, undefined);
  assert.equal(store.get('card-a').dirty, true);

  // Late async load arrives -> must NOT overwrite dirty draft!
  const lateRes = store.applyLoaded('card-a', emptyLoaded, seq1);
  assert.equal(lateRes.stale, false);
  assert.equal(lateRes.updatedText, false);
  assert.equal(store.getDisplayText('card-a', emptyLoaded), dirtyText);
  assert.equal(store.get('card-a').dirty, true);

  // Mode switch / export refresh calls getDisplayText again -> still preserves dirty draft
  assert.equal(store.getDisplayText('card-a', emptyLoaded), dirtyText);

  // Validation error recorded -> persists across re-renders
  const valErr = new Error('validation failed');
  store.recordSaveError('card-a', valErr, 'world_rules.json 校验失败');
  assert.equal(store.get('card-a').error, valErr);
  assert.equal(store.getDisplayText('card-a', emptyLoaded), dirtyText);

  // Switch to Card B -> completely isolated state
  assert.equal(store.get('card-b').open, false);
  assert.equal(store.get('card-b').dirty, false);
  assert.equal(store.getDisplayText('card-b', persistedA), persistedSidecarText(persistedA));

  // Switch back to Card A -> open, dirty, draft, and error still intact
  assert.equal(store.get('card-a').open, true);
  assert.equal(store.get('card-a').dirty, true);
  assert.equal(store.getDisplayText('card-a', emptyLoaded), dirtyText);
  assert.equal(store.get('card-a').error, valErr);

  // Explicit discard restores persisted text and clears dirty + error
  store.discardDraft('card-a', emptyLoaded);
  assert.equal(store.get('card-a').dirty, false);
  assert.equal(store.get('card-a').error, null);
  assert.equal(store.getDisplayText('card-a', emptyLoaded), DEFAULT_SIDECAR_TEMPLATE);

  // Save invalidates older in-flight GET response (stale loadSeq ignored)
  const staleSeq = store.beginLoad('card-a');
  const savedManifest = { version: 1, rules: [{ id: 'saved-rule' }], mirrors: [] };
  store.applySaved('card-a', savedManifest);
  const staleRes = store.applyLoaded('card-a', emptyLoaded, staleSeq);
  assert.equal(staleRes.stale, true);
  assert.equal(store.get('card-a').dirty, false);
  assert.equal(store.getDisplayText('card-a', { loaded: true, exists: true, manifest: savedManifest }), JSON.stringify(savedManifest, null, 2));
}

// 6. cloneImmutableImages edge cases
{
  assert.deepEqual(cloneImmutableImages(null), []);
  assert.deepEqual(cloneImmutableImages(undefined), []);
  assert.deepEqual(cloneImmutableImages([]), []);
}

console.log('test-retry-sidecar-state.mjs: all assertions passed');
