// The deck is a view over the existing virtual history. Never move a mounted
// turn (it may host a live iframe) or maintain a second copy of the story.
import { UI_THEME_API_VERSION, createResourceScope } from '../ui-registry.js';

export function setupCassette(shell, history, jumpToFloor) {
  const $ = id => document.getElementById(id);
  const composer = $('composerInput');
  const slider = $('tapeSeek');
  const prev = $('tapePrev');
  const next = $('tapeNext');
  const latest = $('tapeLatest');
  const fold = $('tapeFold');
  const { viewport } = history;
  const scope = createResourceScope();
  const atEnd = () => viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 2;
  let enabled = false;
  let disposed = false;
  let frame = 0, pinned = 0, seeking = false;
  let shownFloor = -1, shownCount = -1;
  const count = () => history.getTurns().length;
  const digits = floor => String(floor).padStart(3, '0');

  function display(floor) {
    const total = count();
    if (shownFloor === floor && shownCount === total) return;
    shownFloor = floor;
    shownCount = total;
    slider.max = Math.max(1, total);
    slider.disabled = total < 2;
    slider.value = floor;
    slider.setAttribute('aria-valuetext', total ? `第 ${floor} 楼，共 ${total} 楼` : '暂无消息');
    slider.style.setProperty('--progress', `${total > 1 ? 100 * (floor - 1) / (total - 1) : 0}%`);
    $('tapePosition').textContent = digits(floor);
    $('tapeTotal').textContent = digits(total);
    prev.disabled = floor <= 1;
    next.disabled = floor >= total;
    latest.disabled = !total;
  }

  function followScroll() {
    if (!enabled || frame) return;
    frame = requestAnimationFrame(() => {
      frame = 0;
      if (!enabled || seeking) return;
      const total = count();
      // The first and last few short turns may share one scroll position.
      // Keep the explicit selection until the reader scrolls again.
      const floor = atEnd() ? total : viewport.scrollTop < 2 ? 1 :
        history.indexAt(history.scrollOffset() + viewport.clientHeight / 2) + 1;
      display(Math.min(total, pinned || floor));
    });
  }
  function reset() {
    pinned = 0;
    seeking = false;
    followScroll();
  }
  function markFloor(floor) {
    if (!enabled || floor < 1 || floor > count()) return;
    seeking = false;
    pinned = floor;
    display(floor);
  }
  function expandInput(expanded) {
    fold.setAttribute('aria-expanded', String(expanded));
    fold.title = expanded ? '收起输入区' : '展开输入区';
    fold.setAttribute('aria-label', fold.title);
  }
  function setSending(sending) {
    if (sending) expandInput(true);
    fold.disabled = sending;
    shell.classList.toggle('tape-recording', sending);
  }

  scope.listen(fold, 'click', () => {
    const keepBottom = atEnd();
    const expand = fold.getAttribute('aria-expanded') === 'false';
    expandInput(expand);
    if (keepBottom) history.bottom();
    if (expand) composer.focus();
  });
  scope.listen(prev, 'click', () => jumpToFloor(slider.valueAsNumber - 1));
  scope.listen(next, 'click', () => jumpToFloor(slider.valueAsNumber + 1));
  scope.listen(latest, 'click', () => { history.bottom(); reset(); });
  // Preview the counter while dragging, commit once to avoid mounting every
  // intermediate card panel in long stories.
  scope.listen(slider, 'input', () => { seeking = true; display(slider.valueAsNumber); });
  scope.listen(slider, 'change', () => jumpToFloor(slider.valueAsNumber));
  scope.listen(slider, 'pointercancel', reset);
  scope.listen(slider, 'pointerup', () => {
    // Returning to the original notch can end a drag without a change event.
    requestAnimationFrame(() => { if (seeking) reset(); });
  });
  scope.listen(viewport, 'scroll', followScroll, { passive: true });
  for (const event of ['wheel', 'pointerdown', 'keydown']) {
    scope.listen(viewport, event, () => { pinned = 0; }, { passive: true });
  }
  const observer = new ResizeObserver(followScroll);
  observer.observe(history.list);
  observer.observe(viewport);
  scope.add(() => { if (frame) cancelAnimationFrame(frame); frame = 0; });
  scope.add(() => observer.disconnect());

  function deactivate() {
    enabled = false;
    if (frame) cancelAnimationFrame(frame);
    frame = 0;
    seeking = false;
    shell.classList.remove('tape-recording');
  }
  function dispose() {
    if (disposed) return;
    disposed = true;
    deactivate();
    scope.dispose();
  }

  return {
    scrollAlign: 'start',
    activate() {
      enabled = true;
      expandInput(true);
      reset();
    },
    deactivate,
    dispose,
    sync(sessionId, sending) { setSending(sending); },
    reset() { expandInput(true); reset(); },
    markFloor,
    setSending
  };
}

export const cassetteTheme = {
  id: 'cassette',
  label: '磁带未来主义',
  placeholder: '输入消息…   Shift + Enter 换行',
  repeatToClassic: true,
  apiVersion: UI_THEME_API_VERSION,
  mount: ({ shell, history, jumpToFloor }) => setupCassette(shell, history, jumpToFloor)
};
