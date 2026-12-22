// A scene is a full-height turn in the original virtual log. Keeping the
// actual article in place also preserves focused edits and card iframes.
import { createResourceScope } from '../ui-registry.js';

export function setupScenes(shell, history) {
  const $ = id => document.getElementById(id);
  const { viewport, list } = history;
  const nav = $('sceneNav');
  const mode = $('sceneMode');
  const art = $('sceneArt');
  const reply = $('skyReply');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  const choices = new Map();
  const scope = createResourceScope();
  let session, theme, frame, restoreSidebar, seek = 0, logAnchor = null, disposed = false;
  const active = () => !art.hidden;
  const count = () => history.getTurns().length;
  function compose(open) {
    shell.classList.toggle('sky-reading', !open);
    reply.setAttribute('aria-expanded', String(open));
    reply.textContent = open ? '收起' : '回复';
  }
  scope.listen(reply, 'click', () => {
    const expand = reply.getAttribute('aria-expanded') === 'false';
    compose(expand);
    if (expand) $('composerInput').focus();
  });
  const current = () => {
    if (!count()) return -1;
    if (viewport.scrollTop + viewport.clientHeight >= viewport.scrollHeight - 2) return count() - 1;
    return history.indexAt(history.scrollOffset() + viewport.clientHeight / 2);
  };

  function update() {
    if (nav.hidden || frame || disposed) return;
    frame = requestAnimationFrame(() => {
      frame = 0;
      const i = current();
      const total = count();
      const value = String(i + 1).padStart(2, '0') + ' / ' + String(total).padStart(2, '0');
      if ($('scenePosition').value !== value) $('scenePosition').value = value;
      $('scenePrev').disabled = i <= 0;
      $('sceneNext').disabled = $('sceneLast').disabled = i >= total - 1;
    });
  }

  // Snap points only exist for mounted turns. Suspend snapping while the
  // virtual window moves, or a long jump can stop at the last mounted row.
  function jump(index, follow = false, anchor = null) {
    if (index < 0 || index >= count()) return;
    const token = ++seek;
    history.layoutAnchor = anchor && !follow ? index : null;
    viewport.classList.add('scene-seeking');
    const move = () => {
      if (follow) history.bottom();
      else {
        history.stickToBottom = false;
        viewport.scrollTop = history.prefix[index] || 0;
      }
      history.render();
      const mounted = history.rows.get(index);
      if (anchor && mounted && !follow) {
        const view = viewport.getBoundingClientRect(), rect = mounted.getBoundingClientRect();
        const within = rect.height > view.height ? rect.height * anchor.offset : 0;
        const margin = active() ? 0 : Math.max(0, (view.height - rect.height) / 2);
        viewport.scrollTop += rect.top - view.top - margin + within;
      }
    };
    move();
    requestAnimationFrame(() => requestAnimationFrame(() => {
      if (seek !== token) return;
      move();
      viewport.classList.remove('scene-seeking');
      requestAnimationFrame(() => { if (seek === token) history.layoutAnchor = null; });
      const row = history.rows.get(index);
      if (active() && !reduced.matches && row && !row.querySelector('iframe,textarea')) {
        const from = theme === 'sky' ? { translate: '0 10px', opacity: .5 } :
          { translate: '4% -4px', scale: '.94', opacity: .4 };
        row.animate([from, { translate: '0 0', scale: '1', opacity: 1 }],
          { duration: 195, easing: 'cubic-bezier(.16,.8,.3,1.14)' });
      }
      update();
    }));
  }
  function setCollapsed(value) {
    shell.classList.toggle('left-collapsed', value);
    $('btnToggleLeft').setAttribute('aria-expanded', String(!value));
  }
  // Measure *before* changing theme: viewport height, row heights and CSS
  // snap points may all change together. Never derive the old anchor from
  // the new viewport or assume the virtual prefix includes list padding.
  function capture() {
    if (!session || !count()) return null;
    if (history.stickToBottom) return { index: count() - 1, bottom: true };
    const view = viewport.getBoundingClientRect();
    let index = current(), nearest = Infinity, offset = 0;
    for (const [i, row] of history.rows) {
      const rect = row.getBoundingClientRect();
      if (rect.top >= view.bottom || rect.bottom <= view.top) continue;
      const distance = Math.abs(rect.top + rect.bottom - view.top - view.bottom);
      if (distance < nearest) {
        nearest = distance;
        index = i;
        offset = Math.max(0, (view.top - rect.top) / rect.height);
      }
    }
    return { index, bottom: false, offset };
  }
  function layout(anchor = null) {
    const enabled = !!session && (theme === 'crimson' || theme === 'sky');
    const stage = enabled && (choices.get(theme) ?? true);
    // Several short turns can fit at the same scroll position in the log.
    // Keep the chosen turn until the reader actually navigates the history.
    const returning = stage && logAnchor !== null && logAnchor < count();
    const index = returning ? logAnchor : stage !== active() ? current() : -1;
    const bottom = !returning && history.stickToBottom;
    nav.hidden = !enabled;
    const showReply = stage && theme === 'sky';
    if (!showReply) compose(true);
    else if (reply.hidden) compose(!count() || !!$('composerInput').value || !$('composerImagesStrip').hidden);
    reply.hidden = !showReply;
    mode.textContent = theme === 'sky' ? (stage ? '通讯记录' : '剧情模式') : (stage ? '全部记录' : '漫画分镜');
    if (stage !== active()) {
      logAnchor = !stage && enabled ? index : null;
      art.hidden = !stage;
      shell.classList.toggle('in-scene', stage);
      if (stage) {
        restoreSidebar = !shell.classList.contains('left-collapsed');
        setCollapsed(true);
      } else if (restoreSidebar && innerWidth >= 820) setCollapsed(false);
      if (!anchor) jump(index, bottom);
    }
    update();
  }

  scope.listen(mode, 'click', () => {
    choices.set(theme, !active());
    layout();
  });
  scope.listen($('scenePrev'), 'click', () => jump(current() - 1));
  scope.listen($('sceneNext'), 'click', () => jump(current() + 1));
  scope.listen($('sceneLast'), 'click', () => {
    logAnchor = null;
    jump(count() - 1, true);
  });
  for (const event of ['wheel', 'pointerdown', 'keydown']) {
    scope.listen(viewport, event, () => { logAnchor = null; }, { passive: true });
  }
  scope.listen(document, 'keydown', e => {
    if (!active() || e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey || e.isComposing ||
        !(e.target === document.body || e.target === viewport || nav.contains(e.target) || e.target.closest('.topbar button')) ||
        shell.querySelector('dialog[open], :popover-open, .modal-backdrop:not([hidden])')) return;
    if (e.key === 'Enter' && e.target === document.body && !reply.hidden && !reply.disabled) {
      e.preventDefault();
      compose(true);
      $('composerInput').focus();
      return;
    }
    if (!['ArrowLeft', 'ArrowRight'].includes(e.key)) return;
    e.preventDefault();
    jump(current() + (e.key === 'ArrowLeft' ? -1 : 1));
  });
  scope.listen(viewport, 'scroll', update, { passive: true });
  const observer = new ResizeObserver(update);
  observer.observe(list);
  observer.observe(viewport);
  scope.add(() => { if (frame) cancelAnimationFrame(frame); frame = 0; });
  scope.add(() => observer.disconnect());

  // Use the already-loaded local portrait. A text card gets the theme art.
  const portrait = $('storyCharacterPortrait');
  function syncActor() {
    const image = portrait.querySelector('img');
    $('sceneActor').replaceChildren(...(image ? [image.cloneNode()] : []));
  }
  const portraitObserver = new MutationObserver(() => { if (!disposed) syncActor(); });
  portraitObserver.observe(portrait, { childList: true });
  scope.add(() => portraitObserver.disconnect());

  function dispose() {
    if (disposed) return;
    disposed = true;
    seek++;
    history.layoutAnchor = null;
    scope.dispose();
    shell.classList.remove('in-scene', 'sky-reading', 'scene-busy');
    art.hidden = true;
    nav.hidden = true;
    reply.hidden = true;
  }

  return {
    active, update, jump, dispose,
    showStage(on) {
      choices.set(theme, on);
      layout();
    },
    capture,
    syncTheme(anchor) {
      theme = shell.dataset.theme;
      logAnchor = null;
      layout(anchor);
      if (anchor) jump(anchor.index, anchor.bottom, anchor);
    },
    sync(id, busy) {
      if (session !== id) {
        seek++;
        history.layoutAnchor = null;
        viewport.classList.remove('scene-seeking');
      }
      session = id;
      shell.classList.toggle('scene-busy', busy);
      logAnchor = null;
      layout();
      reply.disabled = busy;
      if (busy || !count()) compose(true);
    }
  };
}
