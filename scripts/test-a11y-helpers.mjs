// Unit tests for shared accessibility helpers (modal-dialog.js and aria-tabs.js).
import assert from 'node:assert/strict';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const root = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const { createModalDialog, createPromptDialog } = await import(pathToFileURL(path.join(root, 'modal-dialog.js')).href);
const { initTablist } = await import(pathToFileURL(path.join(root, 'aria-tabs.js')).href);

class MockNode {
  constructor(tag, id = '') {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.attrs = new Map();
    this.listeners = new Map();
    this.children = [];
    this.classList = {
      set: new Set(),
      add(c) { this.set.add(c); },
      contains(c) { return this.set.has(c); },
      toggle(c, force) {
        if (force === undefined) {
          if (this.set.has(c)) { this.set.delete(c); return false; }
          this.set.add(c); return true;
        }
        if (force) this.set.add(c); else this.set.delete(c);
        return !!force;
      }
    };
    this.dataset = {};
    this.className = '';
    this.textContent = '';
    this.value = '';
    this.tabIndex = 0;
    this.open = false;
    this.hidden = false;
    this.disabled = false;
    this.isConnected = true;
    this._visible = true;
    this.focusCount = 0;
  }
  get firstElementChild() { return this.children[0] || null; }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = [...nodes]; }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(fn);
  }
  removeEventListener(type, fn) { this.listeners.get(type)?.delete(fn); }
  dispatchEvent(ev) {
    for (const fn of [...(this.listeners.get(ev.type) || [])]) fn.call(this, ev);
  }
  setAttribute(k, v) { this.attrs.set(k, String(v)); }
  getAttribute(k) { return this.attrs.get(k) ?? null; }
  getClientRects() { return this._visible ? [{ width: 10, height: 10 }] : []; }
  focus() { this.focusCount += 1; }
  showModal() { this.open = true; }
  close() {
    if (!this.open) return;
    this.open = false;
    this.dispatchEvent({ type: 'close', target: this });
  }
  querySelectorAll(sel) {
    if (sel.includes('[role="tab"]')) {
      return this.children.filter(c => c.getAttribute('role') === 'tab' && !c.hidden && !c.disabled);
    }
    if (sel.includes('button')) {
      return this.children.filter(c => c.tagName === 'BUTTON' && !c.hidden && !c.disabled);
    }
    return [];
  }
  contains(node) {
    return node === this || this.children.includes(node);
  }
}

// 1. modal-dialog.js: initial focus, Tab wrap, backdrop dismissal, and fallback opener restoration
{
  const opener = new MockNode('button', 'btnPalettes');
  opener._visible = false; // simulates hidden popover trigger
  const fallback = new MockNode('button', 'btnAppearance');
  const initial = new MockNode('button', 'paletteClose');
  const lastBtn = new MockNode('button', 'paletteAction');
  const dialog = new MockNode('dialog', 'paletteDialog');
  const surface = new MockNode('div');
  surface.classList.add('modal-surface');
  dialog.children.push(surface, initial, lastBtn);

  const mockDoc = { activeElement: opener };
  let closedMeta = null;
  const ctrl = createModalDialog(dialog, {
    doc: mockDoc,
    initialFocus: () => initial,
    fallbackOpener: () => fallback,
    onClose: meta => { closedMeta = meta; }
  });

  assert.equal(dialog.hidden, true, 'closed dialog reflects legacy hidden state for browser harnesses');
  assert.equal(ctrl.open(), true);
  assert.equal(dialog.open, true);
  assert.equal(dialog.hidden, false);
  assert.equal(initial.focusCount, 1);

  // Tab from last focusable wraps to first; Shift+Tab from first wraps to last.
  mockDoc.activeElement = lastBtn;
  let wrappedFwd = false;
  dialog.dispatchEvent({ type: 'keydown', key: 'Tab', shiftKey: false, preventDefault() { wrappedFwd = true; } });
  assert.equal(wrappedFwd, true);
  assert.equal(initial.focusCount, 2);

  mockDoc.activeElement = initial;
  let wrappedBack = false;
  dialog.dispatchEvent({ type: 'keydown', key: 'Tab', shiftKey: true, preventDefault() { wrappedBack = true; } });
  assert.equal(wrappedBack, true);
  assert.equal(lastBtn.focusCount, 1);

  // Clicking inside surface must NOT close dialog.
  dialog.dispatchEvent({ type: 'click', target: surface });
  assert.equal(dialog.open, true);

  // Clicking backdrop (target === dialog) closes dialog and restores fallback focus.
  dialog.dispatchEvent({ type: 'click', target: dialog });
  assert.equal(dialog.open, false);
  assert.equal(dialog.hidden, true);
  assert.equal(opener.focusCount, 0);
  assert.equal(fallback.focusCount, 1);

  // Visible opener receives focus directly when closing programmatically with meta.
  opener._visible = true;
  ctrl.open({ opener });
  ctrl.close({ enteringStory: true });
  assert.deepEqual(closedMeta, { enteringStory: true });
  assert.equal(opener.focusCount, 1);
  ctrl.dispose();
}

