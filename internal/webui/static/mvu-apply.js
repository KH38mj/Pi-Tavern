// Applies one parsed MVU command to data in place and derives legacy
// display_data / delta_data leaves. The exported function is self-contained so
// it can be injected through toString() into an iframe srcdoc; JSON deep copy,
// size limits and event dispatch stay in the outer host.
export function applyMvuCommand(data, command) {
  const MAX_INDEX = 10000;
  const MAX_DEPTH = 32;
  const own = (obj, key) => Object.prototype.hasOwnProperty.call(obj, key);
  const dangerous = key => key === '__proto__' || key === 'prototype' || key === 'constructor';
  const invalid = msg => { throw new Error('mvu-apply: invalid ' + msg); };
  const forbidden = msg => { throw new Error('mvu-apply: forbidden ' + msg); };

  const parsePath = raw => {
    if (typeof raw !== 'string') invalid('path');
    let text = raw.trim();
    if (text.indexOf('stat_data.') === 0) text = text.slice(10);
    if (!text || text === '$internal' || text.startsWith('$internal.') || text.startsWith('$internal[')) invalid('path');
    text = text.replace(/\[(\d+)\]/g, '.$1');
    if (/[[\]]/.test(text)) invalid('path bracket');
    const segs = text.split('.');
    if (segs.length > MAX_DEPTH) invalid('path depth');
    for (const seg of segs) {
      if (!seg || seg !== seg.trim()) invalid('path segment');
      if (dangerous(seg)) forbidden('path segment ' + seg);
      if (/^\d+$/.test(seg) && Number(seg) >= MAX_INDEX) invalid('array index too large');
    }
    return segs;
  };

  const validateValue = (value, seen, depth) => {
    if (depth > MAX_DEPTH) invalid('value depth');
    if (value === null) return;
    const kind = typeof value;
    if (kind === 'boolean' || kind === 'string') return;
    if (kind === 'number') {
      if (!Number.isFinite(value)) invalid('non-finite number');
      return;
    }
    if (kind !== 'object') invalid('value type ' + kind);
    if (seen.has(value)) invalid('cyclic value');
    seen.add(value);
    if (Array.isArray(value)) {
      if (value.length > MAX_INDEX) invalid('array too long');
      for (let i = 0; i < value.length; i++) {
        if (!own(value, i)) invalid('sparse array');
        validateValue(value[i], seen, depth + 1);
      }
    } else {
      const proto = Object.getPrototypeOf(value);
      if (proto !== Object.prototype && proto !== null) invalid('non-plain object');
      const keys = Object.keys(value);
      if (keys.length > MAX_INDEX) invalid('object too large');
      for (const key of keys) {
        if (dangerous(key)) forbidden('key ' + key);
        validateValue(value[key], seen, depth + 1);
      }
    }
    seen.delete(value);
  };

  const clone = value => {
    if (value === null || typeof value !== 'object') return value;
    if (Array.isArray(value)) return value.map(clone);
    const out = {};
    for (const key of Object.keys(value)) out[key] = clone(value[key]);
    return out;
  };
  const isPair = value => Array.isArray(value) && value.length === 2 &&
    typeof value[1] === 'string' && !Array.isArray(value[0]);
  const unwrap = value => isPair(value) ? value[0] : value;
  const fmt = value => {
    if (value === undefined) return 'undefined';
    if (typeof value === 'string') return value;
    if (value !== null && typeof value === 'object') return JSON.stringify(value);
    return String(value);
  };
  const arrayIndex = key => {
    if (typeof key === 'number') {
      if (!Number.isInteger(key) || key < 0 || key >= MAX_INDEX) invalid('array index ' + key);
      return key;
    }
    if (typeof key !== 'string' || !/^\d+$/.test(key)) invalid('array index ' + key);
    const idx = Number(key);
    if (idx >= MAX_INDEX) invalid('array index too large');
    return idx;
  };
  const checkMember = (container, key) => {
    if (dangerous(key)) forbidden('key ' + key);
    if (key in container && !own(container, key)) forbidden('non-own property ' + key);
    if (Array.isArray(container) && key === 'length') forbidden('array length');
  };
  const stepChild = (cur, key, create) => {
    if (Array.isArray(cur)) {
      const idx = arrayIndex(key);
      if (idx > cur.length) invalid('array index out of range');
      if (idx === cur.length) {
        if (!create) invalid('array index out of range');
        cur.push({});
      }
      return cur[idx];
    }
    if (!cur || typeof cur !== 'object') invalid('path parent not object');
    checkMember(cur, key);
    if (!own(cur, key)) {
      if (!create) invalid('missing path ' + key);
      cur[key] = {};
    }
    return cur[key];
  };
  const resolveParent = (root, segs, create) => {
    let cur = root;
    for (let i = 0; i < segs.length - 1; i++) {
      cur = stepChild(cur, segs[i], create);
      if (cur === null || typeof cur !== 'object') invalid('path parent not object');
    }
    return cur;
  };
  const resolveNode = (root, segs, create) => {
    let cur = root;
    for (const seg of segs) {
      cur = stepChild(cur, seg, create);
      if (cur === null || typeof cur !== 'object') invalid('path node not object');
    }
    return cur;
  };
  const leafSlot = (container, key) => {
    if (Array.isArray(container)) {
      if (key === 'length') forbidden('array length');
      const idx = arrayIndex(key);
      if (idx > container.length) invalid('array index out of range');
      return { idx, exists: idx < container.length, value: container[idx] };
    }
    if (!container || typeof container !== 'object') invalid('path parent not object');
    checkMember(container, key);
    return { exists: own(container, key), value: container[key] };
  };
  const writeLeaf = (container, key, value) => {
    if (Array.isArray(container)) {
      const idx = arrayIndex(key);
      if (idx > container.length) invalid('array index out of range');
      if (idx === container.length) container.push(value);
      else container[idx] = value;
      return;
    }
    checkMember(container, key);
    container[key] = value;
  };
  const putDerived = (root, segs, text) => {
    let cur = root;
    for (let i = 0; i < segs.length - 1; i++) {
      const key = segs[i];
      if (!cur || typeof cur !== 'object') invalid('derived parent');
      if (Array.isArray(cur)) {
        const idx = arrayIndex(key);
        while (cur.length <= idx) cur.push(null);
        if (!cur[idx] || typeof cur[idx] !== 'object') cur[idx] = /^\d+$/.test(segs[i + 1]) ? [] : {};
        cur = cur[idx];
      } else {
        if (dangerous(key)) forbidden('key ' + key);
        if (!own(cur, key) || !cur[key] || typeof cur[key] !== 'object') {
          cur[key] = /^\d+$/.test(segs[i + 1]) ? [] : {};
        }
        cur = cur[key];
      }
    }
    const last = segs[segs.length - 1];
    if (Array.isArray(cur)) {
      const idx = arrayIndex(last);
      while (cur.length <= idx) cur.push(null);
      cur[idx] = text;
    } else {
      if (dangerous(last)) forbidden('key ' + last);
      cur[last] = text;
    }
  };

  if (!data || typeof data !== 'object') invalid('data');
  const stat = data.stat_data;
  if (!stat || typeof stat !== 'object') invalid('data.stat_data');
  if (!data.display_data || typeof data.display_data !== 'object') data.display_data = {};
  if (!data.delta_data || typeof data.delta_data !== 'object') data.delta_data = {};
  const display = data.display_data;
  const delta = data.delta_data;
  if (!command || typeof command !== 'object') invalid('command');
  const type = command.type;
  const args = command.args;
  if (!Array.isArray(args) || typeof args[0] !== 'string') invalid('args');
  if (type !== 'set' && type !== 'add' && type !== 'assign' && type !== 'delete') invalid('command type ' + type);
  const reason = typeof command.reason === 'string' ? command.reason.trim() : '';
  const derive = (segs, oldValue, newValue) => {
    const text = fmt(oldValue) + '->' + fmt(newValue) + (reason ? ' (' + reason + ')' : ' ');
    putDerived(display, segs, text);
    putDerived(delta, segs, text);
    return { path: segs.join('.'), oldValue, newValue };
  };
  const storeScalar = (oldRaw, value) => {
    if (isPair(value)) return [value[0], value[1]];
    if (isPair(oldRaw)) return [value, oldRaw[1]];
    return clone(value);
  };
  const segs = parsePath(args[0]);

  if (type === 'set') {
    if (args.length !== 2 && args.length !== 3) invalid('set args');
    const value = args[args.length - 1];
    validateValue(value, new Set(), 0);
    const parent = resolveParent(stat, segs, true);
    const slot = leafSlot(parent, segs[segs.length - 1]);
    const oldRaw = slot.exists ? slot.value : undefined;
    const oldValue = unwrap(oldRaw);
    const stored = storeScalar(oldRaw, value);
    writeLeaf(parent, segs[segs.length - 1], stored);
    return derive(segs, oldValue, unwrap(stored));
  }

  if (type === 'add') {
    if (args.length !== 2) invalid('add args');
    const amount = args[1];
    if (typeof amount !== 'number' || !Number.isFinite(amount)) invalid('add amount');
    const parent = resolveParent(stat, segs, true);
    const slot = leafSlot(parent, segs[segs.length - 1]);
    const oldRaw = slot.exists ? slot.value : undefined;
    const oldValue = slot.exists ? unwrap(oldRaw) : 0;
    if (typeof oldValue !== 'number' || !Number.isFinite(oldValue)) invalid('add target');
    const nextValue = oldValue + amount;
    if (!Number.isFinite(nextValue)) invalid('add result');
    const stored = isPair(oldRaw) ? [nextValue, oldRaw[1]] : nextValue;
    writeLeaf(parent, segs[segs.length - 1], stored);
    return derive(segs, oldValue, nextValue);
  }

  if (type === 'assign') {
    if (args.length !== 2 && args.length !== 3) invalid('assign args');
    if (args.length === 3) {
      const keyArg = args[1];
      const value = args[2];
      validateValue(value, new Set(), 0);
      const node = resolveNode(stat, segs, true);
      if (Array.isArray(node)) {
        const idx = keyArg === '-' ? node.length : keyArg === -1 ? -1 : arrayIndex(keyArg);
        if (node.length >= MAX_INDEX) invalid('array too long');
        const oldValue = clone(node);
        node.splice(idx, 0, clone(value));
        const path = segs.join('.');
        const label = keyArg === '-' || idx === -1 ? 'tail' : idx;
        const text = `ASSIGNED ${JSON.stringify(value)} into '${path}' at index ${label} ` + (reason ? `(${reason})` : '');
        putDerived(display, segs, text);
        putDerived(delta, segs, text);
        return {path,oldValue,newValue:clone(node)};
      }
      if (typeof keyArg !== 'string') invalid('assign key');
      checkMember(node, keyArg);
      const oldRaw = own(node, keyArg) ? node[keyArg] : undefined;
      const oldValue = unwrap(oldRaw);
      const stored = storeScalar(oldRaw, value);
      node[keyArg] = stored;
      return derive(segs.concat(keyArg), oldValue, unwrap(stored));
    }
    const value = args[1];
    validateValue(value, new Set(), 0);
    const parent = resolveParent(stat, segs, true);
    const last = segs[segs.length - 1];
    const slot = leafSlot(parent, last);
    const oldRaw = slot.exists ? slot.value : undefined;
    if (Array.isArray(oldRaw)) {
      const oldCopy = clone(oldRaw);
      oldRaw.push(clone(value));
      return derive(segs, oldCopy, clone(oldRaw));
    }
    if (oldRaw && typeof oldRaw === 'object' && !Array.isArray(oldRaw) &&
        value && typeof value === 'object' && !Array.isArray(value)) {
      const keys = Object.keys(value);
      for (const key of keys) checkMember(oldRaw, key);
      const oldCopy = clone(oldRaw);
      for (const key of keys) oldRaw[key] = clone(value[key]);
      return derive(segs, oldCopy, clone(oldRaw));
    }
    const oldValue = unwrap(oldRaw);
    const stored = storeScalar(oldRaw, value);
    writeLeaf(parent, last, stored);
    return derive(segs, oldValue, unwrap(stored));
  }

  if (type === 'delete') {
    if (args.length !== 1 && args.length !== 2) invalid('delete args');
    if (args.length === 1) {
      const parent = resolveParent(stat, segs, false);
      const last = segs[segs.length - 1];
      const slot = leafSlot(parent, last);
      if (!slot.exists) invalid('missing path');
      const oldValue = unwrap(slot.value);
      if (Array.isArray(parent)) {
        // Upstream emits the container change, but skips the two display maps.
        const previous = clone(parent);
        parent.splice(slot.idx, 1);
        return { path:segs.slice(0,-1).join('.'),oldValue:previous,newValue:clone(parent) };
      }
      delete parent[last];
      return derive(segs, oldValue, undefined);
    }
    const node = resolveNode(stat, segs, false);
    const keyArg = args[1];
    if (Array.isArray(node)) {
      const idx = arrayIndex(keyArg);
      if (idx >= node.length) invalid('array index out of range');
      const oldValue = unwrap(node[idx]);
      node.splice(idx, 1);
      return derive(segs.concat(String(idx)), oldValue, undefined);
    }
    if (typeof keyArg !== 'string') invalid('delete key');
    checkMember(node, keyArg);
    if (!own(node, keyArg)) invalid('missing property');
    const oldValue = unwrap(node[keyArg]);
    delete node[keyArg];
    return derive(segs.concat(keyArg), oldValue, undefined);
  }
  invalid('command');
}
