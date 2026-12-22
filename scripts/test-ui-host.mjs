// Directed contract tests for the UI host and theme registry. Runs with
// `node scripts/test-ui-host.mjs` in an isolated in-memory DOM; no browser.
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import path from 'node:path';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const load = name => import(pathToFileURL(path.join(root, name)).href);

function makeEvent(type, target, extra = {}) {
  return {
    type, target, defaultPrevented: false, propagationStopped: false,
    preventDefault() { this.defaultPrevented = true; },
    stopPropagation() { this.propagationStopped = true; },
    ...extra
  };
}
function makeClassList() {
  const set = new Set();
  return {
    add(...names) { names.forEach(n => set.add(n)); },
    remove(...names) { names.forEach(n => set.delete(n)); },
    toggle(name, force) {
      const on = force === undefined ? !set.has(name) : !!force;
      if (on) set.add(name); else set.delete(name);
      return on;
    },
    contains(name) { return set.has(name); },
    [Symbol.iterator]() { return set[Symbol.iterator](); }
  };
}
class FakeElement {
  constructor(tag, id = '', owner = null) {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.ownerDocument = owner;
    this.dataset = {};
    this.style = {
      setProperty(k, v) { this[k] = v; },
      removeProperty(k) { delete this[k]; },
      getPropertyValue(k) { return this[k] || ''; }
    };
    this.classList = makeClassList();
    this.attrs = new Map();
    this.children = [];
    this.parentElement = null;
    this.listeners = new Map();
    this.hidden = false;
    this.disabled = false;
    this.open = false;
    this.value = '';
    this.placeholder = '';
    this.title = '';
    this.textContent = '';
    this.offsetWidth = 100;
    this.offsetHeight = 40;
    this.scrollTop = 0;
    this.scrollHeight = 100;
    this.clientHeight = 100;
    this.animationCalls = [];
  }
  get firstElementChild() { return this.children[0] || null; }
  get valueAsNumber() { return Number(this.value); }
  addEventListener(type, handler, options) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(handler);
  }
  removeEventListener(type, handler) {
    this.listeners.get(type)?.delete(handler);
  }
  listenerCount(type) {
    if (type) return this.listeners.get(type)?.size || 0;
    let n = 0;
    for (const set of this.listeners.values()) n += set.size;
    return n;
  }
  dispatchEvent(event) {
    const eventObj = typeof event === 'string' ? makeEvent(event, this) : event;
    for (const handler of [...(this.listeners.get(eventObj.type) || [])]) handler.call(this, eventObj);
    return !eventObj.defaultPrevented;
  }
  click() { this.dispatchEvent(makeEvent('click', this)); }
  appendChild(child) { return this.appendChildNode(child); }
  appendChildNode(child) {
    child.parentElement = this;
    this.children.push(child);
    return child;
  }
  append(...nodes) { nodes.forEach(node => this.appendChildNode(node)); }
  replaceChildren(...nodes) {
    for (const child of this.children) child.parentElement = null;
    this.children = [];
    this.append(...nodes);
  }
  remove() {
    if (!this.parentElement) return;
    const list = this.parentElement.children;
    const index = list.indexOf(this);
    if (index >= 0) list.splice(index, 1);
    this.parentElement = null;
  }
  contains(node) { return node === this || this.children.some(child => child.contains(node)); }
  setAttribute(name, value) { this.attrs.set(name, String(value)); }
  getAttribute(name) { return this.attrs.get(name) ?? null; }
  removeAttribute(name) { this.attrs.delete(name); }
  focus() {
    if (this.ownerDocument) this.ownerDocument.activeElement = this;
    this.focused = true;
  }
  matches(selector) {
    return (selector === ':popover-open' && !!this._popoverOpen) ||
      (selector === 'dialog[open]' && this.tagName === 'DIALOG' && this.open) ||
      (selector === ':not([hidden])' && !this.hidden);
  }
  querySelector(selector) {
    if (selector === 'span' || selector === 'img') {
      return this.children.find(child => child.tagName === selector.toUpperCase()) || null;
    }
    if (selector === '[data-sky]' || selector === 'button') {
      return this.children.find(child => child.tagName === 'BUTTON') || null;
    }
    return null;
  }
  querySelectorAll(selector) {
    if (selector === '[data-style]') {
      return this.children.filter(child => child.dataset.style !== undefined);
    }
    if (selector === 'button') {
      return this.children.filter(child => child.tagName === 'BUTTON');
    }
    return [];
  }
  closest(selector) {
    let node = this;
    while (node) {
      if (node.matches && node.matches(selector)) return node;
      node = node.parentElement;
    }
    return null;
  }
  showModal() { this.open = true; }
  showPopover() { this._popoverOpen = true; this.dispatchEvent('toggle'); }
  hidePopover() { this._popoverOpen = false; this.dispatchEvent('toggle'); }
  close() {
    if (!this.open) return;
    this.open = false;
    this.dispatchEvent('close');
  }
  animate(...args) { this.animationCalls.push(args); return { finished: Promise.resolve(), cancel() {} }; }
  getAnimations() { return []; }
  getBoundingClientRect() { return { left: 0, right: 200, top: 0, bottom: 40, width: 200, height: 40 }; }
}

