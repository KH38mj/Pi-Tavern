import test from 'node:test';
import assert from 'node:assert/strict';

import {
  PROTOCOL_OPTIONS,
  NATIVE_PROVIDER_SUGGESTIONS,
  COMPAT_TRISTATE_OPTIONS,
  isSupportedProtocol,
  isDirectSupportedProtocol,
  protocolShortLabel,
  suggestApiForNativeProvider,
  credentialStatusInfo,
  piModelsConfigStatusInfo,
  unselectableReasonLabel,
  formatRouteApiError,
  isMultiRouteMode,
  modelsForRoute,
  preferredModelForRoute,
  modelSupportsVision,
  summarizeModelCapabilities,
  buildCompatPayload,
  buildCreateRoutePayload,
  buildUpdateRoutePayload,
  buildStoredProbePayload,
  buildDraftProbePayload,
  routeDraftScopeKey,
  shouldClearDraftCredential,
  formatTurnRouteSummary
} from '../internal/webui/static/routes-ui.js';

test('protocol whitelist distinguishes direct vs Pi-only protocols', () => {
  assert.equal(PROTOCOL_OPTIONS.length, 5);
  assert.equal(isSupportedProtocol('openai-completions'), true);
  assert.equal(isSupportedProtocol('anthropic-messages'), true);
  assert.equal(isSupportedProtocol('mistral-conversations'), true);
  assert.equal(isSupportedProtocol('anthropic'), false);
  assert.equal(isSupportedProtocol('custom'), false);

  assert.equal(isDirectSupportedProtocol('openai-completions'), true);
  assert.equal(isDirectSupportedProtocol('openai-responses'), true);
  assert.equal(isDirectSupportedProtocol('google-generative-ai'), true);
  assert.equal(isDirectSupportedProtocol('anthropic-messages'), false);
  assert.equal(isDirectSupportedProtocol('mistral-conversations'), false);

  assert.equal(protocolShortLabel('anthropic-messages'), 'Messages');
  assert.equal(suggestApiForNativeProvider('anthropic'), 'anthropic-messages');
  assert.equal(suggestApiForNativeProvider('deepseek'), 'openai-completions');
  assert.ok(NATIVE_PROVIDER_SUGGESTIONS.length >= 11);
});

test('credentialStatusInfo distinguishes configured, not_required, missing, revoked and pi_rpc auth', () => {
  assert.deepEqual(credentialStatusInfo({ authMode: 'required', credentialStatus: 'configured', credentialVersion: 3 }, 'direct'), {
    text: '已配置 · v3', tone: 'ok', ready: true
  });
  assert.deepEqual(credentialStatusInfo({ authMode: 'required', credentialStatus: 'missing' }, 'direct'), {
    text: '缺失密钥', tone: 'warn', ready: false
  });
  assert.deepEqual(credentialStatusInfo({ authMode: 'required', credentialStatus: 'revoked' }, 'direct'), {
    text: '已撤权', tone: 'error', ready: false
  });
  assert.equal(credentialStatusInfo({ authMode: 'none', credentialStatus: 'not_required' }, 'direct').ready, true);
  assert.equal(credentialStatusInfo({ authMode: 'none', credentialStatus: 'not_required' }, 'pi_rpc').ready, false);
});

test('piModelsConfigStatusInfo flags manual and projection_sync_pending states', () => {
  assert.equal(piModelsConfigStatusInfo('manual').manual, true);
  assert.equal(piModelsConfigStatusInfo('manual').needsRecovery, false);
  assert.equal(piModelsConfigStatusInfo('managed_stale').needsRecovery, true);
  assert.equal(piModelsConfigStatusInfo('managed_pending_marker').needsRecovery, true);
  assert.equal(piModelsConfigStatusInfo('managed').tone, 'ok');
});

test('formatRouteApiError maps all P1/P2/P4 error codes to clear messages', () => {
  for (const code of [
    'stale_selection',
    'revision_conflict',
    'unsupported_protocol',
    'invalid_outbound_url',
    'invalid_auth_mode_scope',
    'invalid_credential_syntax',
    'credential_required',
    'credential_missing',
    'credential_revoked',
    'credential_scope_mismatch',
    'capability_unsupported',
    'projection_sync_pending',
    'summary_route_unresolved',
    'no_active_route',
    'route_not_found',
    'model_not_found',
    'denied',
    'upstream_probe_failed'
  ]) {
    const msg = formatRouteApiError({ code });
    assert.ok(msg.length > 5 && msg !== code, `code ${code} should map to descriptive message, got: ${msg}`);
  }
  assert.match(formatRouteApiError({ code: 'upstream_probe_failed', data: { detail: 'connection refused' } }), /connection refused/);
  assert.match(unselectableReasonLabel('unsupported_protocol'), /Pi/);
});

