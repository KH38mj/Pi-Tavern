// Pure view helpers for the memory ledger panel. DOM construction and all
// network calls stay in app.js; these helpers only normalize/format API data so
// they can be checked without a browser or a live backend.

export const PROTOCOL_LABELS = Object.freeze({
  chat: 'Chat Completions',
  responses: 'Responses',
  gemini: 'Gemini',
  pi: 'Pi RPC'
});

export const PURPOSE_LABELS = Object.freeze({
  main: '主请求',
  tool: '工具续轮',
  retry: '重试',
  rollup: '归档提炼',
  raw: '原始生成'
});

export const STATUS_LABELS = Object.freeze({
  pending: '进行中',
  success: '成功',
  error: '失败',
  cancelled: '已取消'
});

const RECALL_REASON_LABELS = Object.freeze({
  phrase: '短语命中',
  term: '词项命中',
  cjk_bigram: '中文双字命中',
  category: '分类命中',
  keyword: '关键词召回',
  archive: '章节归档召回',
  pinned: '固定记忆召回',
  sticky: '置顶记忆召回',
  recent: '最近记忆召回',
  manual: '手动召回',
  fallback: '兜底召回'
});

export function asCount(value) {
  return Number.isInteger(value) && value >= 0 ? value : null;
}

export function formatCount(value) {
  const count = asCount(value);
  return count === null ? '未知' : String(count);
}

export function formatUsd(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '未知';
  if (value === 0) return '$0.00';
  const fixed = Math.abs(value) >= 0.01 ? value.toFixed(2) : value.toFixed(4);
  return `$${fixed}`;
}

export function formatCost(costUsd, priceVersion) {
  if (typeof costUsd !== 'number' || !Number.isFinite(costUsd)) return '未知（未计价）';
  const versions = Array.isArray(priceVersion)
    ? priceVersion.map(v => String(v || '').trim()).filter(Boolean)
    : [String(priceVersion || '').trim()].filter(Boolean);
  const unique = [...new Set(versions)].join('/');
  return `${formatUsd(costUsd)}（${unique ? `计价版本 ${unique}` : '计价版本未知'}）`;
}

export function purposeLabel(purpose) {
  if (purpose === null || purpose === undefined || purpose === '') return '未知用途';
  return PURPOSE_LABELS[purpose] || String(purpose);
}

export function protocolLabel(protocol) {
  if (protocol === null || protocol === undefined || protocol === '') return '未知协议';
  return PROTOCOL_LABELS[protocol] || String(protocol);
}

export function statusLabel(status) {
  if (status === null || status === undefined || status === '') return '状态未知';
  return STATUS_LABELS[status] || String(status);
}

export function recallReasonLabel(reason) {
  const raw = String(reason || '').trim();
  if (!raw) return '未注明依据';
  return RECALL_REASON_LABELS[raw] || `未知依据（${raw}）`;
}

export const matchReasonLabel = recallReasonLabel;

export function formatRunId(runId) {
  const raw = String(runId || '').trim();
  if (!raw) return '未知';
  return raw.length > 16 ? `${raw.slice(0, 8)}…${raw.slice(-4)}` : raw;
}

export function normalizeAttempt(raw, index = 0) {
  const src = raw && typeof raw === 'object' ? raw : {};
  const attemptNumber = Number.isInteger(src.attempt) && src.attempt > 0 ? src.attempt : index + 1;
  const status = typeof src.status === 'string' ? src.status : '';
  const recalls = Array.isArray(src.recalls)
    ? src.recalls.filter(item => item && typeof item === 'object').map(item => ({
      id: Number.isInteger(item.id) ? item.id : null,
      reason: typeof item.reason === 'string' ? item.reason : ''
    }))
    : [];
  return {
    runId: typeof src.runId === 'string' ? src.runId : '',
    attempt: attemptNumber,
    purpose: typeof src.purpose === 'string' ? src.purpose : '',
    protocol: typeof src.protocol === 'string' ? src.protocol : '',
    status,
    input: asCount(src.input),
    read: asCount(src.read),
    write: asCount(src.write),
    output: asCount(src.output),
    costUsd: typeof src.costUsd === 'number' && Number.isFinite(src.costUsd) ? src.costUsd : null,
    priceVersion: typeof src.priceVersion === 'string' ? src.priceVersion : '',
    createdAt: Number.isFinite(src.createdAt) && src.createdAt > 0 ? Number(src.createdAt) : null,
    window: asCount(src.window),
    estimate: asCount(src.estimate),
    reserve: asCount(src.reserve),
    recalls
  };
}

export function groupAttempts(attempts) {
  const list = Array.isArray(attempts) ? attempts : [];
  const groups = [];
  const byRun = new Map();
  list.forEach((raw, index) => {
    const item = normalizeAttempt(raw, index);
    const key = item.runId || '__unknown_run__';
    let group = byRun.get(key);
    if (!group) {
      group = { runId: item.runId, attempts: [] };
      byRun.set(key, group);
      groups.push(group);
    }
    group.attempts.push(item);
  });
  return groups;
}

function sumCount(attempts, field) {
  if (!attempts.length) return null;
  let total = 0;
  for (const attempt of attempts) {
    const value = attempt[field];
    if (!Number.isInteger(value) || value < 0) return null;
    total += value;
  }
  return total;
}

function sumCost(attempts) {
  if (!attempts.length) return null;
  let total = 0;
  for (const attempt of attempts) {
    if (typeof attempt.costUsd !== 'number' || !Number.isFinite(attempt.costUsd)) return null;
    total += attempt.costUsd;
  }
  return total;
}