class FakeDocument {
  constructor() {
    this.elements = new Map();
    this.listeners = new Map();
    this.activeElement = null;
    this.body = new FakeElement('body', '', this);
    this.readyState = 'complete';
  }
  createElement(tag) { return new FakeElement(tag, '', this); }
  getElementById(id) { return this.elements.get(id) || null; }
  ensure(id, tag = 'div') {
    if (!this.elements.has(id)) this.elements.set(id, new FakeElement(tag, id, this));
    return this.elements.get(id);
  }
  addEventListener(type, handler) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(handler);
  }
  removeEventListener(type, handler) { this.listeners.get(type)?.delete(handler); }
  listenerCount(type) { return this.listeners.get(type)?.size || 0; }
  querySelector(selector) {
    if (selector === '.ink-leader') return null;
    return null;
  }
}

function makeApp({ extraStyles = [] } = {}) {
  const document = new FakeDocument();
  const shell = document.ensure('appShell');
  const dialogIds = new Set(['skyLobby', 'inkMenu']);
  const inputIds = new Set(['composerInput']);
  const ids = [
    'appearancePanel', 'btnAppearance', 'composerInput', 'appearanceLabel', 'btnThemeToggle',
    'sceneNav', 'sceneMode', 'sceneArt', 'skyReply', 'scenePrev', 'sceneNext', 'sceneLast',
    'scenePosition', 'storyCharacterPortrait', 'btnToggleLeft', 'composerImagesStrip',
    'storySessionName', 'storyMasthead', 'inkMenu', 'inkChoices', 'inkResume', 'inkCut',
    'inkHint', 'inkBack', 'btnInkMenu', 'skyLobby', 'skyFocus', 'skyQuote', 'skyTransition',
    'skyClock', 'cardLibraryModal', 'settingsModal', 'skyUser', 'skyCards', 'skySaves',
    'skyStart', 'skyRecent', 'btnSkyLobby', 'tapeSeek', 'tapePrev', 'tapeNext', 'tapeLatest',
    'tapeFold', 'tapePosition', 'tapeTotal', 'btnNewScratch', 'btnOpenLibrary', 'btnOpenSettings',
    'scriptHostFrame', 'startupStatus'
  ];
  for (const id of ids) {
    const element = document.ensure(id, dialogIds.has(id) ? 'dialog' : inputIds.has(id) ? 'input' : 'div');
    if (id === 'cardLibraryModal' || id === 'settingsModal') element.hidden = true;
  }
  const panel = document.ensure('appearancePanel');
  for (const style of ['dark', 'light', 'cassette', 'crimson', 'sky', ...extraStyles]) {
    const option = document.createElement('button');
    option.dataset.style = style;
    panel.appendChild(option);
  }
  const inkChoices = document.ensure('inkChoices');
  for (const action of ['btnOpenLibrary', 'btnOpenSettings']) {
    const choice = document.createElement('button');
    choice.dataset.action = action;
    choice.dataset.hint = action;
    const span = document.createElement('span');
    span.textContent = action;
    choice.appendChild(span);
    inkChoices.appendChild(choice);
  }
  const cut = document.ensure('inkCut');
  cut.appendChild(document.createElement('span'));
  const skyStart = document.ensure('skyStart');
  const skySpan = document.createElement('span');
  skyStart.appendChild(skySpan);

  const viewport = new FakeElement('div', 'messageViewport', document);
  const list = new FakeElement('div', 'messageList', document);
  const turns = [{ id: 't1' }, { id: 't2' }, { id: 't3' }, { id: 't4' }, { id: 't5' }];
  const history = {
    viewport, list, rows: new Map(), heights: new Map(),
    prefix: turns.map((_, i) => i * 100), stickToBottom: true,
    scrollCalls: [], renderCalls: 0, bottomCalls: 0,
    getTurns: () => turns,
    indexAt(offset) { return Math.max(0, Math.min(turns.length - 1, Math.floor(offset / 100))); },
    scrollOffset() { return viewport.scrollTop; },
    scrollToIndex(index, options) { this.scrollCalls.push({ index, options }); viewport.scrollTop = this.prefix[index] || 0; },
    bottom() { this.bottomCalls++; viewport.scrollTop = Math.max(0, viewport.scrollHeight - viewport.clientHeight); },
    render() { this.renderCalls++; },
    reset() {}, rebuildPrefix() {}, updateExtent() {}, disposeRow() {}, clearRows() {}, schedule() {},
    rows: new Map()
  };
  return { document, shell, history, viewport, list };
}

