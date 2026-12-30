// Pure helpers for P4 player-facing provider routes, credentials, model catalog,
// active/summary selection, capability indicators, and error recovery.

export const PROTOCOL_OPTIONS = Object.freeze([
  { value: 'openai-completions', label: 'OpenAI Chat Completions (/chat/completions)', shortLabel: 'Chat', direct: true, pi: true },
  { value: 'openai-responses', label: 'OpenAI Responses (/responses)', shortLabel: 'Responses', direct: true, pi: true },
  { value: 'google-generative-ai', label: 'Google Gemini 原生 (/v1beta)', shortLabel: 'Gemini', direct: true, pi: true },
  { value: 'anthropic-messages', label: 'Anthropic Messages (/v1/messages · 需 Pi)', shortLabel: 'Messages', direct: false, pi: true },
  { value: 'mistral-conversations', label: 'Mistral Conversations (需 Pi)', shortLabel: 'Mistral', direct: false, pi: true }
]);

export const NATIVE_PROVIDER_SUGGESTIONS = Object.freeze([
  { id: 'openai', label: 'OpenAI', defaultApi: 'openai-responses' },
  { id: 'anthropic', label: 'Anthropic', defaultApi: 'anthropic-messages' },
  { id: 'google', label: 'Google Gemini', defaultApi: 'google-generative-ai' },
  { id: 'deepseek', label: 'DeepSeek', defaultApi: 'openai-completions' },
  { id: 'moonshotai', label: 'Moonshot AI', defaultApi: 'openai-completions' },
  { id: 'kimi-coding', label: 'Kimi Coding', defaultApi: 'openai-completions' },
  { id: 'zai', label: 'Z.AI', defaultApi: 'openai-completions' },
  { id: 'qwen-token-plan-cn', label: 'Qwen Token Plan CN', defaultApi: 'openai-completions' },
  { id: 'xai', label: 'xAI', defaultApi: 'openai-responses' },
  { id: 'minimax', label: 'MiniMax', defaultApi: 'anthropic-messages' },
  { id: 'mistral', label: 'Mistral', defaultApi: 'mistral-conversations' }
]);

export const COMPAT_BOOLEAN_KEYS = Object.freeze([
  { key: 'supportsDeveloperRole', label: '支持 developer 角色' },
  { key: 'supportsReasoningEffort', label: '支持 reasoning_effort' },
  { key: 'supportsStore', label: '支持 store 字段' },
  { key: 'requiresToolResultName', label: '工具结果需要 name' },
  { key: 'requiresThinkingAsText', label: '思考块按文本回传' }
]);

export const COMPAT_TRISTATE_OPTIONS = Object.freeze([
  { value: '', label: '默认' },
  { value: 'true', label: '开启' },
  { value: 'false', label: '关闭' }
]);

export const COMPAT_MAX_TOKENS_OPTIONS = Object.freeze([
  { value: '', label: '默认（按协议自动）' },
  { value: 'max_tokens', label: 'max_tokens' },
  { value: 'max_completion_tokens', label: 'max_completion_tokens' }
]);

export const CONTEXT_WINDOW_MIN = 1024;
export const CONTEXT_WINDOW_MAX = 10000000;
export const MAX_OUTPUT_MIN = 1;
export const MAX_OUTPUT_MAX = 1000000;

export function getProtocolMeta(api) {
  const key = String(api || '').trim();
  return PROTOCOL_OPTIONS.find(p => p.value === key) || null;
}

export function isSupportedProtocol(api) {
  return getProtocolMeta(api) !== null;
}

export function isDirectSupportedProtocol(api) {
  const meta = getProtocolMeta(api);
  return Boolean(meta && meta.direct);
}

export function protocolShortLabel(api) {
  const meta = getProtocolMeta(api);
  return meta ? meta.shortLabel : (String(api || '').trim() || '未知协议');
}

export function protocolDisplayLabel(api) {
  const meta = getProtocolMeta(api);
  return meta ? meta.label : (String(api || '').trim() || '未知协议');
}

export function suggestApiForNativeProvider(providerId) {
  const key = String(providerId || '').trim().toLowerCase();
  const found = NATIVE_PROVIDER_SUGGESTIONS.find(p => p.id === key);
  return found ? found.defaultApi : '';
}

