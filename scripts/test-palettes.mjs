// Directed frontend contract tests for THEME-1 v1 palette packs. Runs against
// an in-memory DOM and a fake endpoint with strict JSON checks; no browser or
// server is required (`node scripts/test-palettes.mjs`).
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import path from 'node:path';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { setupPalettes } = await import(pathToFileURL(path.join(root, 'palettes.js')).href);

class FakeElement {
  constructor(tag, id = '', owner = null) {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.ownerDocument = owner;
    this.dataset = {};
    this.style = {
      map: {},
      setProperty(k, v) { this.map[k] = v; },
      removeProperty(k) { delete this.map[k]; },
      getPropertyValue(k) { return this.map[k] || ''; }
    };
    this.attrs = new Map();
    this.children = [];
    this.parentElement = null;
    this.listeners = new Map();
    this.hidden = false;
    this.disabled = false;
    this.open = false;
    this.textContent = '';
    this.files = [];
  }
  addEventListener(type, handler) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(handler);
  }
  removeEventListener(type, handler) { this.listeners.get(type)?.delete(handler); }
  dispatchEvent(type) {
    for (const handler of [...(this.listeners.get(type) || [])]) handler.call(this, { type, target: this });
  }
  click() { this.dispatchEvent('click'); }
  append(...nodes) {
    for (const node of nodes) {
      if (node.tagName === '#FRAGMENT') {
        this.append(...node.children);
        node.children = [];
        continue;
      }
      node.parentElement = this;
      this.children.push(node);
    }
  }
  appendChild(node) { this.append(node); return node; }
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
  setAttribute(name, value) { this.attrs.set(name, String(value)); }
  getAttribute(name) { return this.attrs.get(name) ?? null; }
  matches(selector) { return selector === ':popover-open' && !!this._popoverOpen; }
  showModal() { this.open = true; }
  hidePopover() { this._popoverOpen = false; this.dispatchEvent('toggle'); }
  close() {
    if (!this.open) return;
    this.open = false;
    this.dispatchEvent('close');
  }
  listing() {
    const out = [];
    const walk = node => {
      for (const child of node.children) { out.push(child); walk(child); }
    };
    walk(this);
    return out;
  }
}

class FakeDocument {
  constructor(win) {
    this.defaultView = win;
    this.head = new FakeElement('head', '', this);
    this.body = new FakeElement('body', '', this);
    this.elements = new Map();
  }
  createElement(tag) { return new FakeElement(tag, '', this); }
  createDocumentFragment() { return new FakeElement('#fragment', '', this); }
}

class FakeWindow {
  constructor() {
    this.observers = [];
    const self = this;
    this.MutationObserver = class {
      constructor(callback) { this.callback = callback; this.disconnected = false; self.observers.push(this); }
      observe(target, options) { this.target = target; this.options = options; }
      disconnect() { this.disconnected = true; }
    };
  }
}

const IDS = [
  'btnPalettes', 'paletteDialog', 'paletteClose', 'paletteFile', 'paletteStatus',
  'palettePreview', 'palettePreviewName', 'palettePreviewMeta', 'paletteSwatchDark',
  'paletteSwatchLight', 'paletteDarkHex', 'paletteLightHex', 'paletteInstall', 'paletteReset', 'paletteList', 'paletteEmpty'
];

function makeApp() {
  const win = new FakeWindow();
  const doc = new FakeDocument(win);
  const shell = doc.createElement('div');
  shell.id = 'appShell';
  shell.className = 'app-shell';
  shell.dataset.theme = 'dark';
  const panel = doc.createElement('section');
  panel.id = 'appearancePanel';
  panel._popoverOpen = true;
  const trigger = doc.createElement('button');
  trigger.id = 'btnPalettes';
  panel.append(trigger);
  shell.append(panel);
  for (const id of IDS.slice(1)) {
    const tag = id === 'paletteDialog' ? 'dialog' : ['paletteFile'].includes(id) ? 'input' : id.startsWith('paletteSwatch') ? 'article' : 'div';
    const el = new FakeElement(tag, id, doc);
    el.id = id;
    if (id === 'palettePreview') el.hidden = true;
    doc.elements.set(id, el);
    if ([trigger, panel].includes(el)) continue;
    shell.append(el);
  }
  shell.querySelector = selector => selector === '#appearancePanel' ? panel
    : selector === '#btnPalettes' ? trigger
      : (selector.startsWith('#') ? doc.elements.get(selector.slice(1)) || null : null);
  doc.elements.set('btnPalettes', trigger);
  doc.elements.set('appearancePanel', panel);
  doc.getElementById = id => doc.elements.get(id) || null;
  return { win, doc, shell, panel, trigger };
}