function installGlobals(document, stored = {}) {
  const store = new Map(Object.entries(stored));
  const localStorage = {
    getItem: key => (store.has(key) ? store.get(key) : null),
    setItem: (key, value) => { store.set(key, String(value)); },
    removeItem: key => { store.delete(key); },
    clear: () => store.clear(),
    snapshot: () => Object.fromEntries(store)
  };
  const window = new FakeElement('window', 'window', null);
  window.history = {
    state: { test: true },
    calls: [],
    replaceState(state, title, url) {
      this.state = state;
      this.calls.push(url);
      const index = String(url).indexOf('#');
      globalThis.location.hash = index >= 0 ? String(url).slice(index) : '';
    }
  };
  const location = { hash: '', pathname: '/', search: '' };
  const reduced = { matches: false, addEventListener() {}, removeEventListener() {} };
  const pending = new Map();
  const cancelled = new Set();
  let seq = 0;
  let intervalSeq = 0;
  const intervals = new Map();
  globalThis.document = document;
  globalThis.window = window;
  globalThis.location = location;
  globalThis.localStorage = localStorage;
  globalThis.matchMedia = () => reduced;
  globalThis.innerWidth = 1000;
  globalThis.innerHeight = 800;
  globalThis.requestAnimationFrame = cb => {
    const id = ++seq;
    pending.set(id, cb);
    return id;
  };
  globalThis.cancelAnimationFrame = id => { pending.delete(id); cancelled.add(id); };
  globalThis.setInterval = cb => { const id = ++intervalSeq; intervals.set(id, cb); return id; };
  globalThis.clearInterval = id => { intervals.delete(id); };
  globalThis.ResizeObserver = class { observe() {} disconnect() {} };
  globalThis.MutationObserver = class { observe() {} disconnect() {} };
  function flushRaf() {
    let guard = 0;
    while (pending.size && guard++ < 50) {
      const batch = [...pending.entries()];
      pending.clear();
      for (const [id, cb] of batch) {
        if (cancelled.has(id)) { cancelled.delete(id); continue; }
        cb(16);
      }
    }
  }
  return { localStorage, window, location, flushRaf, intervals,
    hash(value) { location.hash = value; window.dispatchEvent(makeEvent('hashchange', window)); flushRaf(); },
    resize() { window.dispatchEvent(makeEvent('resize', window)); flushRaf(); }
  };
}

function makeUI() {
  const notifications = [];
  const subscriptions = [];
  const ui = {
    notifications,
    subscriptions,
    notify(text) { notifications.push(text); },
    on(type, handler) {
      const entry = { type, handler };
      subscriptions.push(entry);
      return () => {
        const index = subscriptions.indexOf(entry);
        if (index >= 0) subscriptions.splice(index, 1);
      };
    },
    snapshot() { return { player: 'P', active: null, cards: 2, saves: 1 }; }
  };
  return ui;
}

function clickOption(app, style) {
  const option = app.document.ensure('appearancePanel').children.find(child => child.dataset.style === style);
  assert.ok(option, `missing option ${style}`);
  option.click();
}