export function summarizeAttempts(attempts) {
  const list = (Array.isArray(attempts) ? attempts : []).map((raw, index) => normalizeAttempt(raw, index));
  const statuses = { pending: 0, success: 0, error: 0, cancelled: 0, other: 0 };
  let recallCount = 0;
  let costAttempts = 0;
  const priceVersions = [];
  for (const attempt of list) {
    if (Object.prototype.hasOwnProperty.call(statuses, attempt.status) && attempt.status !== 'other') {
      statuses[attempt.status]++;
    } else {
      statuses.other++;
    }
    recallCount += attempt.recalls.length;
    if (attempt.costUsd !== null) {
      costAttempts++;
      if (attempt.priceVersion && !priceVersions.includes(attempt.priceVersion)) {
        priceVersions.push(attempt.priceVersion);
      }
    }
  }
  const costUsd = costAttempts === list.length && list.length ? sumCost(list) : null;
  return {
    count: list.length,
    statuses,
    input: sumCount(list, 'input'),
    read: sumCount(list, 'read'),
    write: sumCount(list, 'write'),
    output: sumCount(list, 'output'),
    costUsd,
    priceVersions,
    recallCount
  };
}

export function budgetSummary(source) {
  const src = source && typeof source === 'object' ? source : {};
  const win = Number.isInteger(src.window) && src.window > 0 ? src.window : null;
  const estimate = Number.isInteger(src.estimate) && src.estimate >= 0 ? src.estimate : null;
  const reserve = Number.isInteger(src.reserve) && src.reserve >= 0 ? src.reserve : null;
  if (win === null) {
    const tail = estimate === null ? '估算未知' : `估算 ${estimate} tokens`;
    return {
      known: false,
      tone: 'unknown',
      window: null,
      estimate,
      reserve,
      remaining: null,
      text: `窗口未知 · ${tail} · 剩余预算无法估算`
    };
  }
  if (estimate === null) {
    return {
      known: false,
      tone: 'unknown',
      window: win,
      estimate,
      reserve,
      remaining: null,
      text: `窗口 ${win} · 估算未知 · 剩余预算无法估算`
    };
  }
  if (reserve === null) {
    return {
      known: false,
      tone: 'unknown',
      window: win,
      estimate,
      reserve,
      remaining: null,
      text: `窗口 ${win} · 估算 ${estimate} tokens · 预留未知 · 剩余预算无法估算`
    };
  }
  const remaining = win - estimate - reserve;
  const base = `窗口 ${win} · 估算 ${estimate} tokens · 预留 ${reserve} tokens`;
  if (remaining < 0) {
    return {
      known: false,
      tone: 'over',
      window: win,
      estimate,
      reserve,
      remaining,
      text: `${base} · 估算超出 ${Math.abs(remaining)} tokens`
    };
  }
  return {
    known: true,
    tone: remaining === 0 ? 'tight' : 'ok',
    window: win,
    estimate,
    reserve,
    remaining,
    text: `${base} · 剩余预算估算 ~${remaining} tokens`
  };
}

export function memoryRevision(memory) {
  const rev = memory?.revision;
  return Number.isInteger(rev) && rev >= 0 ? rev : 0;
}

export function isMemoryLocked(memory) {
  return memory?.locked === true;
}

export function isMemoryHidden(memory) {
  return !!(memory && (memory.hidden === true || memory.hiddenForSession === true || memory.hiddenInSession === true));
}

export function memoryHistory(memory) {
  const raw = Array.isArray(memory?.history) ? memory.history : [];
  return raw
    .filter(entry => entry && typeof entry === 'object')
    .map(entry => ({
      content: typeof entry.content === 'string' ? entry.content : '',
      reason: typeof entry.reason === 'string' ? entry.reason : '',
      fromTurnId: Number.isInteger(entry.fromTurnId) && entry.fromTurnId > 0 ? entry.fromTurnId : 0,
      toTurnId: Number.isInteger(entry.toTurnId) && entry.toTurnId > 0 ? entry.toTurnId : 0,
      createdAt: Number.isFinite(entry.createdAt) && entry.createdAt > 0 ? Number(entry.createdAt) : null
    }));
}

const MEMORY_ACTIONS = new Set(['replace', 'lock', 'unlock', 'hide', 'undo']);

export function buildMemoryActionPayload(input) {
  const src = input && typeof input === 'object' ? input : {};
  const sessionId = typeof src.sessionId === 'string' ? src.sessionId.trim() : '';
  if (!sessionId) throw new Error('缺少会话 ID，无法操作记忆');
  const id = Number(src.id);
  if (!Number.isInteger(id) || id <= 0) throw new Error('记忆编号无效，请刷新后重试');
  const revision = Number(src.revision);
  if (!Number.isInteger(revision) || revision < 0) throw new Error('记忆版本号无效，请刷新后重试');
  const action = String(src.action || '');
  if (!MEMORY_ACTIONS.has(action)) throw new Error('不支持的记忆操作');
  const payload = { sessionId, id, revision, action };
  if (action === 'replace') {
    const content = typeof src.content === 'string' ? src.content.trim() : '';
    const reason = typeof src.reason === 'string' ? src.reason.trim() : '';
    if (!content) throw new Error('确认更正必须填写更正后的内容');
    if (!reason) throw new Error('确认更正必须填写变化依据');
    payload.content = content;
    payload.reason = reason;
  }
  return payload;
}
