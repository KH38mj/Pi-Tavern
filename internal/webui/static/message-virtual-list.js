export const MESSAGE_ROW_ESTIMATE = 180;

const MESSAGE_ROW_GAP = 24;
const MESSAGE_ROW_OVERSCAN = 900;

// Owns only chat-history windowing, measured heights and scroll anchoring.
// Rendering and lifecycle-specific iframe cleanup stay in the host app.
export class MessageVirtualList {
  constructor({ viewport, list, getTurns, renderTurn, getTrailingRow = () => null, beforeDispose = () => {} }) {
    this.viewport = viewport;
    this.list = list;
    this.getTurns = getTurns;
    this.renderTurn = renderTurn;
    this.getTrailingRow = getTrailingRow;
    this.beforeDispose = beforeDispose;
    this.rows = new Map();
    this.heights = new Map();
    this.rowTops = new WeakMap();
    this.prefix = new Float64Array(0);
    this.range = { start: -1, end: -1 };
    this.stickToBottom = true;
    this.renderPending = false;
    this.lastAssistantIndex = -1;
    this.lastAssistantTurnCount = -1;
    this.trailingHeight = 0;
    this._lastTrailingRow = null;
    this._lastTrailingTop = -1;
    this._lastListHeight = -1;
    this._pendingScrollToBottom = false;
    this.raf = 0;
    this.observer = null;
    this.initialize();
  }

  initialize() {
    if (!this.viewport || !this.list || this.observer) return;
    this.list.classList.add('is-virtualized');
    this.observer = new ResizeObserver(entries => {
      const turns = this.getTurns();
      const trailing = this.getTrailingRow();
      // Read phase: capture anchor and viewport metrics before any DOM writes.
      const anchor = this.layoutAnchor ?? this.indexAt(this.scrollOffset());
      const oldAnchorOffset = this.prefix[anchor] || 0;
      const wasStickToBottom = this.stickToBottom;
      const oldScrollTop = this.viewport.scrollTop;
      const oldClientHeight = this.viewport.clientHeight;
      const oldScrollHeight = this.viewport.scrollHeight;
      const extraHeight = (this._lastListHeight >= 0 && oldScrollHeight > oldClientHeight)
        ? Math.max(0, oldScrollHeight - this._lastListHeight)
        : 0;

      let minChangedIndex = Infinity;
      let trailingChanged = false;
      let viewportResized = false;

      for (const entry of entries) {
        if (entry.target === this.viewport) {
          viewportResized = true;
          continue;
        }
        const row = entry.target;
        if (row === trailing) {
          const measured = entry.borderBoxSize?.[0]?.blockSize ?? entry.contentRect?.height ?? 0;
          const height = Math.max(0, measured);
          if (Math.abs(this.trailingHeight - height) > 0.5) {
            this.trailingHeight = height;
            trailingChanged = true;
          }
          continue;
        }
        const index = Number(row.dataset.virtualIndex);
        if (this.rows.get(index) !== row) continue;
        const turn = turns[index];
        if (!turn || !Number.isInteger(index)) continue;
        const key = turn.id ? String(turn.id) : `index:${index}`;
        const measured = entry.borderBoxSize?.[0]?.blockSize ?? entry.contentRect?.height ?? row.getBoundingClientRect().height;
        const height = Math.max(1, measured);
        if (Math.abs((this.heights.get(key) || MESSAGE_ROW_ESTIMATE) - height) > 1) {
          this.heights.set(key, height);
          if (index < minChangedIndex) minChangedIndex = index;
        }
      }

      if (minChangedIndex === Infinity && !trailingChanged) {
        if (viewportResized) this.schedule();
        return;
      }

      // Write phase: update prefix in place, apply extent once, reposition shifted rows.
      if (minChangedIndex < Infinity) {
        this.updatePrefixFrom(minChangedIndex);
      }
      const total = this.updateExtent();
      if (minChangedIndex < Infinity) {
        for (const [index, row] of this.rows) {
          if (index > minChangedIndex) this._setRowTop(row, this.prefix[index]);
        }
      }
      if (wasStickToBottom) {
        this.viewport.scrollTop = Math.max(0, total + extraHeight - oldClientHeight);
      } else if (anchor < this.prefix.length - 1) {
        const delta = this.prefix[anchor] - oldAnchorOffset;
        if (delta) this.viewport.scrollTop = oldScrollTop + delta;
      }
      this.schedule();
    });
    this.observer.observe(this.viewport);
    this.viewport.addEventListener('scroll', () => {
      const remaining = this.viewport.scrollHeight - this.viewport.clientHeight - this.viewport.scrollTop;
      this.stickToBottom = remaining < 96;
      this.schedule();
    }, { passive: true });
    this.viewport.addEventListener('focusout', () => {
      this.schedule();
    });
  }

  _setRowTop(row, top) {
    if (this.rowTops.get(row) === top) return;
    this.rowTops.set(row, top);
    row.style.top = `${top}px`;
  }