async function testRegistry() {
  const { createUIRegistry, createResourceScope, UI_THEME_API_VERSION } = await load('ui-registry.js');
  assert.equal(UI_THEME_API_VERSION, 1);
  const registry = createUIRegistry();
  const events = [];
  const unwatch = registry.subscribe(event => events.push(event.type + ':' + event.id));
  const theme = { id: 'demo', label: '演示', placeholder: '写…', apiVersion: 1, mount() { return {}; } };
  const remove = registry.register(theme);
  assert.equal(registry.has('demo'), true);
  assert.equal(registry.get('demo').label, '演示');
  assert.equal(registry.list().length, 1);
  assert.deepEqual(events, ['register:demo']);
  assert.throws(() => registry.register(theme), /已注册/);
  assert.throws(() => registry.register({ ...theme, id: 'dark' }), /冲突/);
  assert.throws(() => registry.register({ ...theme, id: 'old', apiVersion: 0 }), /版本/);
  assert.throws(() => registry.register({ ...theme, id: 'nofn', mount: null }), /mount/);
  assert.throws(() => registry.register({ id: 'badlabel', apiVersion: 1, mount() {}, label: 3 }), /label/);
  assert.equal(registry.unregister('missing'), false);
  remove();
  assert.equal(registry.has('demo'), false);
  assert.deepEqual(events, ['register:demo', 'unregister:demo']);
  remove();
  assert.equal(registry.size, 0);
  registry.subscribe(() => { throw new Error('watcher boom'); });
  const ok = registry.register({ ...theme, id: 'ok' });
  assert.equal(registry.has('ok'), true);
  ok();
  unwatch();

  const log = [];
  const scope = createResourceScope();
  scope.add(() => log.push('first'));
  const removeSecond = scope.add(() => log.push('second'));
  scope.listen({ addEventListener() {}, removeEventListener() { log.push('unlisten'); } }, 'x', () => {});
  removeSecond();
  scope.dispose();
  scope.dispose();
  scope.add(() => log.push('late'));
  assert.deepEqual(log, ['second', 'unlisten', 'first', 'late']);
  console.log('PASS ui-registry validation, unregister, watcher isolation and resource scope');
}

async function makeHost({ stored = {}, extraStyles = [] } = {}) {
  const app = makeApp({ extraStyles });
  const env = installGlobals(app.document, stored);
  app.flushRaf = env.flushRaf;
  app.viewport.scrollHeight = 500;
  const ui = makeUI();
  const status = { value: { player: 'P', active: null, cards: 2, saves: 1 } };
  const jumps = [];
  const host = (await load('ui-host.js')).setupUIHost(app.shell, {
    history: app.history,
    jumpToFloor: floor => jumps.push(floor),
    status: () => status.value,
    ui: { ...ui, run: id => app.document.ensure(id).click() }
  });
  env.flushRaf();
  return { app, env, ui, status, jumps, host };
}

function option(app, style) {
  const found = app.document.ensure('appearancePanel').children.find(child => child.dataset.style === style);
  assert.ok(found, `missing appearance option ${style}`);
  return found;
}
function clickStyle(app, style) {
  option(app, style).click();
  app.flushRaf();
}

