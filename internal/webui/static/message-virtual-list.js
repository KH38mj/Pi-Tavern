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
    this.prefix = new Float64Array(0);
    this.range = { start: -1, end: -1 };
    this.stickToBottom = true;
    this.renderPending = false;
    this.lastAssistantIndex = -1;
    this.lastAssistantTurnCount = -1;
    this.raf = 0;
    this.observer = null;
    this.initialize();
  }

  initialize() {
    if (!this.viewport || !this.list || this.observer) return;
    this.list.classList.add('is-virtualized');
    this.observer = new ResizeObserver(entries => {
      const turns = this.getTurns();
      // During theme reflow the first visible row may itself shrink from a
      // full-screen panel to one line. Keep the selected row, not that edge.
      const anchor = this.layoutAnchor ?? this.indexAt(this.scrollOffset());
      const oldAnchorOffset = this.prefix[anchor] || 0;
      let changed = false;
      for (const entry of entries) {
        if (entry.target === this.viewport) {
          this.schedule();
          continue;
        }
        const row = entry.target;
        if (row === this.getTrailingRow()) {
          changed = true;
          continue;
        }
        const index = Number(row.dataset.virtualIndex);
        if (this.rows.get(index) !== row) continue;
        const turn = turns[index];
        if (!turn || !Number.isInteger(index)) continue;
        const key = turn.id ? String(turn.id) : `index:${index}`;
        const height = Math.max(1, entry.borderBoxSize?.[0]?.blockSize || row.getBoundingClientRect().height);
        if (Math.abs((this.heights.get(key) || MESSAGE_ROW_ESTIMATE) - height) > 1) {
          this.heights.set(key, height);
          changed = true;
        }
      }
      if (!changed) return;
      this.rebuildPrefix();
      this.updateExtent();
      for (const [index, row] of this.rows) row.style.top = `${this.prefix[index]}px`;
      if (this.stickToBottom) this.viewport.scrollTop = Math.max(0, this.viewport.scrollHeight - this.viewport.clientHeight);
      else if (anchor < this.prefix.length - 1) {
        const delta = this.prefix[anchor] - oldAnchorOffset;
        if (delta) this.viewport.scrollTop += delta;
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

  rebuildPrefix() {
    const turns = this.getTurns();
    const n = turns.length;
    if (this.lastAssistantTurnCount !== n) {
      this.lastAssistantIndex = turns.findLastIndex(turn => turn.role === 'assistant');
      this.lastAssistantTurnCount = n;
    }
    this.prefix = new Float64Array(n + 1);
    for (let i = 0; i < n; i++) this.prefix[i + 1] = this.prefix[i] + this.heightAt(i) + MESSAGE_ROW_GAP;
    this.updateExtent();
  }

  updateExtent() {
    const n = this.getTurns().length;
    const trailing = this.getTrailingRow();
    const historyHeight = Math.max(0, (this.prefix[n] || 0) - (n ? MESSAGE_ROW_GAP : 0));
    if (trailing) trailing.style.top = `${this.prefix[n] || 0}px`;
    const total = trailing ? (this.prefix[n] || 0) + trailing.offsetHeight : historyHeight;
    this.list.style.height = `${total}px`;
    return total;
  }

  disposeRow(index, row) {
    this.beforeDispose(row);
    row.remove();
    this.observer?.unobserve(row);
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
    if (this.prefix.length !== n + 1) this.rebuildPrefix();
    const totalHeight = this.updateExtent();
    if (!n) {
      this.clearRows();
      this.range = { start: 0, end: 0 };
      return;
    }
    const topOffset = Math.max(0, this.scrollOffset() - MESSAGE_ROW_OVERSCAN);
    const bottomOffset = Math.min(totalHeight, this.scrollOffset() + viewport.clientHeight + MESSAGE_ROW_OVERSCAN);
    const start = this.indexAt(topOffset);
    const end = Math.min(n, this.indexAt(bottomOffset) + 1);
    const focusedRow = document.activeElement?.closest?.('#messageList .msg-row');
    const focusedIndex = Number(focusedRow?.dataset.virtualIndex);
    // Keep only the focused row pinned, not the entire previous viewport.
    const pinned = this.rows.get(focusedIndex) === focusedRow ? focusedIndex : -1;
    for (const [index, row] of [...this.rows]) {
      if ((index < start || index >= end) && index !== pinned) this.disposeRow(index, row);
    }
    for (let i = start; i < end; i++) {
      let row = this.rows.get(i);
      if (!row) {
        row = this.renderTurn(turns[i], i === this.lastAssistantIndex && i > 0, n - 1 - i, i);
        row.dataset.virtualIndex = String(i);
        row.dataset.turnKey = String(turns[i].id ?? `index:${i}`);
        const next = [...this.rows].filter(([index]) => index > i).sort((a, b) => a[0] - b[0])[0]?.[1];
        this.rows.set(i, row);
        list.insertBefore(row, next || this.getTrailingRow() || null);
        this.observer?.observe(row);
      }
      row.style.top = `${this.prefix[i]}px`;
    }
    this.range = { start, end };
  }

  reset({ stickToBottom = true, keepMeasurements = false } = {}) {
    const scrollTop = this.viewport.scrollTop;
    this.clearRows();
    if (!keepMeasurements) this.heights.clear();
    const turns = this.getTurns();
    this.lastAssistantIndex = turns.findLastIndex(turn => turn.role === 'assistant');
    this.lastAssistantTurnCount = turns.length;
    this.prefix = new Float64Array(turns.length + 1);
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
