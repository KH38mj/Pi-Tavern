// Shared contract for appearance themes. Product code owns the DOM in
// index.html and the classic fallback; a theme contributes metadata and a
// mount function that returns a controller, never its own copy of the story.

export const UI_THEME_API_VERSION = 1;

const RESERVED_IDS = new Set(['classic', 'dark', 'light']);

// Collects listeners and other cleanups bound by one controller so switching
// themes or disposing the host cannot leave duplicate subscriptions behind.
export function createResourceScope() {
  const cleanups = [];
  let disposed = false;
  const add = cleanup => {
    if (disposed) {
      cleanup();
      return () => {};
    }
    cleanups.push(cleanup);
    return () => {
      const index = cleanups.indexOf(cleanup);
      if (index < 0) return;
      cleanups.splice(index, 1);
      cleanup();
    };
  };
  return {
    add,
    listen(target, type, handler, options) {
      target.addEventListener(type, handler, options);
      return add(() => target.removeEventListener(type, handler, options));
    },
    dispose() {
      if (disposed) return;
      disposed = true;
      for (const cleanup of cleanups.splice(0).reverse()) {
        try { cleanup(); } catch { /* Keep tearing down the remaining resources. */ }
      }
    }
  };
}

function validateTheme(theme) {
  if (!theme || typeof theme !== 'object') throw new TypeError('主题定义必须是对象');
  if (typeof theme.id !== 'string' || !theme.id.trim()) throw new TypeError('主题缺少 id');
  if (RESERVED_IDS.has(theme.id)) throw new RangeError(`主题 id 与经典界面冲突：${theme.id}`);
  if (theme.apiVersion !== UI_THEME_API_VERSION) {
    throw new RangeError(`主题 API 版本不兼容：需要 ${UI_THEME_API_VERSION}，收到 ${theme.apiVersion}`);
  }
  if (typeof theme.mount !== 'function') throw new TypeError(`主题 ${theme.id} 缺少 mount`);
  if (theme.label != null && typeof theme.label !== 'string') throw new TypeError(`主题 ${theme.id} 的 label 必须是字符串`);
  if (theme.placeholder != null && typeof theme.placeholder !== 'string') throw new TypeError(`主题 ${theme.id} 的 placeholder 必须是字符串`);
}

export function createUIRegistry() {
  const themes = new Map();
  const watchers = new Set();

  function emit(event) {
    for (const watcher of [...watchers]) {
      try { watcher(event); } catch { /* A panel failure must not block registration. */ }
    }
  }

  function unregister(id) {
    const theme = themes.get(id);
    if (!theme) return false;
    themes.delete(id);
    emit({ type: 'unregister', id, theme });
    return true;
  }

  return {
    apiVersion: UI_THEME_API_VERSION,
    register(theme) {
      validateTheme(theme);
      if (themes.has(theme.id)) throw new RangeError(`主题已注册：${theme.id}`);
      const descriptor = Object.freeze({ ...theme });
      themes.set(descriptor.id, descriptor);
      emit({ type: 'register', id: descriptor.id, theme: descriptor });
      return () => themes.get(descriptor.id) === descriptor && unregister(descriptor.id);
    },
    unregister,
    get(id) {
      return themes.get(id) || null;
    },
    has(id) {
      return themes.has(id);
    },
    list() {
      return [...themes.values()];
    },
    get size() {
      return themes.size;
    },
    subscribe(watcher) {
      if (typeof watcher !== 'function') throw new TypeError('订阅者必须是函数');
      watchers.add(watcher);
      return () => watchers.delete(watcher);
    }
  };
}