async function testAppearanceAndSwitching() {
  const { app, env, host } = await makeHost();
  const { document, shell } = app;
  const panel = document.ensure('appearancePanel');
  const label = document.ensure('appearanceLabel');
  const composer = document.ensure('composerInput');
  const inkMenu = document.ensure('inkMenu');
  host.sync('s1', false);

  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(host.isClassic(), true);
  assert.equal(host.isReading(), false);
  assert.equal(label.textContent, '外观');
  assert.equal(option(app, 'dark').getAttribute('aria-pressed'), 'true');
  assert.equal(env.window.listenerCount('hashchange'), 1);

  document.ensure('btnThemeToggle').click();
  assert.equal(shell.dataset.theme, 'light');
  assert.deepEqual(
    { theme: env.localStorage.getItem('pi-tavern-theme'), style: env.localStorage.getItem('pi-tavern-style') },
    { theme: 'light', style: 'light' }
  );
  document.ensure('btnThemeToggle').click();
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(env.localStorage.getItem('pi-tavern-theme'), 'dark');

  panel.showPopover();
  const trigger = document.ensure('btnAppearance');
  option(app, 'crimson').click();
  env.flushRaf();
  assert.equal(panel.matches(':popover-open'), false);
  assert.equal(trigger.focused, true, 'appearance trigger regains focus before the theme menu');
  assert.equal(shell.dataset.theme, 'crimson');
  assert.equal(host.isClassic(), false);
  assert.equal(host.isReading(), true);
  assert.equal(label.textContent, '绯红剧场');
  assert.equal(composer.placeholder, '写下你的行动…');
  assert.equal(env.localStorage.getItem('pi-tavern-style'), 'crimson');
  assert.equal(inkMenu.open, true, 'choosing crimson reveals its menu');
  assert.equal(app.document.ensure('inkChoices').children[0].classList.contains('is-current'), true);

  // Same-theme press must reopen without remounting or duplicating listeners.
  document.ensure('inkBack').click();
  assert.equal(inkMenu.open, false);
  const documentKeydowns = document.listenerCount('keydown');
  const dialogKeydowns = inkMenu.listenerCount('keydown');
  const windowHash = env.window.listenerCount('hashchange');
  assert.equal(option(app, 'crimson').getAttribute('aria-pressed'), 'true');
  clickStyle(app, 'crimson');
  assert.equal(inkMenu.open, true);
  assert.equal(document.listenerCount('keydown'), documentKeydowns);
  assert.equal(inkMenu.listenerCount('keydown'), dialogKeydowns);
  assert.equal(env.window.listenerCount('hashchange'), windowHash);
  assert.equal(shell.dataset.theme, 'crimson');

  host.sync('s1', true);
  assert.equal(shell.classList.contains('ink-writing'), true);
  assert.equal(shell.classList.contains('scene-busy'), true);
  assert.equal(document.ensure('storyMasthead').animationCalls.length, 1);

  // Switching deactivates crimson and restores its frame state.
  clickStyle(app, 'cassette');
  assert.equal(shell.dataset.theme, 'cassette');
  assert.equal(host.isClassic(), false);
  assert.equal(host.isReading(), false);
  assert.equal(inkMenu.open, false);
  assert.equal(shell.classList.contains('ink-writing'), false);
  assert.equal(label.textContent, '磁带未来主义');
  assert.equal(composer.placeholder, '输入消息…   Shift + Enter 换行');
  assert.equal(shell.classList.contains('tape-recording'), true, 'late activation replays sending state');
  assert.equal(document.ensure('tapeFold').disabled, true);
  assert.deepEqual(
    {
      theme: env.localStorage.getItem('pi-tavern-theme'),
      style: env.localStorage.getItem('pi-tavern-style'),
      cassette: env.localStorage.getItem('pi-tavern-cassette')
    },
    { theme: 'dark', style: 'cassette', cassette: 'true' }
  );

  host.sync('s1', false);
  assert.equal(shell.classList.contains('tape-recording'), false);
  assert.equal(document.ensure('tapeFold').disabled, false);

  // A second press on the cassette deck returns to the previous classic choice.
  clickStyle(app, 'cassette');
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(host.isClassic(), true);
  assert.equal(label.textContent, '外观');
  assert.equal(shell.classList.contains('tape-recording'), false);
  assert.equal(shell.classList.contains('ink-writing'), false);
  assert.equal(shell.classList.contains('in-scene'), false);

  document.ensure('btnThemeToggle').click();
  assert.equal(shell.dataset.theme, 'light');
  clickStyle(app, 'cassette');
  assert.equal(shell.dataset.theme, 'cassette');
  clickStyle(app, 'cassette');
  assert.equal(shell.dataset.theme, 'light', 'classic light/dark survives theme round trips');
  assert.equal(env.localStorage.getItem('pi-tavern-theme'), 'light');
  console.log('PASS appearance switching, repeat press, classic preference and cleanup');
}

