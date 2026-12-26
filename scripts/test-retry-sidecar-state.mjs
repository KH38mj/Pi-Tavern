// Directed unit & negative contract tests for retry-sidecar-state.js
// Run: node scripts/test-retry-sidecar-state.mjs
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const {
  DEFAULT_SIDECAR_TEMPLATE,
  sha256Hex,
  computeTurnVersion,
  captureTailState,
  turnImagesMatchSnapshot,
  cloneImmutableImages,
  buildRetrySnapshot,
  reconcileUnknownRetrySnapshot,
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

// 7. Pure-JS SHA-256 matches Node crypto (ASCII, UTF-8 Chinese, NUL bytes) & computeTurnVersion sensitivity
{
  for (const sample of ['', 'hello', '你好世界\0测试\0{"images":[]}', 'a'.repeat(200)]) {
    const expected = crypto.createHash('sha256').update(sample, 'utf8').digest('hex');
    assert.equal(sha256Hex(sample), expected, `sha256Hex mismatch for ${sample}`);
  }
  const baseTurn = { id: 3, role: 'user', content: 'hello', stateJson: '', createdAt: 1700000000000 };
  const vBase = computeTurnVersion(baseTurn);
  assert.notEqual(computeTurnVersion({ ...baseTurn, content: 'hello edited' }), vBase);
  assert.notEqual(computeTurnVersion({ ...baseTurn, stateJson: '{"images":[]}' }), vBase);
  assert.notEqual(computeTurnVersion({ ...baseTurn, id: 4 }), vBase);
}

// 8. Three-case pre-delta persistence state machine + invalidation on edit/delete/swipe/new turn
{
  const greeting = { id: 1, role: 'assistant', content: 'Welcome', stateJson: '', createdAt: 100 };
  const preSendTail = captureTailState([greeting]);
  const redImg = { dataUrl: 'data:image/png;base64,UkVE', mimeType: 'image/png', name: 'red.png' };
  const blueImg = { dataUrl: 'data:image/png;base64,QkxVRQ==', mimeType: 'image/png', name: 'blue.png' };
  const landedUserTurn = {
    id: 3,
    role: 'user',
    content: 'RED_MSG',
    stateJson: JSON.stringify({ images: [{ mimeType: 'image/png', data: 'UkVE', name: 'red.png' }] }),
    createdAt: 200
  };
  const landedVersion = computeTurnVersion(landedUserTurn);

  // Case 1: not_persisted -> resends original snapshot if tail unchanged; invalidated if new turn arrived
  const snapCase1 = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'RED_MSG',
    images: [redImg],
    model: 'model-a',
    fromComposer: true,
    persistence: 'not_persisted',
    preSendTail
  });
  const resCase1 = resolveRetryExecution(snapCase1, {
    activeSessionId: 'sess-1',
    turns: [greeting],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    liveCatchupScope: 'scope-1'
  });
  assert.equal(resCase1.ok, true);
  assert.equal(resCase1.mode, 'resend');
  assert.equal(resCase1.reuseTurnId, 0);
  assert.equal(resCase1.content, 'RED_MSG');
  assert.equal(resCase1.images.length, 1);

  const resCase1Stale = resolveRetryExecution(snapCase1, {
    activeSessionId: 'sess-1',
    turns: [greeting, landedUserTurn],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true
  });
  assert.equal(resCase1Stale.ok, false);
  assert.equal(resCase1Stale.reason, 'turn_stale');

  // Case 2: persisted -> reuses exact turn ID + version with empty content/images; preserves strictView
  const snapCase2 = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'RED_MSG',
    images: [redImg],
    model: 'model-a',
    thinkingLevel: 'high',
    fromComposer: true,
    strictView: true,
    present: ['alice'],
    persistence: 'persisted',
    persistedTurn: { id: 3, version: landedVersion },
    preSendTail
  });
  const resCase2 = resolveRetryExecution(snapCase2, {
    activeSessionId: 'sess-1',
    turns: [greeting, landedUserTurn],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    liveCatchupScope: 'scope-1'
  });
  assert.equal(resCase2.ok, true);
  assert.equal(resCase2.mode, 'reuse_turn');
  assert.equal(resCase2.reuseTurnId, 3);
  assert.equal(resCase2.reuseTurnVersion, landedVersion);
  assert.equal(resCase2.content, '');
  assert.deepEqual(resCase2.images, []);
  assert.equal(resCase2.strictView, true);
  assert.deepEqual(resCase2.present, ['alice']);
  assert.equal(resCase2.catchupScope, 'scope-1');

  // Invalidate on edit
  const editedTurn = { ...landedUserTurn, content: 'RED_MSG_EDITED' };
  assert.equal(resolveRetryExecution(snapCase2, { activeSessionId: 'sess-1', turns: [greeting, editedTurn], eventTrusted: true }).reason, 'turn_stale');
  // Invalidate on delete
  assert.equal(resolveRetryExecution(snapCase2, { activeSessionId: 'sess-1', turns: [greeting], eventTrusted: true }).reason, 'turn_stale');
  // Invalidate on swipe/stateJson mutation
  const swipedTurn = { ...landedUserTurn, stateJson: JSON.stringify({ images: [{ mimeType: 'image/png', data: 'UkVE', name: 'red.png' }], swipeIndex: 1 }) };
  assert.equal(resolveRetryExecution(snapCase2, { activeSessionId: 'sess-1', turns: [greeting, swipedTurn], eventTrusted: true }).reason, 'turn_stale');
  // Invalidate when another turn arrived after it
  const newerTurn = { id: 4, role: 'assistant', content: 'Reply', stateJson: '', createdAt: 300 };
  assert.equal(resolveRetryExecution(snapCase2, { activeSessionId: 'sess-1', turns: [greeting, landedUserTurn, newerTurn], eventTrusted: true }).reason, 'turn_stale');

  // Case 3: unknown -> requires reconcile first
  const snapCase3 = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'RED_MSG',
    images: [redImg],
    model: 'model-a',
    fromComposer: true,
    persistence: 'unknown',
    preSendTail
  });
  assert.equal(resolveRetryExecution(snapCase3, { activeSessionId: 'sess-1', turns: [greeting], eventTrusted: true }).reason, 'needs_reconcile');

  // Case 3a: landed turn matches role + content + exact red image -> transitions to persisted
  const recLanded = reconcileUnknownRetrySnapshot(snapCase3, [greeting, landedUserTurn]);
  assert.equal(recLanded.ok, true);
  assert.equal(recLanded.snapshot.persistence, 'persisted');
  assert.equal(recLanded.snapshot.persistedTurn.id, 3);
  assert.equal(recLanded.snapshot.persistedTurn.version, landedVersion);

  // Case 3 negative: same text but BLUE image -> must NOT match by text alone!
  const blueUserTurn = {
    id: 3,
    role: 'user',
    content: 'RED_MSG',
    stateJson: JSON.stringify({ images: [{ mimeType: 'image/png', data: 'QkxVRQ==', name: 'blue.png' }] }),
    createdAt: 200
  };
  assert.equal(turnImagesMatchSnapshot(blueUserTurn, [redImg]), false);
  assert.equal(turnImagesMatchSnapshot(blueUserTurn, [blueImg]), true);
  const recWrongImg = reconcileUnknownRetrySnapshot(snapCase3, [greeting, blueUserTurn]);
  assert.equal(recWrongImg.ok, false);
  assert.equal(recWrongImg.reason, 'history_changed');

  // Case 3b: no new turn landed -> transitions to not_persisted
  const recNotLanded = reconcileUnknownRetrySnapshot(snapCase3, [greeting]);
  assert.equal(recNotLanded.ok, true);
  assert.equal(recNotLanded.snapshot.persistence, 'not_persisted');
  assert.equal(recNotLanded.snapshot.persistedTurn, null);

  // Case 3c: multiple turns arrived -> history_changed
  const recDiverged = reconcileUnknownRetrySnapshot(snapCase3, [greeting, landedUserTurn, newerTurn]);
  assert.equal(recDiverged.ok, false);
  assert.equal(recDiverged.reason, 'history_changed');
}

