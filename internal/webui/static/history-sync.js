// Pure helpers for incremental history synchronization, parsed turn state
// caching, and Card Library virtual-slice change guarding.

const LAST_MESSAGE_ID_RE = /\{\{lastMessageId\}\}/i;

export function createTurnStateCache() {
  const cache = new WeakMap();
  return {
    get(turn) {
      if (!turn?.stateJson) return null;
      const entry = cache.get(turn);
      if (entry && entry.raw === turn.stateJson) return entry.parsed;
      let parsed = null;
      try {
        parsed = JSON.parse(turn.stateJson);
      } catch {
        parsed = null;
      }
      cache.set(turn, { raw: turn.stateJson, parsed });
      return parsed;
    },
  };
}

export function createSliceGuard() {
  let version = 0;
  let lastStart = -1;
  let lastEnd = -1;
  let lastVersion = -1;
  return {
    shouldRender(start, end) {
      if (start === lastStart && end === lastEnd && version === lastVersion) return false;
      lastStart = start;
      lastEnd = end;
      lastVersion = version;
      return true;
    },
    invalidate() {
      version++;
      lastStart = -1;
      lastEnd = -1;
      lastVersion = -1;
    },
  };
}

export function hasDepthBounds(rule) {
  const minOk = rule?.minDepth != null && !Number.isNaN(Number(rule.minDepth)) && Number(rule.minDepth) >= -1;
  const maxOk = rule?.maxDepth != null && !Number.isNaN(Number(rule.maxDepth)) && Number(rule.maxDepth) >= 0;
  return minOk || maxOk;
}

export function turnUsesLastMessageId(turn, rules) {
  if (LAST_MESSAGE_ID_RE.test(String(turn?.content ?? ''))) return true;
  if (!Array.isArray(rules) || !rules.length) return false;
  const targetPlace = turn?.role === 'user' ? 1 : 2;
  for (const rule of rules) {
    if (!rule?.markdownOnly || rule.disabled) continue;
    const placements = Array.isArray(rule.places) ? rule.places : rule.placement;
    if (Array.isArray(placements) && !placements.includes(targetPlace)) continue;
    if (LAST_MESSAGE_ID_RE.test(String(rule.tpl ?? rule.replaceString ?? ''))) return true;
  }
  return false;
}

/**
 * Plans an incremental history sync when `turns` preserves the existing prefix
 * of `prevIndexed`. Returns `{ fullReset: true }` when a full rebuild is
 * required (e.g. session switch, mid-history edit/deletion, or empty baseline).
 */
export function planHistorySync({ prevIndexed, turns, rules = [], markdownRuleApplies }) {
  const prevLen = Array.isArray(prevIndexed) ? prevIndexed.length : 0;
  const nextLen = Array.isArray(turns) ? turns.length : 0;
  if (prevLen === 0 || nextLen < prevLen) return { fullReset: true };

  // Verify prefix preservation by stable turn ID and role.
  // Allow an in-place content/stateJson update only on the last existing turn
  // (e.g. regenerate replacing the latest assistant turn).
  let lastTurnModified = false;
  for (let i = 0; i < prevLen; i++) {
    const prev = prevIndexed[i];
    const next = turns[i];
    if (!prev || !next || next.__pending) return { fullReset: true };
    if (prev.id == null || next.id == null || prev.id !== next.id) return { fullReset: true };
    if (prev.role !== next.role) return { fullReset: true };
    if (prev.content !== next.content) {
      if (i === prevLen - 1 && nextLen === prevLen) {
        lastTurnModified = true;
      } else {
        return { fullReset: true };
      }
    }
  }
  for (let i = prevLen; i < nextLen; i++) {
    if (!turns[i] || turns[i].__pending) return { fullReset: true };
  }

  const depthBoundedRules = rules.filter(hasDepthBounds);
  const lengthChanged = nextLen !== prevLen;
  const extractIndices = [];
  const dirtySet = new Set();

  let oldLastAssistant = -1;
  for (let i = prevLen - 1; i >= 0; i--) {
    if (prevIndexed[i].role === 'assistant') { oldLastAssistant = i; break; }
  }
  let newLastAssistant = -1;
  for (let i = nextLen - 1; i >= 0; i--) {
    if (turns[i].role === 'assistant') { newLastAssistant = i; break; }
  }
  if (oldLastAssistant !== newLastAssistant && oldLastAssistant >= 0) {
    dirtySet.add(oldLastAssistant);
  }

  for (let i = 0; i < prevLen; i++) {
    const prev = prevIndexed[i];
    const next = turns[i];
    const oldDepth = prevLen - 1 - i;
    const newDepth = nextLen - 1 - i;
    let needsExtract = (i === prevLen - 1 && lastTurnModified);

    if (!needsExtract && lengthChanged && prev.hasLastMsgIdMacro) {
      needsExtract = true;
    }
    if (!needsExtract && lengthChanged && depthBoundedRules.length && typeof markdownRuleApplies === 'function') {
      const targetPlace = next.role === 'user' ? 1 : 2;
      for (const rule of depthBoundedRules) {
        if (markdownRuleApplies(rule, targetPlace, oldDepth) !== markdownRuleApplies(rule, targetPlace, newDepth)) {
          needsExtract = true;
          break;
        }
      }
    }

    if (needsExtract) {
      extractIndices.push(i);
      dirtySet.add(i);
    } else if (prev.stateJson !== next.stateJson) {
      dirtySet.add(i);
    } else if ((oldDepth <= 1) !== (newDepth <= 1) && prev.parsed?.blocks?.some(b => b.kind !== 'canvas')) {
      // Inline iframes mount live only for turnDepth <= 1; collapse when crossing out.
      dirtySet.add(i);
    }
  }

  for (let i = prevLen; i < nextLen; i++) {
    extractIndices.push(i);
    dirtySet.add(i);
  }

  const dirtyIndices = [...dirtySet].sort((a, b) => a - b);
  const minChangedIndex = dirtyIndices.length ? dirtyIndices[0] : prevLen;
  const prefixReExtracted = extractIndices.some(i => i < prevLen);

  return {
    fullReset: false,
    extractIndices,
    dirtyIndices,
    minChangedIndex,
    prefixReExtracted,
  };
}