  scrollOffset() {
    return Math.max(0, this.viewport.getBoundingClientRect().top - this.list.getBoundingClientRect().top);
  }

  heightAt(index) {
    const turn = this.getTurns()[index];
    const key = turn?.id ? String(turn.id) : `index:${index}`;
    return this.heights.get(key) || MESSAGE_ROW_ESTIMATE;
  }

  indexAt(offset) {
    const n = this.getTurns().length;
    if (!n) return 0;
    let lo = 0, hi = n;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (this.prefix[mid + 1] < offset) lo = mid + 1;
      else hi = mid;
    }
    return Math.min(n - 1, lo);
  }

  updatePrefixFrom(startIndex = 0) {
    const turns = this.getTurns();
    const n = turns.length;
    if (this.lastAssistantTurnCount !== n) {
      this.lastAssistantIndex = turns.findLastIndex(turn => turn.role === 'assistant');
      this.lastAssistantTurnCount = n;
    }
    if (this.prefix.length !== n + 1) {
      const next = new Float64Array(n + 1);
      const copyLen = Math.min(Math.max(0, startIndex) + 1, this.prefix.length, n + 1);
      if (copyLen > 0) next.set(this.prefix.subarray(0, copyLen));
      this.prefix = next;
    }
    const from = Math.max(0, Math.min(startIndex, n));
    for (let i = from; i < n; i++) {
      this.prefix[i + 1] = this.prefix[i] + this.heightAt(i) + MESSAGE_ROW_GAP;
    }
  }

  rebuildPrefix() {
    this.updatePrefixFrom(0);
    this.updateExtent();
  }

  _computeExtent(n, trailing) {
    if (trailing !== this._lastTrailingRow) {
      this._lastTrailingRow = trailing;
      this._lastTrailingTop = -1;
      if (!trailing) this.trailingHeight = 0;
    }
    const trailingTop = this.prefix[n] || 0;
    const historyHeight = Math.max(0, trailingTop - (n ? MESSAGE_ROW_GAP : 0));
    const total = trailing ? trailingTop + this.trailingHeight : historyHeight;
    return { trailingTop, total };
  }

  _applyExtent(trailing, trailingTop, total) {
    if (trailing && this._lastTrailingTop !== trailingTop) {
      this._lastTrailingTop = trailingTop;
      trailing.style.top = `${trailingTop}px`;
    }
    if (this._lastListHeight !== total) {
      this._lastListHeight = total;
      this.list.style.height = `${total}px`;
    }
    return total;
  }

  updateExtent() {
    const n = this.getTurns().length;
    const trailing = this.getTrailingRow();
    const { trailingTop, total } = this._computeExtent(n, trailing);
    return this._applyExtent(trailing, trailingTop, total);
  }

  scheduleExtentUpdate({ stickToBottom = false } = {}) {
    if (stickToBottom && this.stickToBottom) {
      this._pendingScrollToBottom = true;
    }
    this.schedule();
  }

  disposeRow(index, row) {
    this.beforeDispose(row);
    row.remove();
    this.observer?.unobserve(row);
    this.rowTops.delete(row);
    this.rows.delete(index);
  }

  clearRows() {
    for (const [index, row] of [...this.rows]) this.disposeRow(index, row);
    this.rows.clear();
    // The streaming preview is owned by the request, not by history rows.
    this.range = { start: -1, end: -1 };
  }

  schedule() {
    if (this.raf) return;
    this.raf = requestAnimationFrame(() => {
      this.raf = 0;
      this.render();
    });
  }

  render(force = false) {
    const { viewport, list } = this;
    if (!viewport || !list) return;
    const turns = this.getTurns();
    const n = turns.length;
    const trailing = this.getTrailingRow();

    // Pure calculation: keep prefix up to date without mutating DOM.
    if (this.prefix.length !== n + 1) this.updatePrefixFrom(0);
    const { trailingTop, total: totalHeight } = this._computeExtent(n, trailing);

    // Read phase: execute all layout getters once before any DOM/style writes.
    const wantBottomScroll = this._pendingScrollToBottom && this.stickToBottom;
    const scrollOff = n ? this.scrollOffset() : 0;
    const viewportHeight = (n || wantBottomScroll) ? viewport.clientHeight : 0;
    const oldScrollHeight = wantBottomScroll ? viewport.scrollHeight : 0;
    const extraHeight = (wantBottomScroll && this._lastListHeight >= 0 && oldScrollHeight > viewportHeight)
      ? Math.max(0, oldScrollHeight - this._lastListHeight)
      : 0;
    const focusedRow = n ? document.activeElement?.closest?.('#messageList .msg-row') : null;

    // Write phase: zero layout reads below this point.
    this._applyExtent(trailing, trailingTop, totalHeight);
    if (!n) {
      this.clearRows();
      this.range = { start: 0, end: 0 };
      if (wantBottomScroll) {
        this._pendingScrollToBottom = false;
        viewport.scrollTop = Math.max(0, totalHeight + extraHeight - viewportHeight);
      }
      return;
    }

    const effectiveScrollOff = wantBottomScroll
      ? Math.max(scrollOff, totalHeight - viewportHeight)
      : scrollOff;
    const topOffset = Math.max(0, effectiveScrollOff - MESSAGE_ROW_OVERSCAN);
    const bottomOffset = Math.min(totalHeight, effectiveScrollOff + viewportHeight + MESSAGE_ROW_OVERSCAN);
    const start = this.indexAt(topOffset);
    const end = Math.min(n, this.indexAt(bottomOffset) + 1);
    const focusedIndex = Number(focusedRow?.dataset.virtualIndex);
    // Keep only the focused row pinned, not the entire previous viewport.
    const pinned = this.rows.get(focusedIndex) === focusedRow ? focusedIndex : -1;

    for (const [index, row] of [...this.rows]) {
      if ((index < start || index >= end) && index !== pinned) this.disposeRow(index, row);
    }

    // Linear insertion scan in DOM order — avoids per-row filter/sort allocations.
    let cursor = list.firstElementChild;
    for (let i = start; i < end; i++) {
      while (cursor && cursor !== trailing) {
        const cursorIdx = Number(cursor.dataset?.virtualIndex);
        if (Number.isInteger(cursorIdx) && cursorIdx < i) {
          cursor = cursor.nextElementSibling;
        } else {
          break;
        }
      }
      let row = this.rows.get(i);
      if (!row) {
        row = this.renderTurn(turns[i], i === this.lastAssistantIndex && i > 0, n - 1 - i, i);
        row.dataset.virtualIndex = String(i);
        row.dataset.turnKey = String(turns[i].id ?? `index:${i}`);
        this.rows.set(i, row);
        list.insertBefore(row, cursor || trailing || null);
        this.observer?.observe(row);
      } else if (cursor === row) {
        cursor = cursor.nextElementSibling;
      }
      this._setRowTop(row, this.prefix[i]);
    }
    this.range = { start, end };

    if (wantBottomScroll) {
      this._pendingScrollToBottom = false;
      viewport.scrollTop = Math.max(0, totalHeight + extraHeight - viewportHeight);
    }
  }

  syncTail({ dirtyIndices = [], minChangedIndex = Infinity, stickToBottom } = {}) {
    const turns = this.getTurns();
    const oldCount = Math.max(0, this.prefix.length - 1);
    this.lastAssistantIndex = turns.findLastIndex(turn => turn.role === 'assistant');
    this.lastAssistantTurnCount = turns.length;
    const prefixStart = Math.min(minChangedIndex, oldCount);
    this.updatePrefixFrom(Number.isFinite(prefixStart) ? prefixStart : 0);

    for (const index of dirtyIndices) {
      const row = this.rows.get(index);
      if (row) this.disposeRow(index, row);
    }

    if (typeof stickToBottom === 'boolean') {
      this.stickToBottom = stickToBottom;
    }
    if (this.stickToBottom) {
      this._pendingScrollToBottom = true;
    }
    this.render(true);
  }

  reset({ stickToBottom = true, keepMeasurements = false } = {}) {
    const scrollTop = this.viewport.scrollTop;
    this.clearRows();
    if (!keepMeasurements) this.heights.clear();
    const turns = this.getTurns();
    this.lastAssistantIndex = turns.findLastIndex(turn => turn.role === 'assistant');
    this.lastAssistantTurnCount = turns.length;
    this.prefix = new Float64Array(turns.length + 1);
    this._lastListHeight = -1;
    this._lastTrailingTop = -1;
    this._pendingScrollToBottom = false;
    this.stickToBottom = stickToBottom;
    this.rebuildPrefix();
    this.viewport.scrollTop = stickToBottom ? this.viewport.scrollHeight : scrollTop;
    this.render(true);
  }

  bottom() {
    if (!this.viewport) return;
    this.stickToBottom = true;
    this.viewport.scrollTop = this.viewport.scrollHeight;
    this.schedule();
  }

  scrollToIndex(index, { alignStart = false } = {}) {
    const turns = this.getTurns();
    if (!Number.isInteger(index) || index < 0 || index >= turns.length) return false;
    this.stickToBottom = false;
    this._pendingScrollToBottom = false;
    this.viewport.scrollTop = this.prefix[index] ?? index * MESSAGE_ROW_ESTIMATE;
    this.render(true);
    if (alignStart) {
      // Let ResizeObserver measure the newly mounted overscan before aligning
      // the requested header. A smooth scroll would target the old estimates.
      const row = this.rows.get(index);
      requestAnimationFrame(() => requestAnimationFrame(() => {
        if (row?.isConnected && !this.stickToBottom) {
          row.scrollIntoView({ behavior: 'instant', block: 'start' });
        }
      }));
      return true;
    }
    requestAnimationFrame(() => {
      const row = this.rows.get(index);
      if (row) row.scrollIntoView({ behavior: 'smooth', block: 'center' });
    });
    return true;
  }
}
