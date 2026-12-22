// Internal UI v1: fixed actions, no arbitrary selector or bridge entrypoint.
// A retained command is a lease on one navigation, not just one session ID.
export function createWorkspaceUI(read, operations, notify) {
  const listeners = new Map();
  function snapshot() { return Object.freeze({ ...read() }); }
  function on(type, listener) {
    if (typeof listener !== 'function') throw new TypeError('需要事件处理函数');
    if (!listeners.has(type)) listeners.set(type, new Set());
    const group = listeners.get(type);
    group.add(listener);
    return () => { group.delete(listener); if (!group.size) listeners.delete(type); };
  }
  function publish(type) {
    if (!listeners.has(type)) return;
    const state = snapshot();
    if (!state.ready) return;
    for (const listener of [...listeners.get(type)]) {
      if (read().generation !== state.generation) break;
      try { listener(state); } catch { notify('界面更新失败，剧情仍保留'); }
    }
  }
  function command(name) {
    if (!Object.hasOwn(operations, name)) throw new RangeError('未知的界面操作');
    const lease = snapshot();
    return (...args) => {
      const now = read();
      if (now.generation !== lease.generation || now.id !== lease.id) return false;
      if (name !== 'sessions.open' && (!lease.ready || !now.ready)) return false;
      return operations[name](...args);
    };
  }
  const ui = Object.freeze({ snapshot, on, notify, command, run: (name, ...args) => command(name)(...args) });
  return { ui, publish, dispose: () => listeners.clear() };
}