function makeFile(name, text) {
  const bytes = typeof text === 'string' ? new TextEncoder().encode(text) : text;
  return { name, size: bytes.length, async arrayBuffer() { return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength); } };
}

const HARBOR = {
  apiVersion: 1, id: 'harbor', name: '港湾', version: '1.0.0',
  resources: { dark: '#81C4EA', light: '#225785' }
};
const HARBOR_RAW = JSON.stringify(HARBOR);

function assertSingleJsonObject(body) {
  assert.ok(body.startsWith('{"action":'), body);
  // Validate the request text parses and has only action+pack top-level keys.
  const parsed = JSON.parse(body);
  assert.equal(parsed.action, 'preview');
  assert.equal(Object.keys(parsed).length, 2);
  return parsed;
}

// Fake endpoint mirroring the documented THEME-1 v1 server contract.
function makeServer() {
  const state = { revision: 0, active: '', packs: [] };
  const calls = [];
  const strictState = () => JSON.parse(JSON.stringify(state));
  const api = async (pathName, body) => {
    calls.push({ pathName, body });
    assert.equal(pathName, 'settings/palettes');
    if (!body) return strictState();
    if (body.action === 'preview') {
      return { pack: JSON.parse(JSON.stringify(body.pack)) };
    }
    if (body.revision !== state.revision) throw new Error('HTTP 409: conflict');
    if (body.action === 'install') {
      state.packs.push(JSON.parse(JSON.stringify(body.pack)));
      state.revision += 1;
      return strictState();
    }
    if (body.action === 'select') {
      state.active = body.id;
      state.revision += 1;
      return strictState();
    }
    if (body.action === 'remove') {
      state.packs = state.packs.filter(pack => pack.id !== body.id);
      if (state.active === body.id) state.active = '';
      state.revision += 1;
      return strictState();
    }
    throw new Error('HTTP 400: bad');
  };
  return { state, calls, api };
}

