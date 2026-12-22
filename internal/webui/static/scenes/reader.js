// A scene is a full-height turn in the original virtual log. Keeping the
// actual article in place also preserves focused edits and card iframes.
export function setupScenes(shell, history) {
  const $ = id => document.getElementById(id);
  const { viewport, list } = history;
  const nav = $('sceneNav');
  const mode = $('sceneMode');
  const art = $('sceneArt');
  const reply = $('skyReply');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  const choices = new Map();
  let session, theme, frame, restoreSidebar, seek = 0, logAnchor = null;
  const active = () => !art.hidden;
  const count = () => history.getTurns().length;
  function compose(open) {
    shell.classList.toggle('sky-reading', !open);
    reply.setAttribute('aria-expanded', String(open));
    reply.textContent = open ? '收起' : '回复';
  }
  reply.addEventListener('click', () => {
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
    if (nav.hidden || frame) return;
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
  function jump(index, follow = false) {
    if (index < 0 || index >= count()) return;
    const token = ++seek;
    viewport.classList.add('scene-seeking');
    const move = () => {
      if (follow) history.bottom();
      else {
        history.stickToBottom = false;
        viewport.scrollTop = history.prefix[index] || 0;
      }
      history.render();
    };
    move();
    requestAnimationFrame(() => requestAnimationFrame(() => {
      if (seek !== token) return;
      move();
      viewport.classList.remove('scene-seeking');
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
  function layout() {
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
      jump(index, bottom);
    }
    update();
  }

  mode.addEventListener('click', () => {
    choices.set(theme, !active());
    layout();
  });
  $('scenePrev').addEventListener('click', () => jump(current() - 1));
  $('sceneNext').addEventListener('click', () => jump(current() + 1));
  $('sceneLast').addEventListener('click', () => {
    logAnchor = null;
    jump(count() - 1, true);
  });
  for (const event of ['wheel', 'pointerdown', 'keydown']) {
    viewport.addEventListener(event, () => { logAnchor = null; }, { passive: true });
  }
  document.addEventListener('keydown', e => {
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
  viewport.addEventListener('scroll', update, { passive: true });
  const observer = new ResizeObserver(update);
  observer.observe(list);
  observer.observe(viewport);

  // Use the already-loaded local portrait. A text card gets the theme art.
  const portrait = $('storyCharacterPortrait');
  function syncActor() {
    const image = portrait.querySelector('img');
    $('sceneActor').replaceChildren(...(image ? [image.cloneNode()] : []));
  }
  new MutationObserver(syncActor).observe(portrait, { childList: true });

  return {
    active, update, jump,
    showStage(on) {
      choices.set(theme, on);
      layout();
    },
    syncTheme() {
      theme = shell.dataset.theme;
      logAnchor = null;
      layout();
    },
    sync(id, busy) {
      if (session !== id) {
        seek++;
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
