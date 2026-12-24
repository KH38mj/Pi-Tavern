// Pure view helpers for the W4 per-run activity record shown inside the memory
// usage ledger. Every field is whitelisted here so unknown tool names, call IDs,
// raw arguments, results or paths from the API never reach the DOM.
import { formatRunId, groupAttempts } from './memory-panel.js';

export const ACTIVITY_STORY_LABELS = Object.freeze({
  staging: '待提交',
  committed: '已提交',
  rejected: '已拒绝',
  revoked: '已撤销'
});

export const ACTIVITY_KIND_LABELS = Object.freeze({
  card_lore: '世界书检索',
  recall_history: '历史召回',
  memory_store: '记忆归档',
  update_vars: '变量更新',
  other: '其它本地工具'
});

export const ACTIVITY_PERMISSION_LABELS = Object.freeze({
  read: '只读',
  write: '写入'
});

export const ACTIVITY_TOOL_STATUS_LABELS = Object.freeze({
  running: '进行中',
  returned: '已返回',
  failed: '失败',
  cancelled: '已取消',
  denied: '已拒绝'
});

export const ACTIVITY_LIMITS = Object.freeze({ runs: 100, tools: 100 });

const STORY_KEYS = new Set(Object.keys(ACTIVITY_STORY_LABELS));
const KIND_KEYS = new Set(Object.keys(ACTIVITY_KIND_LABELS));
const PERMISSION_KEYS = new Set(Object.keys(ACTIVITY_PERMISSION_LABELS));
const TOOL_STATUS_KEYS = new Set(Object.keys(ACTIVITY_TOOL_STATUS_LABELS));

export function activityStoryLabel(story) {
  return STORY_KEYS.has(story) ? ACTIVITY_STORY_LABELS[story] : '状态未知';
}

export function activityKindLabel(kind) {
  return KIND_KEYS.has(kind) ? ACTIVITY_KIND_LABELS[kind] : ACTIVITY_KIND_LABELS.other;
}

export function activityPermissionLabel(permission) {
  return PERMISSION_KEYS.has(permission) ? ACTIVITY_PERMISSION_LABELS[permission] : ACTIVITY_PERMISSION_LABELS.write;
}

export function activityToolStatusLabel(status) {
  return TOOL_STATUS_KEYS.has(status) ? ACTIVITY_TOOL_STATUS_LABELS[status] : '状态未知';
}

function toTimestamp(value) {
  return Number.isSafeInteger(value) && value > 0 ? value : 0;
}

function toCount(value) {
  return Number.isSafeInteger(value) && value >= 0 ? value : 0;
}

function toText(value) {
  return typeof value === 'string' ? value.trim() : '';
}

function normalizeTool(raw) {
  const src = raw && typeof raw === 'object' ? raw : {};
  return {
    seq: toCount(src.seq),
    kind: KIND_KEYS.has(src.kind) ? src.kind : 'other',
    permission: PERMISSION_KEYS.has(src.permission) ? src.permission : 'write',
    status: TOOL_STATUS_KEYS.has(src.status) ? src.status : '',
    startedAt: toTimestamp(src.startedAt),
    endedAt: toTimestamp(src.endedAt)
  };
}

function normalizeActivity(raw) {
  const src = raw && typeof raw === 'object' ? raw : {};
  const runId = toText(src.runId);
  if (!runId) return null;
  const tools = Array.isArray(src.tools)
    ? src.tools.slice(0, ACTIVITY_LIMITS.tools).map(normalizeTool)
    : [];
  return {
    runId,
    story: STORY_KEYS.has(src.story) ? src.story : '',
    turnId: toCount(src.turnId),
    ...(src.story === 'committed' && toCount(src.varEventId) ? { varEventId: src.varEventId } : {}),
    candidateId: toText(src.candidateId),
    startedAt: toTimestamp(src.startedAt),
    endedAt: toTimestamp(src.endedAt),
    tools,
    ...Object.fromEntries(['externalPending', 'externalReturned', 'externalUnknown']
      .filter(key => toCount(src[key]) > 0).map(key => [key, src[key]])),
    truncated: src.truncated === true
  };
}

export function normalizeActivityList(raw) {
  if (!Array.isArray(raw)) return [];
  const out = [];
  for (const item of raw) {
    if (out.length >= ACTIVITY_LIMITS.runs) break;
    const event = normalizeActivity(item);
    if (event) out.push(event);
  }
  return out;
}

export function formatActivityDuration(startedAt, endedAt) {
  const start = toTimestamp(startedAt);
  const end = toTimestamp(endedAt);
  if (!start || !end || end < start) return '耗时未知';
  const diff = end - start;
  if (diff < 1000) return `${diff} ms`;
  if (diff < 60000) return `${(diff / 1000).toFixed(1)} s`;
  const minutes = Math.floor(diff / 60000);
  const seconds = Math.floor((diff % 60000) / 1000);
  return `${minutes} 分 ${seconds} 秒`;
}

export function formatActivityCandidate(candidateId) {
  const raw = toText(candidateId);
  return raw ? formatRunId(raw) : '未绑定候选';
}

export function formatActivityTurn(turnId, turns) {
  const id = toCount(turnId);
  if (!id) return '未绑定楼层';
  const index = turns.findIndex(t => !t.__pending && Number(t.id) === id);
  return index < 0 ? '原楼层不可用' : `第 ${index + 1} 楼`;
}

// Merge usage attempt groups with activity-only runs. Usage groups keep their
// original order; runs that never recorded a usage attempt are appended in the
// API's recent-story.stage order and keep attempts empty (no fabricated zero).
export function mergeUsageAndActivity(attempts, activity) {
  const events = normalizeActivityList(activity);
  const byRun = new Map();
  const groups = groupAttempts(Array.isArray(attempts) ? attempts : []).map(group => {
    const merged = { runId: group.runId, attempts: group.attempts, activity: null };
    if (group.runId) byRun.set(group.runId, merged);
    return merged;
  });
  for (const event of events) {
    const matched = byRun.get(event.runId);
    if (matched) {
      if (!matched.activity) matched.activity = event;
      continue;
    }
    const group = { runId: event.runId, attempts: [], activity: event };
    byRun.set(event.runId, group);
    groups.push(group);
  }
  return groups;
}

export function isStaleUsageResponse(requestSeq, latestSeq, activeSessionId, requestedSessionId) {
  return requestSeq !== latestSeq || !activeSessionId || activeSessionId !== requestedSessionId;
}