export function credentialStatusInfo(route, effectiveRuntimeMode = 'direct') {
  const status = String(route?.credentialStatus || '').trim();
  const authMode = String(route?.authMode || 'required').trim();
  const ver = Number(route?.credentialVersion) || 0;
  if (authMode === 'none' || status === 'not_required') {
    if (effectiveRuntimeMode === 'pi_rpc') {
      return { text: '本地免认证（Pi 模式需密钥）', tone: 'warn', ready: false };
    }
    return { text: '本地免认证', tone: 'ok', ready: true };
  }
  if (status === 'configured') {
    return { text: ver > 0 ? `已配置 · v${ver}` : '已配置', tone: 'ok', ready: true };
  }
  if (status === 'revoked') {
    return { text: '已撤权', tone: 'error', ready: false };
  }
  return { text: '缺失密钥', tone: 'warn', ready: false };
}

export function piModelsConfigStatusInfo(kind, notice = '') {
  const k = String(kind || 'missing').trim();
  if (k === 'managed') {
    return { text: '托管 Pi 配置已同步', tone: 'ok', needsRecovery: false, manual: false };
  }
  if (k === 'manual') {
    return {
      text: notice || '检测到手工维护的 pi/models.json（保存线路或凭证时不会覆盖）',
      tone: 'warn',
      needsRecovery: false,
      manual: true
    };
  }
  if (k === 'managed_stale' || k === 'managed_pending_marker') {
    return {
      text: notice || '托管 Pi 配置同步待恢复（projection_sync_pending），出站前将自动重试或阻断',
      tone: 'error',
      needsRecovery: true,
      manual: false
    };
  }
  return { text: '尚未建立托管 Pi 配置', tone: 'muted', needsRecovery: false, manual: false };
}

export function unselectableReasonLabel(reason) {
  switch (String(reason || '').trim()) {
    case 'unsupported_protocol': return '当前模式不支持此协议（需切换 Pi 运行时）';
    case 'credential_missing': return '缺失密钥';
    case 'credential_revoked': return '密钥已撤权';
    case 'pi_auth_required': return 'Pi 模式不支持免认证，请配置密钥';
    case 'invalid_auth_mode_scope': return '免认证仅限本地回环自定义线路';
    case 'pi_rpc_required': return '需切换至 Pi 运行时';
    default: return reason ? String(reason) : '当前不可选';
  }
}