function makeFetch(server, { previewResponse } = {}) {
  const fetches = [];
  const fetchImpl = async (url, init) => {
    fetches.push({ url, init });
    const parsed = assertSingleJsonObject(init.body);
    // Simulate strict server duplicate-key rejection without collapsing raw text.
    if (/["']dark["']\s*:\s*"[^"]*"\s*,\s*["']dark["']/.test(init.body)) {
      return { ok: false, status: 400, async json() { throw new Error('bad'); } };
    }
    if (previewResponse) {
      const override = previewResponse(parsed);
      if (override) return override;
    }
    return { ok: true, status: 200, async json() { return { pack: parsed.pack }; } };
  };
  return { fetchImpl, fetches };
}

let passed = 0;
async function test(name, fn) {
  await fn();
  passed += 1;
  console.log(`ok - ${name}`);
}

const flush = () => new Promise(resolve => setTimeout(resolve, 0));

async function boot(server, fetchOptions) {
  const app = makeApp();
  const { fetchImpl, fetches } = makeFetch(server, fetchOptions);
  const globalFetch = globalThis.fetch;
  globalThis.fetch = fetchImpl;
  const notices = [];
  const instance = setupPalettes(app.shell, { api: server.api, notify: msg => notices.push(msg) });
  await flush();
  return { app, instance, fetches, notices, restore: () => { globalThis.fetch = globalFetch; } };
}

function styleNodes(doc) {
  return doc.head.children.filter(child => child.id === 'paletteOverride');
}

await test('loads state without applying CSS and lists empty store', async () => {
  const server = makeServer();
  const { app, instance, restore } = await boot(server);
  try {
    assert.equal(styleNodes(app.doc).length, 0);
    assert.equal(app.doc.getElementById('paletteReset').disabled, true);
    assert.equal(app.doc.getElementById('paletteInstall').disabled, true);
    assert.equal(app.doc.getElementById('paletteList').children.length, 0);
    assert.equal(app.doc.getElementById('paletteList').hidden, true);
    assert.equal(app.doc.getElementById('paletteEmpty').hidden, false);
    assert.equal(app.doc.getElementById('paletteEmpty').textContent, '尚未安装配色包');
  } finally { instance.dispose(); restore(); }
});

await test('opening dialog hides popover, refreshes state, and closes cleanly', async () => {
  const server = makeServer();
  const { app, instance, restore } = await boot(server);
  try {
    app.trigger.click();
    await flush();
    assert.equal(app.panel._popoverOpen, false);
    assert.equal(app.doc.getElementById('paletteDialog').open, true);
    app.doc.getElementById('paletteClose').click();
    assert.equal(app.doc.getElementById('paletteDialog').open, false);
  } finally { instance.dispose(); restore(); }
});

await test('rejects wrong extension, BOM, oversized and non-object files before any request', async () => {
  const server = makeServer();
  const { app, fetches, restore } = await boot(server);
  try {
    const input = app.doc.getElementById('paletteFile');
    const status = app.doc.getElementById('paletteStatus');
    const tryFile = async file => {
      input.files = [file];
      input.dispatchEvent('change');
      await flush();
      assert.equal(status.dataset.kind, 'error');
      assert.equal(app.doc.getElementById('palettePreview').hidden, true);
    };
    await tryFile(makeFile('harbor.txt', HARBOR_RAW));
    await tryFile(makeFile('harbor.json', new Uint8Array([0xef, 0xbb, 0xbf, ...new TextEncoder().encode(HARBOR_RAW)])));
    await tryFile(makeFile('harbor.json', `{"apiVersion":1,"id":"harbor","name":"${'x'.repeat(4200)}"}`));
    await tryFile(makeFile('harbor.json', '[1,2,3]'));
    await tryFile(makeFile('harbor.json', '{not json'));
    assert.equal(fetches.length, 0);
  } finally { restore(); }
});

await test('preview wraps raw file text in one request and shows both themes without installing', async () => {
  const server = makeServer();
  const { app, fetches, restore } = await boot(server);
  try {
    const input = app.doc.getElementById('paletteFile');
    input.files = [makeFile('harbor.ptui', HARBOR_RAW)];
    input.dispatchEvent('change');
    await flush();
    assert.equal(fetches.length, 1);
    assert.equal(fetches[0].url, '/api/settings/palettes');
    assert.equal(fetches[0].init.method, 'POST');
    assert.ok(fetches[0].init.body.includes('"dark":"#81C4EA"'));
    const parsed = JSON.parse(fetches[0].init.body);
    assert.deepEqual(parsed.pack, HARBOR);
    assert.equal(server.state.packs.length, 0);
    assert.equal(server.state.revision, 0);
    const preview = app.doc.getElementById('palettePreview');
    assert.equal(preview.hidden, false);
    assert.equal(app.doc.getElementById('palettePreviewName').textContent, '港湾');
    assert.equal(app.doc.getElementById('paletteDarkHex').textContent, '#81C4EA');
    assert.equal(app.doc.getElementById('paletteLightHex').textContent, '#225785');
    assert.equal(app.doc.getElementById('paletteSwatchDark').style.map['--palette-sample'], '#81C4EA');
    assert.equal(app.doc.getElementById('paletteSwatchLight').style.map['--palette-sample'], '#225785');
    assert.equal(app.doc.getElementById('paletteInstall').disabled, false);
    assert.equal(styleNodes(app.doc).length, 0);
  } finally { restore(); }
});

await test('duplicate keys are sent verbatim so strict server rejects them, leaving no preview', async () => {
  const server = makeServer();
  const { app, fetches, restore } = await boot(server);
  try {
    const raw = '{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","dark":"#81C4EA","light":"#225785"}}';
    const input = app.doc.getElementById('paletteFile');
    input.files = [makeFile('harbor.json', raw)];
    input.dispatchEvent('change');
    await flush();
    assert.equal(fetches.length, 1);
    assert.ok(fetches[0].init.body.includes('"dark":"#81C4EA","dark":"#81C4EA"'));
    assert.equal(app.doc.getElementById('palettePreview').hidden, true);
    assert.equal(app.doc.getElementById('paletteStatus').dataset.kind, 'error');
    assert.match(app.doc.getElementById('paletteStatus').textContent, /未通过校验|被拒绝/);
  } finally { restore(); }
});

await test('rejects preview response packs with invalid color or missing contrast locally', async () => {
  for (const bad of [
    { ...HARBOR, resources: { dark: '#81C4EA', light: 'blue' } },
    { ...HARBOR, resources: { dark: '#1f1c19', light: '#225785' } },
    { ...HARBOR, id: 'dark' },
    { ...HARBOR, extra: 'x' }
  ]) {
    const server = makeServer();
    const { app, restore } = await boot(server, {
      previewResponse: () => ({ ok: true, status: 200, async json() { return { pack: bad }; } })
    });
    try {
      const input = app.doc.getElementById('paletteFile');
      input.files = [makeFile('harbor.json', HARBOR_RAW)];
      input.dispatchEvent('change');
      await flush();
      assert.equal(app.doc.getElementById('palettePreview').hidden, true);
      assert.equal(app.doc.getElementById('paletteStatus').dataset.kind, 'error');
      assert.equal(app.doc.getElementById('paletteInstall').disabled, true);
    } finally { restore(); }
  }
});

await test('install adds pack without activating; select applies classic overlay and removes on layout switch', async () => {
  const server = makeServer();
  const { app, instance, restore } = await boot(server);
  try {
    const input = app.doc.getElementById('paletteFile');
    input.files = [makeFile('harbor.json', HARBOR_RAW)];
    input.dispatchEvent('change');
    await flush();
    app.doc.getElementById('paletteInstall').click();
    await flush();
    assert.equal(server.state.revision, 1);
    assert.equal(server.state.packs.length, 1);
    assert.equal(server.state.active, '');
    assert.equal(app.doc.getElementById('palettePreview').hidden, true);
    assert.equal(styleNodes(app.doc).length, 0);
    const rows = app.doc.getElementById('paletteList').children;
    assert.equal(rows.length, 1);
    const enable = rows[0].listing().find(node => node.tagName === 'BUTTON' && node.textContent === '启用');
    assert.ok(enable);
    enable.click();
    await flush();
    assert.equal(server.state.revision, 2);
    assert.equal(server.state.active, 'harbor');
    const styles = styleNodes(app.doc);
    assert.equal(styles.length, 1);
    assert.match(styles[0].textContent, /\.app-shell\.app-shell\[data-theme="dark"\]/);
    assert.match(styles[0].textContent, /--accent: #81C4EA;/);
    assert.match(styles[0].textContent, /--role-ribbon: #81C4EA !important;/);
    assert.match(styles[0].textContent, /--accent: #225785;/);
    // Layout switch suspends the overlay; returning to classic re-applies.
    const observer = app.win.observers.at(-1);
    assert.equal(observer.options.attributeFilter[0], 'data-theme');
    app.shell.dataset.theme = 'crimson';
    observer.callback();
    assert.equal(styleNodes(app.doc).length, 0);
    app.shell.dataset.theme = 'light';
    observer.callback();
    assert.equal(styleNodes(app.doc).length, 1);
    // Reset to default removes the overlay but keeps installed pack.
    app.doc.getElementById('paletteReset').click();
    await flush();
    assert.equal(server.state.active, '');
    assert.equal(server.state.packs.length, 1);
    assert.equal(styleNodes(app.doc).length, 0);
  } finally { instance.dispose(); restore(); }
});

await test('remove active pack resets default; 409 conflict refreshes and keeps latest state', async () => {
  const server = makeServer();
  const { app, instance, restore } = await boot(server);
  try {
    // Install and activate directly for setup.
    await server.api('settings/palettes', { action: 'install', revision: 0, pack: HARBOR });
    await server.api('settings/palettes', { action: 'select', revision: 1, id: 'harbor' });
    app.trigger.click();
    await flush();
    assert.equal(styleNodes(app.doc).length, 1);
    // External update invalidates the client revision; the first attempt must
    // fail without disturbing the server state or the applied overlay.
    server.state.revision = 10;
    const findRemove = () => app.doc.getElementById('paletteList').children[0]
      .listing().find(node => node.tagName === 'BUTTON' && node.textContent === '卸载');
    findRemove().click();
    await flush();
    assert.equal(server.state.packs.length, 1);
    assert.equal(server.state.active, 'harbor');
    assert.equal(server.state.revision, 10);
    assert.match(app.doc.getElementById('paletteStatus').textContent, /已在别处更新/);
    assert.equal(styleNodes(app.doc).length, 1);
    // Retrying with the refreshed revision removes the active pack and resets.
    findRemove().click();
    await flush();
    assert.equal(server.state.packs.length, 0);
    assert.equal(server.state.active, '');
    assert.equal(server.state.revision, 11);
    assert.equal(styleNodes(app.doc).length, 0);
    assert.equal(app.doc.getElementById('paletteList').children.length, 0);
    assert.equal(app.doc.getElementById('paletteList').hidden, true);
    assert.equal(app.doc.getElementById('paletteEmpty').hidden, false);
    assert.equal(app.doc.getElementById('paletteEmpty').textContent, '尚未安装配色包');
  } finally { instance.dispose(); restore(); }
});

await test('rejects invalid server state without applying CSS', async () => {
  const server = makeServer();
  server.state.packs.push(HARBOR);
  server.state.active = 'harbor';
  const badState = { ...structuredClone(server.state), extra: true };
  const app = makeApp();
  const notices = [];
  const instance = setupPalettes(app.shell, {
    api: async (pathName, body) => body ? structuredClone(server.state) : badState,
    notify: msg => notices.push(msg)
  });
  await flush();
  try {
    assert.equal(styleNodes(app.doc).length, 0);
    app.trigger.click();
    await flush();
    assert.equal(app.doc.getElementById('paletteStatus').dataset.kind, 'error');
    assert.equal(styleNodes(app.doc).length, 0);
  } finally { instance.dispose(); }
});

await test('dispose removes overlay and listeners; failures keep current applied palette', async () => {
  const server = makeServer();
  server.state.packs.push(HARBOR);
  server.state.active = 'harbor';
  server.state.revision = 3;
  const app = makeApp();
  const original = server.api;
  let failMutations = false;
  const instance = setupPalettes(app.shell, {
    api: async (pathName, body) => {
      if (failMutations && body) throw new Error('HTTP 500: internal detail that must not leak');
      return original(pathName, body);
    },
    notify: () => {}
  });
  await flush();
  assert.equal(styleNodes(app.doc).length, 1);
  failMutations = true;
  app.doc.getElementById('paletteReset').click();
  await flush();
  assert.equal(styleNodes(app.doc).length, 1);
  assert.ok(!app.doc.getElementById('paletteStatus').textContent.includes('internal detail'));
  failMutations = false;
  instance.dispose();
  assert.equal(styleNodes(app.doc).length, 0);
  assert.equal(app.trigger.listeners.get('click')?.size || 0, 0);
  assert.equal(app.win.observers.at(-1).disconnected, true);
});

console.log(`\n${passed} palette tests passed`);

await test('late initial read cannot undo a newer palette selection', async () => {
  const server = makeServer();
  const stale = structuredClone(server.state);
  let release;
  const pending = new Promise(resolve => { release = resolve; });
  const api = server.api;
  let first = true;
  server.api = (...args) => {
    if (!first) return api(...args);
    first = false;
    return pending;
  };
  const { app, instance, restore } = await boot(server);
  try {
    server.state.revision = 2;
    server.state.packs.push(HARBOR);
    server.state.active = 'harbor';
    app.trigger.click();
    await flush();
    assert.equal(styleNodes(app.doc).length, 1);
    release(stale);
    await flush();
    assert.equal(styleNodes(app.doc).length, 1);
  } finally { instance.dispose(); restore(); }
});
console.log(`\n${passed} palette tests passed`);