// 9. Live strictView.resolveTurnView() + operatorAvailable integration on pre-delta retry
{
  const { createStrictViewController } = await import(pathToFileURL(path.join(root, 'strict-view.js')).href);
  let canOperate = true;
  const strict = createStrictViewController({ operatorAvailable: () => canOperate });
  strict.bindSession('sess-1');
  strict.setEnabled(true, 'sess-1');
  strict.setPublicParticipants('sess-1', ['alice', 'bob']);
  strict.togglePublicParticipant('alice', true, 'sess-1');
  strict.togglePublicParticipant('bob', true, 'sess-1');

  const greeting = { id: 1, role: 'assistant', content: 'Welcome', stateJson: '', createdAt: 100 };
  const landed = { id: 2, role: 'user', content: 'hi', stateJson: '', createdAt: 200 };
  const landedVer = computeTurnVersion(landed);

  const strictSnap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'hi',
    images: [],
    model: 'model-a',
    fromComposer: true,
    strictView: true,
    present: ['alice', 'bob'],
    persistence: 'persisted',
    persistedTurn: { id: 2, version: landedVer },
    preSendTail: captureTailState([greeting])
  });

  // 9a. User narrows live present (removes 'bob') before retry -> uses live ['alice'], never stale ['alice', 'bob']
  strict.togglePublicParticipant('bob', false, 'sess-1');
  const resNarrowed = resolveRetryExecution(strictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting, landed],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resNarrowed.ok, true);
  assert.equal(resNarrowed.strictView, true);
  assert.deepEqual(resNarrowed.present, ['alice']);

  // 9b. resetSession('sess-1') keeps strictLatch enabled with unconfirmed public-only [] -> never sends stale ['alice', 'bob']
  strict.resetSession('sess-1');
  const resReset = resolveRetryExecution(strictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting, landed],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resReset.ok, true);
  assert.equal(resReset.strictView, true);
  assert.deepEqual(resReset.present, []);

  // 9c. Non-strict failed snapshot, then user enables strictView with ['alice'] before retry -> never bypasses strict-view
  strict.setPublicParticipants('sess-1', ['alice', 'bob']);
  strict.togglePublicParticipant('alice', true, 'sess-1');
  const nonStrictSnap = buildRetrySnapshot({
    sessionId: 'sess-1',
    content: 'hi',
    images: [],
    model: 'model-a',
    fromComposer: true,
    strictView: false,
    persistence: 'not_persisted',
    preSendTail: captureTailState([greeting])
  });
  const resUpgraded = resolveRetryExecution(nonStrictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resUpgraded.ok, true);
  assert.equal(resUpgraded.strictView, true);
  assert.deepEqual(resUpgraded.present, ['alice']);

  // 9d. Strict failed snapshot, then user disables strictView -> fails closed (never silently downgrades out of strict mode)
  strict.setEnabled(false, 'sess-1');
  const resDowngradeBlocked = resolveRetryExecution(strictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting, landed],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resDowngradeBlocked.ok, false);
  assert.equal(resDowngradeBlocked.reason, 'strict_view_changed');

  // 9e. Strict failed snapshot, operator privilege revoked -> fails closed with operator_unavailable
  strict.setEnabled(true, 'sess-1');
  canOperate = false;
  const resRevoked = resolveRetryExecution(strictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting, landed],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resRevoked.ok, false);
  assert.equal(resRevoked.reason, 'operator_unavailable');

  // 9f. Session switch causes strict.resolveTurnView('sess-1') to return session_mismatch -> fails closed
  canOperate = true;
  strict.bindSession('sess-2');
  const resSwitched = resolveRetryExecution(strictSnap, {
    activeSessionId: 'sess-1',
    turns: [greeting, landed],
    settings: { defaultModel: 'model-a' },
    eventTrusted: true,
    turnView: strict.resolveTurnView('sess-1'),
    operatorAvailable: canOperate
  });
  assert.equal(resSwitched.ok, false);
  assert.equal(resSwitched.reason, 'strict_view_changed');
}

console.log('test-retry-sidecar-state.mjs: all assertions passed');