export function formatRouteApiError(err, fallback = '操作失败') {
  if (!err) return fallback;
  const code = String(err.code || err.message || '').trim();
  const detail = typeof err.data?.detail === 'string' ? err.data.detail.trim() : '';
  switch (code) {
    case 'stale_selection':
      return '线路或配置已在其他位置变更，已同步最新状态，请核对当前线路后再试。';
    case 'revision_conflict':
      return '配置版本已过期（并发修改冲突），请刷新最新线路状态后再保存。';
    case 'unsupported_protocol':
      return '当前运行模式不支持该协议，请切换至 Pi 运行时或选择受支持的协议。';
    case 'invalid_outbound_url':
      return '接口地址不合法或被安全策略拦截（仅允许合法 http/https 地址，非回环模式默认阻断内网/回环）。';
    case 'invalid_auth_mode_scope':
      return '免认证（authMode=none）仅限本地回环自定义线路，且不可携带密钥。';
    case 'invalid_credential_syntax':
      return '密钥格式非法：不允许空白、控制字符、!命令前缀或 $ENV 环境变量语法。';
    case 'credential_required':
      return '当前操作需要有效密钥：草稿探活不会借用已存密钥，请显式填写密钥后再试。';
    case 'credential_missing':
      return '当前线路尚未配置密钥，请前往线路管理配置密钥后再发送。';
    case 'credential_revoked':
      return '当前线路密钥已撤权，请前往线路管理重新设置密钥或切换其他线路。';
    case 'credential_scope_mismatch':
      return '已存线路探活不可同时修改地址、协议或密钥；如需探测新配置请使用草稿探活。';
    case 'capability_unsupported':
      return '当前模型不支持所附能力（例如纯文本模型不支持图片附件），请移除附件或切换支持视觉的模型。';
    case 'projection_sync_pending':
    case 'config_out_of_sync':
      return '托管 Pi 配置同步待恢复（projection_sync_pending），已阻断出站，请重试同步或检查数据目录权限。';
    case 'summary_route_unresolved':
      return '摘要线路处于未解析状态，已阻断自动/手动摘要以防误发主线路，请在设置中指定新摘要线路或确认跟随主线路。';
    case 'no_active_route':
      return '尚未选择当前对话线路，请在底部工具栏或设置中选择可用线路与模型。';
    case 'route_not_found':
      return '目标线路不存在或已被删除，请刷新线路列表并重新选择。';
    case 'model_not_found':
      return '目标模型不在该线路的可用目录中，请检查模型 ID 或重新拉取模型列表。';
    case 'denied':
      return '权限被拒绝：线路、凭证与探活操作仅限桌面主窗口或本机回环同源访问（远程只读访客不可修改）。';
    case 'upstream_probe_failed':
      return detail ? `上游探活失败：${detail}` : '上游探活失败，请检查地址、协议与密钥。';
    case 'invalid_shape':
      return '表单字段格式不完整或包含非法字段，请检查必填项后重试。';
    default: {
      const msg = String(err.message || '').trim();
      if (msg.includes('summary_route_unresolved')) {
        return `摘要线路未解析，已阻断代发：${msg}`;
      }
      if (msg.includes('projection_sync_pending') || msg.includes('config_out_of_sync')) {
        return '托管 Pi 配置同步待恢复，已阻断出站，请点击重试同步。';
      }
      return msg || fallback;
    }
  }
}

export function isMultiRouteMode(routesState) {
  const routes = Array.isArray(routesState?.routes) ? routesState.routes : [];
  if (routes.length > 1) return true;
  if (routes.length === 1 && routes[0]?.routeId !== 'rt_legacy_v1') return true;
  return false;
}

export function modelsForRoute(routeId, catalog = [], routesState = null) {
  const rid = String(routeId || '').trim();
  if (!rid) return [];
  const entries = [];
  const seen = new Set();
  for (const m of (Array.isArray(catalog) ? catalog : [])) {
    if (String(m?.routeId || '') !== rid) continue;
    const mid = String(m?.modelId || '').trim();
    if (!mid || seen.has(mid)) continue;
    seen.add(mid);
    entries.push(m);
  }
  const route = (Array.isArray(routesState?.routes) ? routesState.routes : []).find(r => r.routeId === rid);
  if (route) {
    const declared = Array.isArray(route?.modelOverrides?.models) ? route.modelOverrides.models : [];
    for (const spec of declared) {
      const mid = String(spec?.id || '').trim();
      if (!mid || seen.has(mid)) continue;
      seen.add(mid);
      entries.push({
        routeId: rid,
        routeName: route.displayName,
        routeKind: route.kind,
        modelId: mid,
        name: spec.name || mid,
        api: route.api,
        contextWindow: Number(spec.contextWindow) || 0,
        maxOutput: Number(spec.maxOutput) || 0,
        reasoning: Boolean(spec.thinking),
        input: spec.vision ? ['text', 'image'] : ['text'],
        credentialStatus: route.credentialStatus,
        catalogVisible: true,
        credentialReady: route.credentialStatus === 'configured' || route.credentialStatus === 'not_required',
        selectable: route.credentialStatus === 'configured' || route.credentialStatus === 'not_required'
      });
    }
    const defModel = String(route.defaultModel || '').trim();
    if (defModel && !seen.has(defModel)) {
      seen.add(defModel);
      entries.push({
        routeId: rid,
        routeName: route.displayName,
        routeKind: route.kind,
        modelId: defModel,
        name: defModel,
        api: route.api,
        contextWindow: 0,
        maxOutput: 0,
        reasoning: false,
        input: ['text', 'image'],
        credentialStatus: route.credentialStatus,
        catalogVisible: true,
        credentialReady: route.credentialStatus === 'configured' || route.credentialStatus === 'not_required',
        selectable: route.credentialStatus === 'configured' || route.credentialStatus === 'not_required'
      });
    }
  }
  return entries;
}

