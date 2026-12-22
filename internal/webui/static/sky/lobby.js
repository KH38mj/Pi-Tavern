// A presentation layer over the existing workspace actions. The lobby has
// no saved game state of its own and never submits a message.
import { UI_THEME_API_VERSION, createResourceScope } from '../ui-registry.js';

export function setupSky(shell, scenes, status, ui) {
  const $ = id => document.getElementById(id);
  const lobby = $('skyLobby');
  const focus = $('skyFocus');
  const quote = $('skyQuote');
  const transition = $('skyTransition');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  const scope = createResourceScope();
  const ripples = new Set();
  let enabled = false, disposed = false, timer, returnTo, line = 0;
  const isActive = () => enabled && !disposed;
  const lines = ['今天，想把故事寄去哪里？', '看！海那边有一艘白色的船。', '给未来的信，我也会好好保管的。'];

  function clock() {
    const now = new Date();
    $('skyClock').textContent = now.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
  }
  function photo(on) {
    lobby.classList.toggle('sky-photo', on);
    focus.setAttribute('aria-pressed', String(on));
    focus.title = on ? '显示界面' : '隐藏界面';
    focus.setAttribute('aria-label', focus.title);
    if (on) focus.focus({ preventScroll: true });
  }
  function open(previous) {
    if (!isActive() || lobby.open || !$('cardLibraryModal').hidden || !$('settingsModal').hidden) return;
    const { player, active, cards, saves } = status();
    $('skyUser').textContent = player;
    $('skyCards').textContent = cards;
    $('skySaves').textContent = saves;
    $('skyStart').querySelector('span').textContent = active ? '继续故事' : '开始故事';
    $('skyRecent').textContent = active?.title || (cards ? '选择一张角色卡' : '从角色卡库出发');
    quote.textContent = lines[line];
    photo(false);
    clock();
    clearInterval(timer);
    timer = setInterval(clock, 15000);
    transition.classList.remove('fly');
    lobby.showModal();
    (previous || $('skyStart')).focus({ preventScroll: true });
  }
  function backFrom(action, enteringStory) {
    if (returnTo?.action !== action) return;
    const { button } = returnTo;
    returnTo = null;
    if (!enteringStory) requestAnimationFrame(() => open(button));
  }
  function fly() {
    if (!reduced.matches) transition.classList.add('fly');
  }
  scope.listen(transition, 'animationend', () => transition.classList.remove('fly'));
  scope.listen($('btnSkyLobby'), 'click', () => open());
  scope.listen(focus, 'click', () => photo(!lobby.classList.contains('sky-photo')));
  scope.listen(quote, 'click', () => {
    line = (line + 1) % lines.length;
    quote.textContent = lines[line];
    if (!reduced.matches) quote.animate([{ scale: '.94', opacity: .4 }, { scale: '1', opacity: 1 }], { duration: 170 });
  });
  scope.listen(lobby, 'close', () => { if (!lobby.open) clearInterval(timer); });
  scope.listen(lobby, 'keydown', e => {
    if (e.key !== 'Escape' || !lobby.classList.contains('sky-photo')) return;
    e.preventDefault();
    photo(false);
  });
  scope.listen(lobby, 'dragenter', e => {
    if (e.dataTransfer?.types.includes('Files')) lobby.close();
  });
  scope.listen(lobby, 'click', e => {
    const button = e.target.closest('[data-sky]');
    if (!button) return;
    let action = button.dataset.sky;
    const { active } = status();
    lobby.close();
    if (action === 'back') return;
    if (!action.startsWith('btnImport')) fly();
    if (action === 'start' || action === 'talk') {
      scenes.showStage(action === 'start');
      if (active) return;
      action = action === 'talk' ? 'btnNewScratch' : 'btnOpenLibrary';
    } else if (action === 'btnNewScratch') scenes.showStage(true);
    if (action === 'archive') {
      if (shell.classList.contains('left-collapsed')) ui.run('btnToggleLeft');
      $('sidebarSearch').focus();
      return;
    }
    if (action === 'btnTopbarPersona' && !$('personaDrawer').hidden) return;
    if (action === 'btnOpenLibrary' || action === 'btnOpenSettings') returnTo = { action, button };
    ui.run(action);
  });
  scope.listen(document, 'keydown', e => {
    if (isActive() && e.altKey && e.code === 'KeyM' && !e.repeat && !e.isComposing) {
      e.preventDefault();
      if (lobby.open) lobby.close();
      else open();
    }
  });
  // A short expanding ring follows the pointer without delaying the action.
  scope.listen(shell, 'pointerdown', e => {
    if (!isActive() || reduced.matches || e.button !== 0 || !e.target.closest('button')) return;
    const ripple = document.createElement('i');
    ripple.className = 'sky-ripple';
    ripple.style.left = e.clientX + 'px';
    ripple.style.top = e.clientY + 'px';
    (lobby.open ? lobby : shell).append(ripple);
    ripples.add(ripple);
    ripple.animate([
      { transform: 'scale(.15)', opacity: 1 },
      { transform: 'scale(1)', opacity: 0 }
    ], { duration: 360, easing: 'ease-out' }).finished.then(() => { ripples.delete(ripple); ripple.remove(); }, () => { ripples.delete(ripple); ripple.remove(); });
  });
  function deactivate() {
    enabled = false;
    returnTo = null;
    clearInterval(timer);
    timer = null;
    transition.classList.remove('fly');
    for (const ripple of ripples) ripple.remove();
    ripples.clear();
    if (lobby.open) lobby.close();
    photo(false);
  }
  function dispose() {
    if (disposed) return;
    disposed = true;
    deactivate();
    scope.dispose();
  }
  return {
    activate() { enabled = true; },
    deactivate, dispose, open, backFrom,
    ready() { open(); }
  };
}

export const skyTheme = {
  id: 'sky',
  label: '晴空通信',
  placeholder: '输入回复…',
  apiVersion: UI_THEME_API_VERSION,
  mount: ({ shell, scenes, status, ui }) => setupSky(shell, scenes, status, ui)
};