test('modelsForRoute preserves opaque model IDs with slashes and isolates same-name models by routeId', () => {
  const catalog = [
    { routeId: 'rt_a', modelId: 'org/sub/shared-model', name: 'Shared A', input: ['text', 'image'], reasoning: true, contextWindow: 128000, maxOutput: 8192, selectable: true },
    { routeId: 'rt_b', modelId: 'org/sub/shared-model', name: 'Shared B', input: ['text'], reasoning: false, contextWindow: 32000, selectable: true }
  ];
  const listA = modelsForRoute('rt_a', catalog);
  const listB = modelsForRoute('rt_b', catalog);
  assert.equal(listA.length, 1);
  assert.equal(listB.length, 1);
  assert.equal(listA[0].name, 'Shared A');
  assert.equal(listB[0].name, 'Shared B');
  assert.equal(modelSupportsVision(listA[0]), true);
  assert.equal(modelSupportsVision(listB[0]), false);

  const badgesB = summarizeModelCapabilities(listB[0]).map(b => b.text);
  assert.ok(badgesB.includes('仅文本'));
  assert.ok(badgesB.includes('窗口 32k'));
  assert.equal(preferredModelForRoute({ routeId: 'rt_a', defaultModel: 'org/sub/shared-model' }, catalog), 'org/sub/shared-model');
});

test('strict payload builders separate stored vs draft probe and never leak apiKey on update', () => {
  const stored = buildStoredProbePayload('rt_abc');
  assert.deepEqual(stored, { mode: 'stored', routeId: 'rt_abc' });
  assert.equal('apiKey' in stored, false);
  assert.equal('baseUrl' in stored, false);

  const draftReq = buildDraftProbePayload({ api: 'openai-completions', baseUrl: 'http://127.0.0.1:9000/v1', authMode: 'required', apiKey: 'SYNTH-1' });
  assert.deepEqual(draftReq, {
    mode: 'draft',
    api: 'openai-completions',
    baseUrl: 'http://127.0.0.1:9000/v1',
    authMode: 'required',
    apiKey: 'SYNTH-1'
  });

  const draftNone = buildDraftProbePayload({ api: 'openai-completions', baseUrl: 'http://127.0.0.1:9000/v1', authMode: 'none', apiKey: 'SHOULD_NOT_SEND' });
  assert.equal('apiKey' in draftNone, false);
  assert.equal(draftNone.authMode, 'none');

  const createPayload = buildCreateRoutePayload({
    kind: 'custom',
    displayName: 'Relay A',
    api: 'openai-completions',
    baseUrl: 'http://127.0.0.1:9000/v1',
    authMode: 'required',
    apiKey: 'SYNTH-A',
    models: [{ id: 'org/model-a', contextWindow: 65536, maxOutput: 4096, vision: false, thinking: true }],
    compat: { supportsDeveloperRole: true, maxTokensField: 'max_completion_tokens', badKey: true }
  }, 5);
  assert.equal(createPayload.configVersion, 5);
  assert.equal(createPayload.defaultModel, 'org/model-a');
  assert.deepEqual(createPayload.compat, { supportsDeveloperRole: true, maxTokensField: 'max_completion_tokens' });

  const updatePayload = buildUpdateRoutePayload({
    kind: 'custom',
    displayName: 'Relay A Edited',
    api: 'openai-responses',
    baseUrl: 'http://127.0.0.1:9001/v1',
    authMode: 'required',
    apiKey: 'MUST_NOT_APPEAR',
    defaultModel: 'org/model-a',
    models: [{ id: 'org/model-a', vision: true, thinking: false }]
  }, 'rt_a', 2);
  assert.equal('apiKey' in updatePayload, false);
  assert.equal(updatePayload.routeId, 'rt_a');
  assert.equal(updatePayload.version, 2);
});

test('isMultiRouteMode and formatTurnRouteSummary behave accurately', () => {
  assert.equal(isMultiRouteMode({ routes: [] }), false);
  assert.equal(isMultiRouteMode({ routes: [{ routeId: 'rt_legacy_v1' }] }), false);
  assert.equal(isMultiRouteMode({ routes: [{ routeId: 'rt_custom_1' }] }), true);
  assert.equal(isMultiRouteMode({ routes: [{ routeId: 'rt_legacy_v1' }, { routeId: 'rt_b' }] }), true);

  assert.equal(
    formatTurnRouteSummary({ routeName: '线路 A', modelId: 'm1', configuredApi: 'openai-completions', api: 'openai-responses', fallbackUsed: true }),
    '线路 A · m1 · Responses（自 Chat 回退）'
  );
});