// 2. aria-tabs.js: roving tabindex and ArrowLeft/ArrowRight/Home/End navigation
{
  const tablist = new MockNode('div');
  const tabs = ['canvas', 'memory', 'diff', 'inspector'].map((name, i) => {
    const t = new MockNode('button', `tab-${name}`);
    t.dataset = { tab: name };
    t.setAttribute('role', 'tab');
    t.setAttribute('aria-selected', String(i === 0));
    return t;
  });
  tablist.children.push(...tabs);

  let selected = 'canvas';
  const ctrl = initTablist(tablist, {
    onSelect: tab => {
      selected = tab.dataset.tab;
      tabs.forEach(t => t.setAttribute('aria-selected', String(t === tab)));
    }
  });

  assert.deepEqual(tabs.map(t => t.getAttribute('tabindex')), ['0', '-1', '-1', '-1']);

  const sendKey = (target, key) => {
    let prevented = false;
    tablist.dispatchEvent({ type: 'keydown', target, key, preventDefault() { prevented = true; } });
    return prevented;
  };

  assert.equal(sendKey(tabs[0], 'ArrowRight'), true);
  assert.equal(selected, 'memory');
  assert.equal(tabs[1].focusCount, 1);
  assert.deepEqual(tabs.map(t => t.getAttribute('tabindex')), ['-1', '0', '-1', '-1']);

  assert.equal(sendKey(tabs[1], 'End'), true);
  assert.equal(selected, 'inspector');
  assert.equal(tabs[3].focusCount, 1);

  assert.equal(sendKey(tabs[3], 'ArrowRight'), true);
  assert.equal(selected, 'canvas');
  assert.equal(tabs[0].focusCount, 1);

  assert.equal(sendKey(tabs[0], 'ArrowLeft'), true);
  assert.equal(selected, 'inspector');
  assert.equal(tabs[3].focusCount, 2);

  assert.equal(sendKey(tabs[3], 'Home'), true);
  assert.equal(selected, 'canvas');
  ctrl.dispose();
}

// 3. modal-dialog.js: Escape closes the dialog (including synthetic key events) and restores focus
{
  const opener = new MockNode('button', 'btnOpenSettings');
  const initial = new MockNode('button', 'settingsCloseBtn');
  const dialog = new MockNode('dialog', 'settingsModal');
  dialog.children.push(initial);
  const mockDoc = { activeElement: opener };
  let closed = 0;
  const ctrl = createModalDialog(dialog, {
    doc: mockDoc,
    initialFocus: () => initial,
    onClose: () => { closed += 1; }
  });
  ctrl.open();
  assert.equal(dialog.hidden, false);
  let prevented = false;
  dialog.dispatchEvent({ type: 'keydown', key: 'Escape', preventDefault() { prevented = true; } });
  assert.equal(prevented, true);
  assert.equal(dialog.open, false);
  assert.equal(dialog.hidden, true);
  assert.equal(closed, 1);
  assert.equal(opener.focusCount, 1);
  ctrl.dispose();
}

// 4. createPromptDialog: confirm, select keyboard nav, input, editor, Escape cancel, and FIFO queue
{
  const opener = new MockNode('button', 'btnPromptOpener');
  const dialog = new MockNode('dialog', 'appPromptDialog');
  dialog.setAttribute('aria-labelledby', 'appPromptTitle');
  const mockDoc = {
    activeElement: opener,
    createElement(tag) { return new MockNode(tag); }
  };
  const findAll = (rootNode, pred, out = []) => {
    if (pred(rootNode)) out.push(rootNode);
    for (const ch of rootNode.children || []) {
      if (ch && typeof ch === 'object') findAll(ch, pred, out);
    }
    return out;
  };
  const prompt = createPromptDialog(dialog, { doc: mockDoc });

  // Queue two concurrent requests (FIFO): first select, second confirm
  const p1 = prompt.select({ title: 'Pick mode', options: ['alpha', 'beta', 'gamma'] });
  const p2 = prompt.confirm({ title: 'Second queued', message: 'Proceed?' });

  // Wait a microtask for p1 to open
  await Promise.resolve();
  assert.equal(dialog.open, true);
  const optBtns = findAll(dialog, n => n.className === 'prompt-option-btn');
  assert.equal(optBtns.length, 3);
  assert.equal(optBtns[0].getAttribute('aria-selected'), 'true');
  // Navigate down with ArrowDown then press Enter on 'beta'
  optBtns[0].dispatchEvent({ type: 'keydown', key: 'ArrowDown', preventDefault() {} });
  assert.equal(optBtns[1].getAttribute('aria-selected'), 'true');
  optBtns[1].dispatchEvent({ type: 'keydown', key: 'Enter', preventDefault() {} });

  const r1 = await p1;
  assert.deepEqual(r1, { value: 'beta', cancelled: false });

  // Wait a microtask for queued p2 to open
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(dialog.open, true);
  // Cancel p2 via Escape
  dialog.dispatchEvent({ type: 'keydown', key: 'Escape', preventDefault() {} });
  const r2 = await p2;
  assert.deepEqual(r2, { confirmed: false, cancelled: true });

  // Test input mode with Enter submission
  const p3 = prompt.input({ title: 'Enter name', defaultValue: 'init' });
  await Promise.resolve();
  const inp = findAll(dialog, n => n.className === 'prompt-input')[0];
  inp.value = 'MistHarbor';
  inp.dispatchEvent({ type: 'keydown', key: 'Enter', preventDefault() {} });
  assert.deepEqual(await p3, { value: 'MistHarbor', cancelled: false });

  // Test editor mode with Ctrl+Enter submission
  const p4 = prompt.editor({ title: 'Edit note', prefill: 'line1' });
  await Promise.resolve();
  const area = findAll(dialog, n => n.className === 'prompt-editor')[0];
  area.value = 'line1\nline2';
  area.dispatchEvent({ type: 'keydown', key: 'Enter', ctrlKey: true, preventDefault() {} });
  assert.deepEqual(await p4, { value: 'line1\nline2', cancelled: false });

  prompt.dispose();
}

console.log('PASS a11y helpers: modal-dialog focus lifecycle, createPromptDialog FIFO/modes, Escape close, hidden reflection and aria-tabs roving navigation');