async function testReadingSyncAndHash() {
  const { app, env, host, status } = await makeHost();
  const { document, shell, history, viewport } = app;
  const inkMenu = document.ensure('inkMenu');
  const skyLobby = document.ensure('skyLobby');
  const tapePosition = document.ensure('tapePosition');
  const tapeSeek = document.ensure('tapeSeek');
  host.sync('s1', false);

  clickStyle(app, 'cassette');
  assert.equal(host.jump(2), true);
  assert.deepEqual(history.scrollCalls.at(-1), { index: 2, options: { alignStart: true } });
  assert.equal(tapePosition.textContent, '003');
  assert.equal(tapeSeek.value, 3);
  assert.equal(tapeSeek.max, 5);
  assert.equal(tapeSeek.getAttribute('aria-valuetext'), '第 3 楼，共 5 楼');
  const callsBefore = history.scrollCalls.length;
  assert.equal(host.jump(-1), false);
  assert.equal(host.jump(5), false);
  assert.equal(host.jump(1.5), false);
  assert.equal(history.scrollCalls.length, callsBefore);

  clickStyle(app, 'dark');
  assert.equal(host.jump(1), true);
  assert.deepEqual(history.scrollCalls.at(-1), { index: 1, options: { alignStart: false } });

  clickStyle(app, 'sky');
  assert.equal(shell.dataset.theme, 'sky');
  assert.equal(skyLobby.open, true);
  assert.equal(host.isReading(), true);
  assert.equal(shell.classList.contains('in-scene'), true);
  assert.equal(document.ensure('appearanceLabel').textContent, '晴空通信');
  assert.equal(document.ensure('composerInput').placeholder, '输入回复…');
  assert.equal(document.ensure('skyUser').textContent, 'P');
  assert.equal(document.ensure('skyCards').textContent, 2);
  assert.equal(document.ensure('skySaves').textContent, 1);
  assert.equal(document.ensure('skyStart').children[0].textContent, '开始故事');
  assert.equal(document.ensure('skyRecent').textContent, '选择一张角色卡');
  assert.equal(document.ensure('sceneMode').textContent, '通讯记录');
  skyLobby.close();
  host.ready(true);
  assert.equal(skyLobby.open, true, 'sky lobby opens even with an active story');

  skyLobby.close();
  const scrollsBeforeJump = history.scrollCalls.length;
  const rendersBeforeJump = history.renderCalls;
  assert.equal(host.jump(3), true);
  env.flushRaf();
  assert.equal(history.scrollCalls.length, scrollsBeforeJump, 'reading jump stays in scenes');
  assert.equal(viewport.scrollTop, 300);
  assert.ok(history.renderCalls > rendersBeforeJump);
  assert.equal(document.ensure('scenePosition').value, '04 / 05');

  clickStyle(app, 'crimson');
  assert.equal(skyLobby.open, false);
  assert.equal(shell.dataset.theme, 'crimson');
  assert.equal(host.isReading(), true);
  assert.equal(document.ensure('sceneMode').textContent, '全部记录');
  document.ensure('inkBack').click();
  host.ready(true);
  assert.equal(inkMenu.open, false, 'crimson menu stays closed when a story is active');
  host.ready(false);
  assert.equal(inkMenu.open, true, 'crimson menu is the first-run screen');
  document.ensure('inkBack').click();

  // backFrom only returns when the action was launched from this menu.
  document.ensure('inkChoices').children[0].click();
  assert.equal(inkMenu.open, false);
  host.backFrom('btnOpenLibrary', true);
  env.flushRaf();
  assert.equal(inkMenu.open, false, 'entering a story skips the menu');
  document.ensure('inkChoices').children[0].click();
  host.backFrom('btnOpenSettings', false);
  env.flushRaf();
  assert.equal(inkMenu.open, false, 'unrelated close does not reopen the menu');
  document.ensure('inkChoices').children[0].click();
  host.backFrom('btnOpenLibrary', false);
  env.flushRaf();
  assert.equal(inkMenu.open, true);

  // Hash previews switch appearance without overwriting the saved choice.
  const saved = env.localStorage.snapshot();
  env.hash('#sky');
  assert.equal(shell.dataset.theme, 'sky');
  assert.equal(skyLobby.open, true);
  assert.deepEqual(env.localStorage.snapshot(), saved);
  skyLobby.close();
  status.value = { player: 'P', active: { id: 's1', title: '夜航' }, cards: 2, saves: 1 };
  env.hash('#crimson');
  assert.equal(shell.dataset.theme, 'crimson');
  assert.equal(inkMenu.open, false, 'preview with active story does not force crimson menu');
  env.hash('#sky');
  assert.equal(skyLobby.open, true);
  assert.equal(document.ensure('skyStart').children[0].textContent, '继续故事');
  assert.equal(document.ensure('skyRecent').textContent, '夜航');
  clickStyle(app, 'dark');
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(env.location.hash, '', 'explicit choice clears a preview hash');
  assert.ok(env.window.history.calls.includes('/'));
  assert.equal(env.localStorage.getItem('pi-tavern-style'), 'dark');
  env.hash('#unknown');
  assert.equal(shell.dataset.theme, 'dark');
  console.log('PASS reading sync, jump routing, menu return, ready() and hash previews');
}

