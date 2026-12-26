// Session-bound strict view state controller for the composer context popover.
// Keeps participant selections strictly scoped to each session ID in memory so
// switching, forking, creating ephemeral sessions, reloading, or late async
// responses can never reuse another session's participant authorization.

function normalizePresent(list) {
  const out = [];
  const seen = new Set();
  for (const raw of Array.isArray(list) ? list : []) {
    const val = String(raw ?? '').trim();
    if (!val || seen.has(val)) continue;
    seen.add(val);
    out.push(val);
  }
  return out;
}

export function parsePresentInput(raw) {
  return normalizePresent(String(raw ?? '').split(/[,，\s]+/));
}

export function createStrictViewController({ operatorAvailable = false } = {}) {
  const checkOperator = typeof operatorAvailable === 'function'
    ? () => Boolean(operatorAvailable())
    : () => Boolean(operatorAvailable);
  const bySession = new Map();
  let boundSessionId = '';
  let strictLatch = false;

  const ensureEntry = (sessionId, { inheritStrict = true } = {}) => {
    const id = String(sessionId || '').trim();
    if (!id) return null;
    const canOperate = checkOperator();
    let entry = bySession.get(id);
    if (!entry) {
      entry = {
        sessionId: id,
        enabled: canOperate && inheritStrict ? strictLatch : false,
        selectedPublic: [],
        customRaw: '',
        present: [],
        confirmed: false,
        publicParticipants: []
      };
      bySession.set(id, entry);
    }
    return entry;
  };

  const recomputePresent = entry => {
    if (!entry) return [];
    const merged = normalizePresent([
      ...entry.selectedPublic,
      ...parsePresentInput(entry.customRaw)
    ]);
    entry.present = merged;
    return merged;
  };

  const snapshotOf = entry => {
    const canOperate = checkOperator();
    if (!entry || !canOperate) {
      return {
        sessionId: boundSessionId,
        bound: Boolean(boundSessionId),
        operatorAvailable: canOperate,
        enabled: false,
        present: [],
        selectedPublic: [],
        customRaw: '',
        confirmed: false,
        publicParticipants: []
      };
    }
    return {
      sessionId: entry.sessionId,
      bound: true,
      operatorAvailable: true,
      enabled: Boolean(entry.enabled),
      present: [...entry.present],
      selectedPublic: [...entry.selectedPublic],
      customRaw: entry.customRaw,
      confirmed: Boolean(entry.confirmed),
      publicParticipants: [...entry.publicParticipants]
    };
  };

  return {
    get operatorAvailable() {
      return checkOperator();
    },

    getBoundSessionId() {
      return boundSessionId;
    },

    unbind() {
      boundSessionId = '';
      return snapshotOf(null);
    },

    bindSession(sessionId) {
      const id = String(sessionId || '').trim();
      if (!id) {
        boundSessionId = '';
        return snapshotOf(null);
      }
      const canOperate = checkOperator();
      boundSessionId = id;
      const entry = ensureEntry(id, { inheritStrict: true });
      if (canOperate && strictLatch && !entry.enabled) {
        // Never silently downgrade out of strict mode when switching sessions;
        // keep strict enabled with an unconfirmed public-only view.
        entry.enabled = true;
        entry.selectedPublic = [];
        entry.customRaw = '';
        entry.present = [];
        entry.confirmed = false;
      }
      if (canOperate) {
        strictLatch = Boolean(entry.enabled);
      }
      return snapshotOf(entry);
    },

    resetSession(sessionId) {
      const id = String(sessionId || '').trim();
      if (!id) return snapshotOf(null);
      const canOperate = checkOperator();
      const prev = bySession.get(id);
      if (canOperate && boundSessionId === id && prev) {
        strictLatch = Boolean(prev.enabled);
      }
      bySession.delete(id);
      if (boundSessionId === id) {
        const entry = ensureEntry(id, { inheritStrict: true });
        if (canOperate) {
          strictLatch = Boolean(entry.enabled);
        }
        return snapshotOf(entry);
      }
      return snapshotOf(bySession.get(boundSessionId) || null);
    },

    deleteSession(sessionId) {
      const id = String(sessionId || '').trim();
      if (!id) return;
      bySession.delete(id);
      if (boundSessionId === id) boundSessionId = '';
    },

    getState(expectedSessionId) {
      if (expectedSessionId !== undefined && String(expectedSessionId || '').trim() !== boundSessionId) {
        return null;
      }
      return snapshotOf(boundSessionId ? bySession.get(boundSessionId) || null : null);
    },

    setEnabled(enabled, expectedSessionId = boundSessionId) {
      if (!checkOperator()) return snapshotOf(null);
      const id = String(expectedSessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = ensureEntry(id, { inheritStrict: false });
      entry.enabled = Boolean(enabled);
      strictLatch = entry.enabled;
      return snapshotOf(entry);
    },

    setPublicParticipants(sessionId, participants) {
      const id = String(sessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = ensureEntry(id, { inheritStrict: true });
      const normalized = normalizePresent(participants);
      entry.publicParticipants = normalized;
      const allowed = new Set(normalized);
      entry.selectedPublic = entry.selectedPublic.filter(name => allowed.has(name));
      recomputePresent(entry);
      return snapshotOf(entry);
    },

    togglePublicParticipant(name, checked, expectedSessionId = boundSessionId) {
      if (!checkOperator()) return snapshotOf(null);
      const id = String(expectedSessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = ensureEntry(id, { inheritStrict: false });
      const clean = String(name || '').trim();
      if (!clean || !entry.publicParticipants.includes(clean)) return snapshotOf(entry);
      const next = new Set(entry.selectedPublic);
      if (checked) next.add(clean);
      else next.delete(clean);
      entry.selectedPublic = [...next];
      entry.confirmed = true;
      recomputePresent(entry);
      return snapshotOf(entry);
    },

    setCustomInput(raw, expectedSessionId = boundSessionId) {
      if (!checkOperator()) return snapshotOf(null);
      const id = String(expectedSessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = ensureEntry(id, { inheritStrict: false });
      entry.customRaw = String(raw ?? '');
      entry.confirmed = true;
      recomputePresent(entry);
      return snapshotOf(entry);
    },

    clearPresent(expectedSessionId = boundSessionId) {
      if (!checkOperator()) return snapshotOf(null);
      const id = String(expectedSessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = ensureEntry(id, { inheritStrict: false });
      entry.selectedPublic = [];
      entry.customRaw = '';
      entry.present = [];
      entry.confirmed = true;
      return snapshotOf(entry);
    },

    collectPresent(expectedSessionId) {
      if (!checkOperator()) return [];
      const id = String(expectedSessionId || '').trim();
      if (!id || id !== boundSessionId) return null;
      const entry = bySession.get(id);
      if (!entry) return [];
      return [...entry.present];
    },

    // Resolves the strictView payload fields for a specific session send or
    // regenerate attempt. Re-verifies operator availability at request time
    // and fails closed if the bound session does not match or privileges were revoked.
    resolveTurnView(expectedSessionId) {
      const id = String(expectedSessionId || '').trim();
      if (!id) return { ok: false, reason: 'missing_session', strictView: false, present: [] };
      const entry = bySession.get(id);
      const canOperate = checkOperator();
      if (!canOperate) {
        if (entry?.enabled || strictLatch) {
          return { ok: false, reason: 'operator_unavailable', strictView: false, present: [] };
        }
        return { ok: true, strictView: false, present: [] };
      }
      if (id !== boundSessionId) {
        return { ok: false, reason: 'session_mismatch', strictView: false, present: [] };
      }
      if (!entry || !entry.enabled) {
        return { ok: true, strictView: false, present: [] };
      }
      return {
        ok: true,
        strictView: true,
        present: entry.confirmed ? [...entry.present] : [],
        confirmed: Boolean(entry.confirmed)
      };
    }
  };
}