export function findCatalogModel(routeId, modelId, catalog = [], routesState = null) {
  const rid = String(routeId || '').trim();
  const mid = String(modelId || '').trim();
  if (!rid || !mid) return null;
  const list = modelsForRoute(rid, catalog, routesState);
  return list.find(m => m.modelId === mid) || null;
}

export function preferredModelForRoute(route, catalog = [], routesState = null) {
  if (!route) return '';
  const list = modelsForRoute(route.routeId, catalog, routesState);
  const def = String(route.defaultModel || '').trim();
  if (def && list.some(m => m.modelId === def)) return def;
  const firstSelectable = list.find(m => m.selectable);
  if (firstSelectable) return firstSelectable.modelId;
  return list[0]?.modelId || def || '';
}

export function modelSupportsVision(modelEntry) {
  if (!modelEntry) return true; // unknown -> do not falsely block
  const input = Array.isArray(modelEntry.input) ? modelEntry.input : [];
  if (!input.length) return true;
  return input.includes('image');
}

export function formatTokenCount(n) {
  const num = Number(n) || 0;
  if (num <= 0) return '';
  if (num >= 1000000) return `${(num / 1000000).toFixed(num % 1000000 === 0 ? 0 : 1)}M`;
  if (num >= 1000) return `${Math.round(num / 1000)}k`;
  return String(num);
}

export function summarizeModelCapabilities(modelEntry) {
  const badges = [];
  if (!modelEntry) return badges;
  const win = formatTokenCount(modelEntry.contextWindow);
  if (win) badges.push({ text: `窗口 ${win}`, tone: 'neutral' });
  const maxOut = formatTokenCount(modelEntry.maxOutput);
  if (maxOut) badges.push({ text: `输出 ≤${maxOut}`, tone: 'neutral' });
  if (Array.isArray(modelEntry.input) && modelEntry.input.length > 0) {
    if (modelEntry.input.includes('image')) {
      badges.push({ text: '支持图片', tone: 'ok' });
    } else {
      badges.push({ text: '仅文本', tone: 'warn' });
    }
  }
  if (modelEntry.reasoning) {
    badges.push({ text: '思考', tone: 'ok' });
  }
  return badges;
}

export function buildCompatPayload(compatState) {
  const out = {};
  if (!compatState || typeof compatState !== 'object') return out;
  for (const item of COMPAT_BOOLEAN_KEYS) {
    const val = compatState[item.key];
    if (typeof val === 'boolean') {
      out[item.key] = val;
    } else if (val === 'true') {
      out[item.key] = true;
    } else if (val === 'false') {
      out[item.key] = false;
    }
  }
  const mtf = String(compatState.maxTokensField || '').trim();
  if (mtf === 'max_tokens' || mtf === 'max_completion_tokens') {
    out.maxTokensField = mtf;
  }
  return out;
}

export function sanitizeCustomModels(models) {
  const out = [];
  const seen = new Set();
  for (const raw of (Array.isArray(models) ? models : [])) {
    const id = String(raw?.id || '').trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    const spec = { id };
    const name = String(raw?.name || '').trim();
    if (name && name !== id) spec.name = name;
    const cw = Number(raw?.contextWindow);
    if (Number.isInteger(cw) && cw >= CONTEXT_WINDOW_MIN && cw <= CONTEXT_WINDOW_MAX) {
      spec.contextWindow = cw;
    } else if (cw === 0) {
      spec.contextWindow = 0;
    }
    const mo = Number(raw?.maxOutput);
    if (Number.isInteger(mo) && mo >= MAX_OUTPUT_MIN && mo <= MAX_OUTPUT_MAX) {
      spec.maxOutput = mo;
    } else if (mo === 0) {
      spec.maxOutput = 0;
    }
    spec.vision = Boolean(raw?.vision);
    spec.thinking = Boolean(raw?.thinking);
    out.push(spec);
  }
  return out;
}

