import assert from 'node:assert/strict';
import { performance } from 'node:perf_hooks';
import { formatSTMessage, clearFormatCache, FORMAT_CACHE_LIMIT, markdownRuleApplies } from '../internal/webui/static/message-renderer.js';
import { createTurnStateCache, createSliceGuard, planHistorySync, turnUsesLastMessageId } from '../internal/webui/static/history-sync.js';
import { MessageVirtualList, MESSAGE_ROW_ESTIMATE } from '../internal/webui/static/message-virtual-list.js';

// 1. formatSTMessage bounded LRU cache
{
  let makeHtmlCalls = 0;
  let sanitizeCalls = 0;
  let cssParseCalls = 0;

  globalThis.showdown = {
    Converter: class {
      makeHtml(input) {
        makeHtmlCalls++;
        return `<p>${input}</p>`;
      }
    },
  };
  globalThis.DOMPurify = {
    addHook() {},
    sanitize(html) {
      sanitizeCalls++;
      return html;
    },
  };
  globalThis.cssTools = {
    parse(css) {
      cssParseCalls++;
      return {
        stylesheet: {
          rules: [{ type: 'rule', selectors: ['.card'], declarations: [{ property: 'color', value: 'red' }] }],
        },
      };
    },
    stringify(ast) {
      const r = ast.stylesheet.rules[0];
      return `${r.selectors.join(', ')} { color: red; }`;
    },
  };

  clearFormatCache();
  const sample = 'Hello "world" <style>.card { color: red; }</style>';
  const first = formatSTMessage(sample);
  const second = formatSTMessage(sample);
  assert.equal(first, second);
  assert.match(first, /\.msg-prose \.custom-card/);
  assert.equal(makeHtmlCalls, 1, 'showdown.makeHtml should run once on repeated input');
  assert.equal(sanitizeCalls, 1, 'DOMPurify.sanitize should run once on repeated input');
  assert.equal(cssParseCalls, 1, 'cssTools.parse should run once on repeated input');

  // LRU eviction at FORMAT_CACHE_LIMIT
  clearFormatCache();
  makeHtmlCalls = sanitizeCalls = cssParseCalls = 0;
  for (let i = 0; i < FORMAT_CACHE_LIMIT; i++) {
    formatSTMessage(`msg-${i}`);
  }
  assert.equal(makeHtmlCalls, FORMAT_CACHE_LIMIT);
  // Touch msg-0 so msg-1 becomes the least recently used entry.
  formatSTMessage('msg-0');
  assert.equal(makeHtmlCalls, FORMAT_CACHE_LIMIT, 'touching msg-0 must hit cache');
  // Insert one more entry to evict msg-1.
  formatSTMessage('msg-overflow');
  assert.equal(makeHtmlCalls, FORMAT_CACHE_LIMIT + 1);
  // msg-0 should still be cached.
  formatSTMessage('msg-0');
  assert.equal(makeHtmlCalls, FORMAT_CACHE_LIMIT + 1, 'msg-0 should survive LRU eviction');
  // msg-1 was evicted and must recompute identically.
  const recomputed = formatSTMessage('msg-1');
  assert.equal(makeHtmlCalls, FORMAT_CACHE_LIMIT + 2, 'msg-1 should have been evicted');
  assert.equal(recomputed, '<p>msg-1</p>');
  clearFormatCache();
}

// 2. Turn stateJson cache
{
  const stateCache = createTurnStateCache();
  let parseCount = 0;
  const origParse = JSON.parse;
  JSON.parse = (...args) => { parseCount++; return origParse(...args); };
  try {
    const turn = { id: 10, stateJson: '{"swipes":["a","b"],"swipeIndex":1}' };
    const s1 = stateCache.get(turn);
    const s2 = stateCache.get(turn);
    assert.equal(s1, s2);
    assert.equal(s1.swipeIndex, 1);
    assert.equal(parseCount, 1, 'stateJson should be parsed once per unchanged turn');

    // Mutating stateJson invalidates entry for that turn.
    turn.stateJson = '{"swipes":["a","b","c"],"swipeIndex":2}';
    const s3 = stateCache.get(turn);
    assert.equal(s3.swipeIndex, 2);
    assert.equal(parseCount, 2);

    // Invalid JSON returns null and does not re-parse on remount.
    const badTurn = { id: 11, stateJson: '{broken' };
    assert.equal(stateCache.get(badTurn), null);
    assert.equal(stateCache.get(badTurn), null);
    assert.equal(parseCount, 3);
  } finally {
    JSON.parse = origParse;
  }
}

