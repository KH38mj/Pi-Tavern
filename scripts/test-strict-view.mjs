// Directed contract tests for session-bound strict view controls.
// Runs with `node scripts/test-strict-view.mjs`.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal', 'webui', 'static');
const htmlSource = fs.readFileSync(path.join(staticDir, 'index.html'), 'utf8');
const { createStrictViewController, parsePresentInput } = await import(
  pathToFileURL(path.join(staticDir, 'strict-view.js')).href
);

// 1. index.html must NOT hardcode W7 fixture participants (player/clerk/messenger).
const presetBlockMatch = htmlSource.match(/id="strictPresentPresets"[\s\S]*?<\/div>/);
assert.ok(presetBlockMatch, 'strictPresentPresets container must exist in index.html');
for (const forbidden of ['value="player"', 'value="clerk"', 'value="messenger"', '店员', '信使']) {
  assert.equal(
    presetBlockMatch[0].includes(forbidden),
    false,
    `index.html must not hardcode W7 participant ${forbidden}`
  );
}

// 2. parsePresentInput normalizes comma/Chinese-comma/whitespace and deduplicates.
assert.deepEqual(parsePresentInput(' player, clerk ， player   messenger '), ['player', 'clerk', 'messenger']);
assert.deepEqual(parsePresentInput('   '), []);

// 3. Dual-session A -> B -> A isolation, fail-closed public default, explicit grant & revoke.
{
  const ctrl = createStrictViewController({ operatorAvailable: true });

  // Bind session A, enable strict view, explicitly enter clerk.
  ctrl.bindSession('sess-A');
  ctrl.setEnabled(true, 'sess-A');
  ctrl.setCustomInput('clerk', 'sess-A');
  assert.deepEqual(ctrl.collectPresent('sess-A'), ['clerk']);
  assert.deepEqual(ctrl.resolveTurnView('sess-A'), {
    ok: true,
    strictView: true,
    present: ['clerk'],
    confirmed: true
  });

  // Switch A -> B: MUST stay in strict mode (never auto-downgrade to non-strict!)
  // AND MUST NOT reuse A's ["clerk"]; unconfirmed B defaults to public-only [].
  const stB = ctrl.bindSession('sess-B');
  assert.equal(stB.sessionId, 'sess-B');
  assert.equal(stB.enabled, true, 'switching from strict A to B must not auto-disable strict mode');
  assert.equal(stB.confirmed, false, 'newly switched session B must be unconfirmed');
  assert.deepEqual(stB.present, [], 'session B must not inherit A participants');
  assert.equal(stB.customRaw, '', 'session B custom input must be cleared');
  assert.deepEqual(ctrl.resolveTurnView('sess-B'), {
    ok: true,
    strictView: true,
    present: [],
    confirmed: false
  });

  // Mismatched / late session ID must fail closed (both collectPresent and resolveTurnView).
  assert.equal(ctrl.collectPresent('sess-A'), null);
  assert.equal(ctrl.resolveTurnView('sess-A').ok, false);
  assert.equal(ctrl.resolveTurnView('sess-A').reason, 'session_mismatch');
  assert.equal(ctrl.setCustomInput('clerk', 'sess-A'), null);

  // Explicit grant in B (player, clerk).
  ctrl.setCustomInput('player, clerk', 'sess-B');
  assert.deepEqual(ctrl.resolveTurnView('sess-B'), {
    ok: true,
    strictView: true,
    present: ['player', 'clerk'],
    confirmed: true
  });

  // Revoke in B via clearPresent -> public-only [].
  const clearedB = ctrl.clearPresent('sess-B');
  assert.deepEqual(clearedB.present, []);
  assert.equal(clearedB.customRaw, '');
  assert.equal(clearedB.enabled, true);
  assert.deepEqual(ctrl.resolveTurnView('sess-B'), {
    ok: true,
    strictView: true,
    present: [],
    confirmed: true
  });

  // Switch B to unauthorized participant messenger, then switch B -> A.
  ctrl.setCustomInput('messenger', 'sess-B');
  assert.deepEqual(ctrl.collectPresent('sess-B'), ['messenger']);

  const stA2 = ctrl.bindSession('sess-A');
  assert.equal(stA2.sessionId, 'sess-A');
  assert.equal(stA2.enabled, true);
  assert.deepEqual(stA2.present, ['clerk'], 'returning to A must restore A state, never B messenger');

  // Fork / new ephemeral session produces a fresh session ID: must stay strict, present=[].
  const stFork = ctrl.bindSession('sess-A-fork');
  assert.equal(stFork.enabled, true);
  assert.equal(stFork.confirmed, false);
  assert.deepEqual(stFork.present, []);

  const stEph = ctrl.bindSession('ephemeral-1');
  assert.equal(stEph.enabled, true);
  assert.deepEqual(stEph.present, []);
  ctrl.setCustomInput('clerk', 'ephemeral-1');
  assert.deepEqual(ctrl.collectPresent('ephemeral-1'), ['clerk']);

  // Reset ephemeral session wipes its present list while keeping strict enabled.
  const stEphReset = ctrl.resetSession('ephemeral-1');
  assert.equal(stEphReset.enabled, true);
  assert.equal(stEphReset.confirmed, false);
  assert.deepEqual(stEphReset.present, []);

  // Unbind (e.g. during async navigation or clear()) refuses send.
  ctrl.unbind();
  assert.equal(ctrl.resolveTurnView('sess-A').ok, false);
  assert.equal(ctrl.collectPresent('sess-A'), null);
}