test('buildCompatPayload preserves explicit false and true booleans while omitting unset values', () => {
  assert.deepEqual(COMPAT_TRISTATE_OPTIONS.map(o => o.value), ['', 'true', 'false']);

  assert.deepEqual(buildCompatPayload({
    supportsDeveloperRole: false,
    supportsReasoningEffort: 'false',
    supportsStore: true,
    requiresToolResultName: 'true',
    requiresThinkingAsText: '',
    maxTokensField: 'max_tokens',
    unknownKey: false
  }), {
    supportsDeveloperRole: false,
    supportsReasoningEffort: false,
    supportsStore: true,
    requiresToolResultName: true,
    maxTokensField: 'max_tokens'
  });

  assert.deepEqual(buildCompatPayload({
    supportsDeveloperRole: null,
    supportsStore: undefined,
    requiresToolResultName: ''
  }), {});

  const created = buildCreateRoutePayload({
    kind: 'custom',
    displayName: 'Proxy False Compat',
    api: 'openai-completions',
    baseUrl: 'http://127.0.0.1:9000/v1',
    authMode: 'none',
    models: [{ id: 'proxy/model' }],
    compat: { supportsDeveloperRole: false, supportsStore: false }
  }, 3);
  assert.deepEqual(created.compat, { supportsDeveloperRole: false, supportsStore: false });

  const updated = buildUpdateRoutePayload({
    kind: 'custom',
    displayName: 'Proxy False Compat',
    api: 'openai-completions',
    baseUrl: 'http://127.0.0.1:9000/v1',
    authMode: 'none',
    defaultModel: 'proxy/model',
    models: [{ id: 'proxy/model' }],
    compat: { supportsDeveloperRole: false, supportsStore: 'false', requiresThinkingAsText: '' }
  }, 'rt_proxy', 4);
  assert.deepEqual(updated.compat, { supportsDeveloperRole: false, supportsStore: false });
});

test('routeDraftScopeKey & shouldClearDraftCredential bind credentials across target fields for custom and native routes', () => {
  const baseCustom = {
    kind: 'custom',
    displayName: 'Route A',
    baseUrl: 'http://127.0.0.1:9001/v1',
    api: 'openai-completions',
    authMode: 'required',
    defaultModel: 'm1'
  };
  const s1 = routeDraftScopeKey(baseCustom, { mode: 'create', routeId: '' });
  // Non-sensitive edits (displayName, defaultModel) keep the exact same scope.
  const s1Renamed = routeDraftScopeKey({ ...baseCustom, displayName: 'Route A Renamed', defaultModel: 'm2' }, { mode: 'create', routeId: '' });
  assert.equal(shouldClearDraftCredential(s1, s1Renamed), false);

  // URL change clears draft credential.
  const sUrl = routeDraftScopeKey({ ...baseCustom, baseUrl: 'http://127.0.0.1:9002/v1' }, { mode: 'create', routeId: '' });
  assert.equal(shouldClearDraftCredential(s1, sUrl), true);

  // Protocol (api) change clears draft credential.
  const sApi = routeDraftScopeKey({ ...baseCustom, api: 'google-generative-ai' }, { mode: 'create', routeId: '' });
  assert.equal(shouldClearDraftCredential(s1, sApi), true);

  // authMode change clears draft credential.
  const sAuth = routeDraftScopeKey({ ...baseCustom, authMode: 'none' }, { mode: 'create', routeId: '' });
  assert.equal(shouldClearDraftCredential(s1, sAuth), true);

  // Switching route ID or mode clears draft credential.
  const sOtherRoute = routeDraftScopeKey(baseCustom, { mode: 'edit', routeId: 'rt_other' });
  assert.equal(shouldClearDraftCredential(s1, sOtherRoute), true);

  // Native route: changing nativeProvider, baseUrl, or api clears draft credential.
  const baseNative = {
    kind: 'native',
    nativeProvider: 'deepseek',
    baseUrl: '',
    api: 'openai-completions',
    authMode: 'required'
  };
  const n1 = routeDraftScopeKey(baseNative, { mode: 'create', routeId: '' });
  const nProv = routeDraftScopeKey({ ...baseNative, nativeProvider: 'openai' }, { mode: 'create', routeId: '' });
  const nUrl = routeDraftScopeKey({ ...baseNative, baseUrl: 'http://127.0.0.1:9009/v1' }, { mode: 'create', routeId: '' });
  const nApi = routeDraftScopeKey({ ...baseNative, api: 'anthropic-messages' }, { mode: 'create', routeId: '' });
  assert.equal(shouldClearDraftCredential(n1, nProv), true);
  assert.equal(shouldClearDraftCredential(n1, nUrl), true);
  assert.equal(shouldClearDraftCredential(n1, nApi), true);
  // Switching kind custom <-> native clears draft credential.
  assert.equal(shouldClearDraftCredential(s1, n1), true);
});