// 3. Card Library slice guard
{
  const guard = createSliceGuard();
  assert.equal(guard.shouldRender(0, 20), true);
  assert.equal(guard.shouldRender(0, 20), false, 'unchanged slice must skip render');
  assert.equal(guard.shouldRender(2, 22), true, 'changed slice must render');
  assert.equal(guard.shouldRender(2, 22), false);
  guard.invalidate();
  assert.equal(guard.shouldRender(2, 22), true, 'invalidate() must force fresh render');
}

// 4. Incremental tail sync planner
{
  const rules = [
    { markdownOnly: true, disabled: false, places: [2], minDepth: 0, maxDepth: 2, tpl: 'styled' },
    { markdownOnly: true, disabled: false, places: [2], tpl: 'plain' },
  ];
  const turns = [];
  const prevIndexed = [];
  for (let i = 0; i < 200; i++) {
    const role = i % 2 === 0 ? 'user' : 'assistant';
    const content = i === 10 ? 'macro {{lastMessageId}}' : `turn ${i}`;
    const turn = { id: i + 1, role, content, stateJson: '' };
    turns.push(turn);
    const blocks = i === 199 ? [{ idx: 0, kind: 'inline-iframe', html: '<p>hi</p>', title: 'w' }] : [];
    prevIndexed.push({
      id: turn.id,
      role: turn.role,
      content: turn.content,
      stateJson: turn.stateJson,
      key: String(turn.id),
      depth: 199 - i,
      hasLastMsgIdMacro: turnUsesLastMessageId(turn, rules),
      parsed: { text: content, blocks },
    });
  }

  // Append 1 user turn + 1 assistant turn (simulating normal completion).
  const nextTurns = [
    ...turns.map(t => ({ ...t })), // new object instances as from sessions/detail
    { id: 201, role: 'user', content: 'next user', stateJson: '' },
    { id: 202, role: 'assistant', content: 'next assistant', stateJson: '' },
  ];
  const plan = planHistorySync({ prevIndexed, turns: nextTurns, rules, markdownRuleApplies });
  assert.equal(plan.fullReset, false);
  // Turn 10 has {{lastMessageId}}; turn 197 (oldDepth 2 -> newDepth 4) and turn 199 (oldDepth 0 -> newDepth 2, still <=2)
  // Turn 197 crosses maxDepth=2 boundary (was depth 2 -> now depth 4).
  assert.deepEqual(plan.extractIndices, [10, 197, 200, 201]);
  // Turn 199 was previous lastAssistantIndex AND had inline-iframe crossing turnDepth <= 1 (oldDepth 0 -> newDepth 2).
  assert.ok(plan.dirtyIndices.includes(199), 'previous last assistant / inline-iframe turn must be dirty');
  assert.ok(plan.dirtyIndices.includes(200) && plan.dirtyIndices.includes(201));
  assert.ok(!plan.dirtyIndices.includes(50), 'unchanged historical turn must NOT be dirty');

  // Prefix mismatch (mid-history deletion) falls back to full reset.
  const deleted = nextTurns.slice(0, 199);
  assert.deepEqual(planHistorySync({ prevIndexed, turns: deleted, rules, markdownRuleApplies }), { fullReset: true });

  // Prefix mismatch (mid-history edit) falls back to full reset.
  const edited = turns.map(t => ({ ...t }));
  edited[50].content = 'edited mid-history';
  assert.deepEqual(planHistorySync({ prevIndexed, turns: edited, rules, markdownRuleApplies }), { fullReset: true });

  // In-place update of the last turn (regenerate) is handled incrementally.
  const regen = turns.map(t => ({ ...t }));
  regen[199].content = 'regenerated reply';
  const regenPlan = planHistorySync({ prevIndexed, turns: regen, rules, markdownRuleApplies });
  assert.equal(regenPlan.fullReset, false);
  assert.deepEqual(regenPlan.extractIndices, [199]);
  assert.deepEqual(regenPlan.dirtyIndices, [199]);

  // A sparse prevIndexed entry (indexHistory skipped a pending turn) must fall
  // back to a full reset instead of throwing while reading prev.id.
  const sparsePrev = prevIndexed.slice(0, 199);
  sparsePrev.length = 200;
  const afterSparse = [...turns.map(t => ({ ...t })), { id: 201, role: 'assistant', content: 'reply', stateJson: '' }];
  assert.deepEqual(planHistorySync({ prevIndexed: sparsePrev, turns: afterSparse, rules, markdownRuleApplies }), { fullReset: true });
}