async function testRegistrationAndFallback() {
  const { app, env, host, ui } = await makeHost({ extraStyles: ['demo', 'broken', 'badmount', 'syncfault'] });
  const { document, shell } = app;
  const log = [];
  let mounts = 0;
  let unsubscribeUI = null;
  host.registry.register({
    id: 'demo', label: '演示主题', placeholder: '演示…', apiVersion: 1,
    mount(ctx) {
      mounts++;
      assert.equal(ctx.shell, shell);
      assert.equal(ctx.history, app.history);
      assert.notEqual(ctx.ui, ui);
      assert.equal(ctx.ui.notify, ui.notify);
      assert.equal(ctx.ui.snapshot, ui.snapshot);
      unsubscribeUI = ctx.ui.on('demo-event', () => {});
      log.push('mount');
      return {
        activate() { log.push('activate'); },
        deactivate() { log.push('deactivate'); },
        dispose() { unsubscribeUI?.(); log.push('dispose'); },
        sync(id, sending) { log.push(`sync:${id}:${sending}`); },
        ready(hasActive) { log.push(`ready:${hasActive}`); },
        backFrom(action, enteringStory) { log.push(`back:${action}:${enteringStory}`); },
        open() { log.push('open'); },
        reset() { log.push('reset'); }
      };
    }
  });
  clickStyle(app, 'demo');
  assert.equal(shell.dataset.theme, 'demo');
  assert.equal(document.ensure('appearanceLabel').textContent, '演示主题');
  assert.equal(document.ensure('composerInput').placeholder, '演示…');
  assert.equal(option(app, 'demo').getAttribute('aria-pressed'), 'true');
  assert.equal(ui.subscriptions.length, 1);
  assert.deepEqual(log, ['mount', 'activate', 'sync:null:false', 'open']);

  host.sync('s2', true);
  assert.equal(shell.classList.contains('scene-busy'), true);
  log.push('marker');
  host.backFrom('btnOpenLibrary', true);
  host.ready(true);
  host.reset();
  assert.deepEqual(log.slice(log.indexOf('sync:s2:true')), [
    'sync:s2:true', 'marker', 'back:btnOpenLibrary:true', 'ready:true', 'reset'
  ]);

  // Re-entering an already mounted theme activates it again without remounting.
  clickStyle(app, 'dark');
  assert.ok(log.includes('deactivate'));
  clickStyle(app, 'demo');
  assert.equal(mounts, 1);
  assert.equal(log.filter(entry => entry === 'activate').length, 2);
  assert.equal(ui.subscriptions.length, 1);

  // Unregistering the active theme tears it down and falls back to classic.
  host.registry.unregister('demo');
  env.flushRaf();
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(host.isClassic(), true);
  assert.equal(document.ensure('appearanceLabel').textContent, '外观');
  assert.equal(ui.subscriptions.length, 0, 'theme disposes its ui subscriptions');
  assert.ok(log.indexOf('deactivate') < log.lastIndexOf('dispose'));
  assert.equal(option(app, 'demo').getAttribute('aria-pressed'), 'false');
  clickStyle(app, 'demo');
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(mounts, 1, 'unregistered theme is not mounted again');

  host.registry.register({
    id: 'broken', label: '崩溃主题', apiVersion: 1,
    mount() {
      return {
        activate() { log.push('broken:activate'); throw new Error('boom'); },
        deactivate() { log.push('broken:deactivate'); },
        dispose() { log.push('broken:dispose'); }
      };
    }
  });
  const notificationsBefore = ui.notifications.length;
  clickStyle(app, 'broken');
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(host.isClassic(), true);
  assert.equal(ui.notifications.length, notificationsBefore + 1);
  assert.match(ui.notifications.at(-1), /崩溃主题.*加载失败.*经典/);
  assert.equal(option(app, 'broken').getAttribute('aria-pressed'), 'false');
  assert.ok(log.includes('broken:activate'));
  assert.ok(log.indexOf('broken:deactivate') < log.indexOf('broken:dispose'));

  host.registry.register({
    id: 'badmount', label: '挂载失败', apiVersion: 1,
    mount() { throw new Error('nope'); }
  });
  const beforeBadMount = ui.notifications.length;
  clickStyle(app, 'badmount');
  assert.equal(shell.dataset.theme, 'dark');
  assert.equal(ui.notifications.length, beforeBadMount + 1);
  assert.match(ui.notifications.at(-1), /挂载失败.*加载失败.*经典/);
  assert.equal(option(app, 'badmount').getAttribute('aria-pressed'), 'false');
  assert.equal(host.isClassic(), true);
  console.log('PASS dynamic register/unregister, remount avoidance and classic fallback');
}