export function buildCreateRoutePayload(draft, configVersion) {
  const kind = draft?.kind === 'native' ? 'native' : 'custom';
  const payload = {
    configVersion: Number(configVersion) || 1,
    displayName: String(draft?.displayName || '').trim(),
    kind,
    api: String(draft?.api || '').trim()
  };
  const baseUrl = String(draft?.baseUrl || '').trim();
  if (baseUrl) payload.baseUrl = baseUrl;
  const defaultModel = String(draft?.defaultModel || '').trim();
  if (defaultModel) payload.defaultModel = defaultModel;

  if (kind === 'native') {
    payload.nativeProvider = String(draft?.nativeProvider || '').trim();
    payload.authMode = 'required';
  } else {
    const brand = String(draft?.providerBrand || '').trim();
    if (brand) payload.providerBrand = brand;
    payload.authMode = draft?.authMode === 'none' ? 'none' : 'required';
    payload.models = sanitizeCustomModels(draft?.models);
    if (!payload.defaultModel && payload.models.length > 0) {
      payload.defaultModel = payload.models[0].id;
    }
  }

  const compat = buildCompatPayload(draft?.compat);
  if (Object.keys(compat).length > 0) payload.compat = compat;

  const apiKey = String(draft?.apiKey || '').trim();
  if (payload.authMode === 'required' && apiKey) {
    payload.apiKey = apiKey;
  }
  return payload;
}

export function buildUpdateRoutePayload(draft, routeId, version) {
  const kind = draft?.kind === 'native' ? 'native' : 'custom';
  const payload = {
    routeId: String(routeId || '').trim(),
    version: Number(version) || 1,
    displayName: String(draft?.displayName || '').trim(),
    api: String(draft?.api || '').trim(),
    baseUrl: String(draft?.baseUrl || '').trim(),
    defaultModel: String(draft?.defaultModel || '').trim(),
    compat: buildCompatPayload(draft?.compat)
  };
  if (kind === 'custom') {
    payload.providerBrand = String(draft?.providerBrand || '').trim();
    payload.authMode = draft?.authMode === 'none' ? 'none' : 'required';
    payload.models = sanitizeCustomModels(draft?.models);
  }
  return payload;
}

export function buildStoredProbePayload(routeId) {
  return { mode: 'stored', routeId: String(routeId || '').trim() };
}

export function buildDraftProbePayload(draft) {
  const authMode = draft?.authMode === 'none' ? 'none' : 'required';
  const payload = {
    mode: 'draft',
    api: String(draft?.api || '').trim(),
    baseUrl: String(draft?.baseUrl || '').trim(),
    authMode
  };
  if (authMode === 'required') {
    payload.apiKey = String(draft?.apiKey || '').trim();
  }
  return payload;
}

export function routeDraftScopeKey(draft, editorState = null) {
  const mode = String(editorState?.mode || draft?.mode || 'create').trim() || 'create';
  const routeId = String(editorState?.routeId || draft?.routeId || '').trim();
  const kind = (draft?.kind || editorState?.kind) === 'native' ? 'native' : 'custom';
  const nativeProvider = kind === 'native' ? String(draft?.nativeProvider || '').trim().toLowerCase() : '';
  const baseUrl = String(draft?.baseUrl || '').trim();
  const api = String(draft?.api || '').trim().toLowerCase();
  const authMode = kind === 'native' ? 'required' : (draft?.authMode === 'none' ? 'none' : 'required');
  return JSON.stringify([mode, routeId, kind, nativeProvider, baseUrl, api, authMode]);
}

export function shouldClearDraftCredential(prevScope, nextScope) {
  return Boolean(prevScope) && prevScope !== nextScope;
}

export function formatTurnRouteSummary(turnRoute) {
  if (!turnRoute || typeof turnRoute !== 'object') return '';
  const parts = [];
  if (turnRoute.routeName) parts.push(turnRoute.routeName);
  if (turnRoute.modelId) parts.push(turnRoute.modelId);
  if (turnRoute.api) {
    const apiLabel = protocolShortLabel(turnRoute.api);
    if (turnRoute.fallbackUsed && turnRoute.configuredApi) {
      parts.push(`${apiLabel}（自 ${protocolShortLabel(turnRoute.configuredApi)} 回退）`);
    } else {
      parts.push(apiLabel);
    }
  }
  return parts.join(' · ');
}