// 5. MessageVirtualList read-then-write, linear mount, in-place prefix, ResizeObserver, syncTail
{
  const ops = [];
  let roCallback = null;
  let rafQueue = [];

  class MockElement {
    constructor(tag = 'div') {
      this.tagName = tag.toUpperCase();
      this.dataset = {};
      this.classList = { add() {}, remove() {}, contains() { return false; } };
      this.children = [];
      this.parentNode = null;
      this._styleTop = '';
      this._styleHeight = '';
      this._scrollTop = 0;
      this._clientHeight = 800;
      this._scrollHeight = 800;
      this._rectTop = 0;
      this.listeners = new Map();
      const self = this;
      this.style = {
        get top() { return self._styleTop; },
        set top(v) { ops.push('write:top'); self._styleTop = v; },
        get height() { return self._styleHeight; },
        set height(v) {
          ops.push('write:height');
          self._styleHeight = v;
          const px = parseFloat(v);
          if (Number.isFinite(px)) self._scrollHeight = Math.max(self._clientHeight, px);
        },
      };
    }
    get firstElementChild() { return this.children[0] || null; }
    get nextElementSibling() {
      if (!this.parentNode) return null;
      const idx = this.parentNode.children.indexOf(this);
      return idx >= 0 ? (this.parentNode.children[idx + 1] || null) : null;
    }
    get scrollTop() { return this._scrollTop; }
    set scrollTop(v) { ops.push('write:scrollTop'); this._scrollTop = v; }
    get clientHeight() { ops.push('read:clientHeight'); return this._clientHeight; }
    get scrollHeight() { ops.push('read:scrollHeight'); return this._scrollHeight; }
    get offsetHeight() { ops.push('read:offsetHeight'); return 120; }
    getBoundingClientRect() {
      ops.push('read:rect');
      return { top: this._rectTop, height: 180 };
    }
    addEventListener(name, fn) { this.listeners.set(name, fn); }
    insertBefore(node, ref) {
      ops.push('write:insertBefore');
      if (node.parentNode) node.remove();
      node.parentNode = this;
      if (!ref) {
        this.children.push(node);
      } else {
        const idx = this.children.indexOf(ref);
        if (idx >= 0) this.children.splice(idx, 0, node);
        else this.children.push(node);
      }
      return node;
    }
    remove() {
      ops.push('write:remove');
      if (!this.parentNode) return;
      const idx = this.parentNode.children.indexOf(this);
      if (idx >= 0) this.parentNode.children.splice(idx, 1);
      this.parentNode = null;
    }
  }

  globalThis.ResizeObserver = class {
    constructor(cb) { roCallback = cb; }
    observe() {}
    unobserve() {}
    disconnect() {}
  };
  globalThis.requestAnimationFrame = cb => {
    rafQueue.push(cb);
    return rafQueue.length;
  };
  globalThis.document = { activeElement: null };

  const viewport = new MockElement('div');
  viewport._clientHeight = 1600;
  const list = new MockElement('div');
  const turns = Array.from({ length: 40 }, (_, i) => ({
    id: i + 1,
    role: i % 2 === 0 ? 'user' : 'assistant',
    content: `msg ${i}`,
  }));
  let trailingRow = null;
  const disposed = [];
  const mv = new MessageVirtualList({
    viewport,
    list,
    getTurns: () => turns,
    renderTurn: (turn, latest, depth, index) => {
      const el = new MockElement('article');
      el.turnId = turn.id;
      el.latest = latest;
      el.depth = depth;
      el.index = index;
      return el;
    },
    getTrailingRow: () => trailingRow,
    beforeDispose: row => disposed.push(row.index),
  });

  // Spy on Array.prototype.sort during a 20-row mount frame.
  let sortCalls = 0;
  const origSort = Array.prototype.sort;
  Array.prototype.sort = function (...args) { sortCalls++; return origSort.apply(this, args); };
  ops.length = 0;
  try {
    mv.render(true);
  } finally {
    Array.prototype.sort = origSort;
  }
  assert.equal(sortCalls, 0, 'mounting rows in render() must perform zero Array.prototype.sort calls');
  assert.ok(mv.rows.size >= 10, `expected >= 10 mounted rows, got ${mv.rows.size}`);

  // Verify read-then-write separation: no read:* op may appear after any write:* op in render().
  const firstWrite = ops.findIndex(op => op.startsWith('write:'));
  const readAfterWrite = firstWrite >= 0 ? ops.slice(firstWrite).filter(op => op.startsWith('read:')) : [];
  assert.deepEqual(readAfterWrite, [], `render() performed layout reads after writes: ${readAfterWrite}`);

  // Verify ascending DOM order of mounted rows.
  const domIndices = list.children.map(c => Number(c.dataset.virtualIndex));
  for (let i = 1; i < domIndices.length; i++) {
    assert.ok(domIndices[i] > domIndices[i - 1], 'mounted rows must be in ascending DOM order');
  }

  // Verify updateExtent() does not read trailing.offsetHeight and skips unchanged height writes.
  trailingRow = new MockElement('article');
  mv.trailingHeight = 140;
  ops.length = 0;
  const h1 = mv.updateExtent();
  assert.ok(!ops.includes('read:offsetHeight'), 'updateExtent must not read trailing.offsetHeight');
  ops.length = 0;
  const h2 = mv.updateExtent();
  assert.equal(h1, h2);
  assert.equal(ops.length, 0, 'updateExtent must skip style writes when extent is unchanged');

  // Verify ResizeObserver updates prefix in place (no Float64Array reallocation) and does no read-after-write.
  const prefixBefore = mv.prefix;
  const row0 = mv.rows.get(0);
  assert.ok(row0);
  ops.length = 0;
  roCallback([{ target: row0, borderBoxSize: [{ blockSize: 260 }] }]);
  assert.equal(mv.prefix, prefixBefore, 'ResizeObserver must update prefix Float64Array in place');
  const roFirstWrite = ops.findIndex(op => op.startsWith('write:'));
  const roReadAfterWrite = roFirstWrite >= 0 ? ops.slice(roFirstWrite).filter(op => op.startsWith('read:')) : [];
  assert.deepEqual(roReadAfterWrite, [], `ResizeObserver performed layout reads after writes: ${roReadAfterWrite}`);

  // Verify scheduleExtentUpdate batches without synchronous scrollHeight reads.
  ops.length = 0;
  rafQueue.length = 0;
  mv.raf = 0;
  mv.stickToBottom = true;
  mv.scheduleExtentUpdate({ stickToBottom: true });
  mv.scheduleExtentUpdate({ stickToBottom: true });
  assert.equal(ops.length, 0, 'scheduleExtentUpdate must not force synchronous layout reads or writes');
  assert.equal(rafQueue.length, 1, 'multiple scheduleExtentUpdate calls must coalesce into one rAF');
  rafQueue.shift()();

  // Verify syncTail preserves unchanged mounted DOM rows and disposes only dirty rows.
  trailingRow = null;
  viewport._rectTop = 0;
  list._rectTop = -(mv.prefix[39] - 1000);
  mv.render(true);
  const preservedRow = mv.rows.get(35);
  const prevLastAssistantRow = mv.rows.get(39);
  assert.ok(preservedRow && prevLastAssistantRow);
  turns.push({ id: 41, role: 'user', content: 'tail user' });
  turns.push({ id: 42, role: 'assistant', content: 'tail assistant' });
  disposed.length = 0;
  mv.syncTail({ dirtyIndices: [39, 40, 41], minChangedIndex: 39, stickToBottom: true });
  assert.equal(mv.rows.get(35), preservedRow, 'unchanged mounted row DOM element must be preserved');
  assert.notEqual(mv.rows.get(39), prevLastAssistantRow, 'dirty row must be re-rendered');
  assert.ok(disposed.includes(39), 'beforeDispose must run for dirty disposed row');
  assert.ok(!disposed.includes(35), 'beforeDispose must NOT run for preserved row');
  assert.ok(mv.rows.has(41), 'newly appended tail row must be mounted');
}

// 6. Lightweight micro-benchmark summary
{
  const t0 = performance.now();
  const turns1000 = Array.from({ length: 1000 }, (_, i) => ({ id: i + 1, role: i % 2 ? 'assistant' : 'user' }));
  const mvBench = Object.create(MessageVirtualList.prototype);
  mvBench.getTurns = () => turns1000;
  mvBench.heights = new Map();
  mvBench.prefix = new Float64Array(1001);
  mvBench.lastAssistantTurnCount = -1;
  mvBench.lastAssistantIndex = -1;
  mvBench.updatePrefixFrom(0);
  const tResizeStart = performance.now();
  for (let k = 0; k < 100; k++) {
    mvBench.heights.set('995', 200 + (k % 20));
    mvBench.updatePrefixFrom(994);
  }
  const tResizeMs = performance.now() - tResizeStart;

  const totalMs = performance.now() - t0;
  console.log(`PASS webui-perf: LRU cache, stateJson cache, slice guard, incremental tail sync, and read-then-write virtual list (100x tail resize on 1000 turns: ${tResizeMs.toFixed(2)}ms, total: ${totalMs.toFixed(2)}ms)`);
}