// 4. Public participants are strictly session-scoped and ignore late responses.
{
  const ctrl = createStrictViewController({ operatorAvailable: true });
  ctrl.bindSession('sess-1');
  ctrl.setEnabled(true, 'sess-1');
  // Late response for another session is rejected.
  assert.equal(ctrl.setPublicParticipants('sess-2', ['hidden-npc']), null);
  assert.deepEqual(ctrl.getState('sess-1').publicParticipants, []);

  // Public participants for current session can be toggled and cleared.
  ctrl.setPublicParticipants('sess-1', ['host', 'guest']);
  ctrl.togglePublicParticipant('host', true, 'sess-1');
  assert.deepEqual(ctrl.collectPresent('sess-1'), ['host']);

  // Switching to sess-2 does not leak sess-1 public participants.
  const st2 = ctrl.bindSession('sess-2');
  assert.deepEqual(st2.publicParticipants, []);
  assert.deepEqual(st2.present, []);
}

// 5. Reload simulation: fresh controller starts clean with no persisted participants.
{
  const reloaded = createStrictViewController({ operatorAvailable: true });
  const st = reloaded.bindSession('sess-A');
  assert.equal(st.enabled, false);
  assert.deepEqual(st.present, []);
}

// 6. --web mode (operatorAvailable=false) can never enable strict view or emit strictView/present.
{
  const webCtrl = createStrictViewController({ operatorAvailable: false });
  webCtrl.bindSession('sess-web');
  webCtrl.setEnabled(true, 'sess-web');
  webCtrl.setCustomInput('player, clerk', 'sess-web');
  assert.deepEqual(webCtrl.collectPresent('sess-web'), []);
  assert.deepEqual(webCtrl.resolveTurnView('sess-web'), {
    ok: true,
    strictView: false,
    present: []
  });
}

// 7. Runtime operator revocation re-verifies at request time and fails closed (never downgrades or reuses revoked privileges).
{
  let opActive = true;
  const ctrl = createStrictViewController({ operatorAvailable: () => opActive });
  ctrl.bindSession('sess-revoke');
  ctrl.setEnabled(true, 'sess-revoke');
  ctrl.setCustomInput('player, clerk', 'sess-revoke');
  assert.deepEqual(ctrl.resolveTurnView('sess-revoke'), {
    ok: true,
    strictView: true,
    present: ['player', 'clerk'],
    confirmed: true
  });

  // Revoke operator privileges at runtime.
  opActive = false;
  assert.equal(ctrl.operatorAvailable, false);
  assert.deepEqual(ctrl.collectPresent('sess-revoke'), []);
  assert.equal(ctrl.getState('sess-revoke').operatorAvailable, false);
  assert.equal(ctrl.getState('sess-revoke').enabled, false);
  assert.deepEqual(ctrl.resolveTurnView('sess-revoke'), {
    ok: false,
    reason: 'operator_unavailable',
    strictView: false,
    present: []
  });
}

console.log('test-strict-view.mjs: PASS');
