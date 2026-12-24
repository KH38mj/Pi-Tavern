// Pure diagnostic report helper for GET /api/usage. It groups the usage ledger
// attempts and story activity runs by runId internally, then emits only
// anonymous ordinals, whitelisted story/tool tokens, external operation counts,
// known usage numbers and attempt status counts. No raw id, model name, cost,
// tool name, parameter, result or unknown text can reach the output object.
export const ACTIVITY_REPORT_LIMITS = Object.freeze({ runs: 100, tools: 100 });

const STORY_KEYS = new Set(['staging', 'committed', 'rejected', 'revoked']);
const TOOL_KIND_KEYS = new Set(['card_lore', 'recall_history', 'memory_store', 'update_vars', 'other']);
const TOOL_STATUS_KEYS = new Set(['running', 'returned', 'failed', 'cancelled', 'denied']);
const ATTEMPT_STATUS_KEYS = ['success', 'error', 'cancelled', 'pending'];
const USAGE_FIELDS = ['input', 'read', 'write', 'output'];
const EXTERNAL_FIELDS = [
  ['pending', 'externalPending'],
  ['returned', 'externalReturned'],
  ['unknown', 'externalUnknown']
];

function isRecord(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function safeCount(value) {
  return Number.isSafeInteger(value) && value >= 0 ? value : null;
}

function addCount(total, value) {
  if (total === null || value === null) return null;
  const sum = total + value;
  return Number.isSafeInteger(sum) ? sum : null;
}

function externalDelta(raw) {
  if (raw === undefined || raw === null) return 0;
  return safeCount(raw);
}

function runKeyOf(raw) {
  if (typeof raw !== 'string') return '';
  return raw.trim();
}

function newRunState(index) {
  return {
    index,
    story: '',
    tools: [],
    toolsTruncated: false,
    external: { pending: 0, returned: 0, unknown: 0 },
    usage: { input: 0, read: 0, write: 0, output: 0 },
    hasAttempts: false,
    attempts: { success: 0, error: 0, cancelled: 0, pending: 0, unknown: 0 }
  };
}

function createRun(runs, key) {
  const state = newRunState(runs.size + 1);
  runs.set(key, state);
  return state;
}

function applyActivity(runs, raw, limits) {
  const src = isRecord(raw) ? raw : {};
  const key = runKeyOf(src.runId);
  if (!key) return 0;
  let state = runs.get(key);
  if (!state) {
    if (runs.size >= limits.runs) return 1;
    state = createRun(runs, key);
  }
  if (!state.story && STORY_KEYS.has(src.story)) state.story = src.story;
  for (const [outKey, srcKey] of EXTERNAL_FIELDS) {
    state.external[outKey] = addCount(state.external[outKey], externalDelta(src[srcKey]));
  }
  if (src.truncated === true) state.toolsTruncated = true;
  if (Array.isArray(src.tools)) {
    for (const item of src.tools) {
      if (state.tools.length >= limits.tools) {
        state.toolsTruncated = true;
        break;
      }
      const tool = isRecord(item) ? item : {};
      state.tools.push({
        index: state.tools.length + 1,
        kind: TOOL_KIND_KEYS.has(tool.kind) ? tool.kind : 'other',
        status: TOOL_STATUS_KEYS.has(tool.status) ? tool.status : 'unknown'
      });
    }
  }
  return 0;
}

function applyAttempt(runs, raw, limits) {
  const src = isRecord(raw) ? raw : {};
  const key = runKeyOf(src.runId);
  let state = runs.get(key);
  if (!state) {
    if (runs.size >= limits.runs) return 1;
    state = createRun(runs, key);
  }
  state.hasAttempts = true;
  const status = ATTEMPT_STATUS_KEYS.includes(src.status) ? src.status : 'unknown';
  state.attempts[status] += 1;
  for (const field of USAGE_FIELDS) {
    state.usage[field] = addCount(state.usage[field], safeCount(src[field]));
  }
  return 0;
}

function finalizeRun(state, limits) {
  const usage = {};
  for (const field of USAGE_FIELDS) {
    usage[field] = state.hasAttempts ? state.usage[field] : null;
  }
  const toolsTruncated = state.toolsTruncated || state.tools.length > limits.tools;
  return {
    index: state.index,
    story: state.story || 'unknown',
    tools: state.tools.slice(0, limits.tools),
    toolsTruncated,
    external: {
      pending: state.external.pending,
      returned: state.external.returned,
      unknown: state.external.unknown
    },
    usage,
    attempts: {
      success: state.attempts.success,
      error: state.attempts.error,
      cancelled: state.attempts.cancelled,
      pending: state.attempts.pending,
      unknown: state.attempts.unknown
    }
  };
}

export function activityReport(usage) {
  const source = isRecord(usage) ? usage : {};
  const limits = ACTIVITY_REPORT_LIMITS;
  const runs = new Map();
  let runsTruncated = false;
  if (Array.isArray(source.activity)) {
    for (const raw of source.activity) {
      if (applyActivity(runs, raw, limits)) runsTruncated = true;
    }
  }
  if (Array.isArray(source.attempts)) {
    for (const raw of source.attempts) {
      if (applyAttempt(runs, raw, limits)) runsTruncated = true;
    }
  }
  const outRuns = [];
  let toolsTruncated = false;
  for (const state of runs.values()) {
    const run = finalizeRun(state, limits);
    if (run.toolsTruncated) toolsTruncated = true;
    outRuns.push(run);
  }
  return { runs: outRuns, truncated: { runs: runsTruncated, tools: toolsTruncated } };
}