async function testDisposeAndFaultIsolation() {
  const { app, env, host } = await makeHost({ extraStyles: ['syncfault'] });
  const { document, shell } = app;
  host.registry.register({
    id: 'syncfault', label: '同步故障', apiVersion: 1,
    mount() {
      let calls = 0;
      return {
        activate() {},
        deactivate() {},
        dispose() {},
        sync() {
          calls++;
          if (calls > 1) throw new Error('sync exploded');
        }
      };
    }
  });
  clickStyle(app, 'syncfault');
  assert.equal(shell.dataset.theme, 'syncfault');
  assert.doesNotThrow(() => host.sync('s9', true));
  assert.equal(host.isClassic(), true);
  assert.equal(shell.classList.contains('scene-busy'), true);
  assert.doesNotThrow(() => host.reset());
  assert.doesNotThrow(() => host.backFrom('btnOpenLibrary', false));
  assert.doesNotThrow(() => host.ready(false));
  clickStyle(app, 'dark');
  assert.equal(shell.dataset.theme, 'dark');

  clickStyle(app, 'sky');
  const skyLobby = document.ensure('skyLobby');
  assert.equal(skyLobby.open, true);
  assert.ok(document.listenerCount('keydown') > 0);
  const beforeHashListeners = env.window.listenerCount('hashchange');
  assert.equal(beforeHashListeners, 1);
  host.dispose();
  env.flushRaf();
  assert.equal(skyLobby.open, false);
  assert.equal(env.window.listenerCount('hashchange'), 0);
  assert.equal(env.window.listenerCount('resize'), 0);
  assert.equal(document.listenerCount('keydown'), 0);
  assert.equal(shell.classList.contains('in-scene'), false);
  assert.equal(shell.classList.contains('scene-busy'), false);

  assert.doesNotThrow(() => host.dispose());
  assert.equal(host.jump(0), false);
  assert.doesNotThrow(() => host.sync('s9', false));
  assert.doesNotThrow(() => host.reset());
  assert.doesNotThrow(() => host.ready(false));
  assert.doesNotThrow(() => host.backFrom('btnOpenLibrary', false));
  option(app, 'crimson').click();
  assert.equal(shell.dataset.theme, 'sky', 'disposed host ignores further selection');
  console.log('PASS fault isolation and complete dispose cleanup');
}

await testRegistry();
await testAppearanceAndSwitching();
await testReadingSyncAndHash();
await testRegistrationAndFallback();
await testDisposeAndFaultIsolation();
console.log('all ui-host tests passed');

const { createWorkspaceUI } = await load('ui-actions.js');
const state = { id: 'a', generation: 1, ready: true };
const effects = [];
const bus = createWorkspaceUI(() => state, { save: value => effects.push(value) }, () => {});
const { command, on } = bus.ui;
assert.throws(() => command('constructor'), /未知/);
const retained = command('save');
retained('before');
const off = on('chat.streaming', s => {
  assert.ok(Object.isFrozen(s));
  effects.push('delta');
  state.generation += 2; // A -> B -> A
});
on('chat.streaming', () => effects.push('stale'));
on('chat.committed', () => effects.push('committed'));
bus.publish('chat.streaming');
assert.equal(retained('late'), false);
off();
bus.publish('chat.committed');
bus.dispose();
bus.publish('chat.committed');
assert.deepEqual(effects, ['before', 'delta', 'committed']);
console.log('PASS scoped command and listener rejection across navigation');
