// Theme host: owns registration, activation, preference persistence, hash
// previews and cleanup so app.js and individual themes stay free of cross-theme
// branches. The host never rebuilds chat rows, cards, variables or story state.
import { createUIRegistry, createResourceScope } from './ui-registry.js';
import { cassetteTheme } from './cassette/cassette.js';
import { crimsonTheme } from './crimson/menu.js';
import { skyTheme } from './sky/lobby.js';
import { setupScenes } from './scenes/reader.js';
import { setupAppearance } from './appearance.js';

const CLASSIC = new Set(['dark', 'light']);
const STORAGE_THEME = 'pi-tavern-theme';
const STORAGE_STYLE = 'pi-tavern-style';
const STORAGE_CASSETTE = 'pi-tavern-cassette';
const HASH_PREVIEW = Object.freeze({ '#crimson': 'crimson', '#sky': 'sky' });

export function setupUIHost(shell, options = {}) {
  const {
    history: messageHistory,
    jumpToFloor,
    ui: parentUI,
    status: statusOption
  } = options;
  const registry = createUIRegistry();
  const scope = createResourceScope();
  const watchers = new Set();
  const controllers = new Map();
  const resources = new Map();
  let disposed = false;
  let activeStyle = 'dark';
  let classicStyle = 'dark';
  let initial = 'dark';
  let lastSync = { id: null, sending: false };

  const status = typeof statusOption === 'function'
    ? statusOption
    : () => {
      const snap = parentUI?.snapshot?.() || {};
      return { player: snap.player, active: snap.active, cards: snap.cards, saves: snap.saves };
    };
  const notify = text => {
    try { parentUI?.notify?.(text); } catch { /* Notification failures must not break fallback. */ }
  };

  try {
    if (localStorage.getItem(STORAGE_THEME) === 'light') classicStyle = 'light';
    initial = localStorage.getItem(STORAGE_STYLE) ||
      (localStorage.getItem(STORAGE_CASSETTE) === 'true' ? 'cassette' : classicStyle);
  } catch { /* A private window can still switch appearances. */ }

  const context = { shell, history: messageHistory, jumpToFloor, status, ui: parentUI };
  const preview = () => HASH_PREVIEW[(globalThis.location?.hash) || ''];

  function describe(style) {
    if (CLASSIC.has(style) || !registry.has(style)) return { label: '外观', placeholder: '' };
    const theme = registry.get(style);
    return { label: theme.label || style, placeholder: theme.placeholder || '' };
  }
  function getStyle() { return activeStyle; }
  function getClassic() { return classicStyle; }
  function notifyWatchers() {
    for (const watcher of [...watchers]) {
      try { watcher(activeStyle); } catch { /* One UI listener must not block switching. */ }
    }
  }

  function controllerFor(style) {
    if (disposed || CLASSIC.has(style) || !registry.has(style)) return null;
    if (controllers.has(style)) return controllers.get(style);
    try {
      const lifetime = createResourceScope();
      resources.set(style, lifetime);
      const ui = { ...parentUI, on: (name, listener) => lifetime.add(parentUI.on(name, listener)) };
      const controller = registry.get(style).mount({ ...context, ui, lifetime });
      if (!controller) throw new TypeError('界面缺少控制器');
      controllers.set(style, controller || null);
      return controllers.get(style);
    } catch (err) {
      disposeController(style);
      notify(`界面「${describe(style).label}」加载失败，已回到经典界面`);
      return null;
    }
  }

  function disposeController(style) {
    const controller = controllers.get(style);
    controllers.delete(style);
    resources.get(style)?.dispose();
    resources.delete(style);
    if (!controller) return;
    try { controller.deactivate?.(); } catch { /* Continue disposing the rest. */ }
    try { controller.dispose?.(); } catch { /* Dispose must be best-effort. */ }
  }

  function savePreference() {
    try {
      localStorage.setItem(STORAGE_THEME, classicStyle);
      localStorage.setItem(STORAGE_STYLE, activeStyle);
      localStorage.setItem(STORAGE_CASSETTE, String(activeStyle === 'cassette'));
    } catch { /* Retain the choice in this window. */ }
  }

  // Applies one appearance without recreating any story DOM. Switching away
  // deactivates and cleans up only the outgoing theme controller.
  function apply(requested, { save = false, reveal = false } = {}) {
    if (disposed) return activeStyle;
    let style = CLASSIC.has(requested) ? requested : registry.has(requested) ? requested : classicStyle;
    const anchor = style === activeStyle ? null : context.scenes.capture();
    let controller = controllerFor(style);
    if (!CLASSIC.has(style) && !controller) style = classicStyle;
    const previous = activeStyle;
    if (previous !== style) {
      const old = controllers.get(previous);
      try { old?.deactivate?.(); } catch { /* A broken outgoing theme must not block switch. */ }
    }
    if (CLASSIC.has(style)) classicStyle = style;
    activeStyle = style;
    shell.dataset.theme = style;
    try {
      if (!CLASSIC.has(style)) {
        controller = controllerFor(style);
        if (!controller) throw new Error(`theme ${style} did not mount`);
        if (previous !== style) controller.activate?.();
        controller.sync?.(lastSync.id, lastSync.sending);
      }
      context.scenes.syncTheme(anchor);
    } catch {
      // Activation failed: release its partial resources, leave every existing
      // DOM node and the story intact, and fall back to classic light/dark.
      disposeController(style);
      activeStyle = classicStyle;
      shell.dataset.theme = activeStyle;
      try { context.scenes.syncTheme(); } catch { /* The log stays where it is. */ }
      notify(`界面「${describe(style).label}」加载失败，已回到经典界面`);
    }
    notifyWatchers();
    if (save) {
      if (preview()) {
        try {
          window.history.replaceState(window.history.state, '', location.pathname + location.search);
        } catch { /* Preview links only rewrite when the browser allows it. */ }
      }
      savePreference();
    }
    if (reveal) {
      const current = controllers.get(activeStyle);
      try { current?.open?.(); } catch { recover(); }
    }
    return activeStyle;
  }

  context.scenes = setupScenes(shell, messageHistory);

  const unwatchRegistry = registry.subscribe(event => {
    if (disposed || event.type !== 'unregister' || !controllers.has(event.id)) return;
    const wasActive = activeStyle === event.id;
    disposeController(event.id);
    if (wasActive) apply(classicStyle, { save: false });
  });
  for (const theme of [cassetteTheme, crimsonTheme, skyTheme]) registry.register(theme);

  const facade = {
    getStyle,
    describe,
    getClassic,
    subscribe(watcher) {
      if (typeof watcher !== 'function') throw new TypeError('外观订阅者必须是函数');
      watchers.add(watcher);
      return () => watchers.delete(watcher);
    },
    select(style) {
      if (disposed) return;
      const repeat = registry.get(style)?.repeatToClassic;
      apply(repeat && activeStyle === style ? classicStyle : style, { save: true, reveal: true });
    },
    toggleClassic() {
      if (!disposed) apply(activeStyle === 'light' ? 'dark' : 'light', { save: true });
    }
  };
  const appearance = setupAppearance(shell, facade);

  scope.listen(window, 'hashchange', () => {
    const style = preview();
    if (!style || disposed) return;
    apply(style, { save: false });
    const current = controllers.get(activeStyle);
    try { current?.ready?.(!!status()?.active); } catch { recover(); }
  });
  apply(preview() || initial, { save: false });

  function sync(sessionId, sending) {
    if (disposed) return;
    lastSync = { id: sessionId, sending: !!sending };
    try { context.scenes.sync(sessionId, !!sending); } catch { /* Keep chat usable. */ }
    try { controllers.get(activeStyle)?.sync?.(sessionId, !!sending); } catch { recover(); }
  }
  function recover() {
    const broken = activeStyle;
    if (CLASSIC.has(broken)) return;
    apply(classicStyle, { save: true });
    disposeController(broken);
    notify('界面运行失败，已返回经典界面');
  }
  function reset() {
    if (disposed) return;
    try { controllers.get(activeStyle)?.reset?.(); } catch { recover(); }
    try { context.scenes.update(); } catch { recover(); }
  }
  function jump(index) {
    if (disposed) return false;
    const total = messageHistory.getTurns().length;
    if (!Number.isInteger(index) || index < 0 || index >= total) return false;
    if (context.scenes.active()) context.scenes.jump(index);
    else messageHistory.scrollToIndex(index, { alignStart: controllers.get(activeStyle)?.scrollAlign === 'start' });
    controllers.get(activeStyle)?.markFloor?.(index + 1);
    return true;
  }
  function backFrom(action, enteringStory = false) {
    if (disposed) return;
    try { controllers.get(activeStyle)?.backFrom?.(action, enteringStory); } catch { recover(); }
  }
  function ready(hasActive) {
    if (disposed) return;
    try { controllers.get(activeStyle)?.ready?.(!!hasActive); } catch { recover(); }
  }
  const isClassic = () => CLASSIC.has(activeStyle);
  const isReading = () => !disposed && context.scenes.active();

  function dispose() {
    if (disposed) return;
    disposed = true;
    try { unwatchRegistry(); } catch { /* Continue teardown. */ }
    for (const style of [...controllers.keys()]) disposeController(style);
    try { appearance.dispose(); } catch { /* Continue teardown. */ }
    try { context.scenes.dispose(); } catch { /* Continue teardown. */ }
    watchers.clear();
    scope.dispose();
  }

  return { backFrom, reset, sync, jump, isClassic, isReading, ready, dispose, registry };
}
