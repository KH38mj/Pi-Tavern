// A presentation layer over the existing workspace actions. The lobby has
// no saved game state of its own and never submits a message.
export function setupSky(shell, scenes, status) {
  const $ = id => document.getElementById(id);
  const lobby = $('skyLobby');
  const focus = $('skyFocus');
  const quote = $('skyQuote');
  const transition = $('skyTransition');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  const enabled = () => shell.dataset.theme === 'sky';
  let timer, returnTo, line = 0;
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
    if (!enabled() || lobby.open || !$('cardLibraryModal').hidden || !$('settingsModal').hidden) return;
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
  transition.addEventListener('animationend', () => transition.classList.remove('fly'));
  $('btnSkyLobby').addEventListener('click', () => open());
  focus.addEventListener('click', () => photo(!lobby.classList.contains('sky-photo')));
  quote.addEventListener('click', () => {
    line = (line + 1) % lines.length;
    quote.textContent = lines[line];
    if (!reduced.matches) quote.animate([{ scale: '.94', opacity: .4 }, { scale: '1', opacity: 1 }], { duration: 170 });
  });
  lobby.addEventListener('close', () => { if (!lobby.open) clearInterval(timer); });
  lobby.addEventListener('keydown', e => {
    if (e.key !== 'Escape' || !lobby.classList.contains('sky-photo')) return;
    e.preventDefault();
    photo(false);
  });
  lobby.addEventListener('dragenter', e => {
    if (e.dataTransfer?.types.includes('Files')) lobby.close();
  });
  lobby.addEventListener('click', e => {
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
      if (shell.classList.contains('left-collapsed')) $('btnToggleLeft').click();
      $('sidebarSearch').focus();
      return;
    }
    if (action === 'btnTopbarPersona' && !$('personaDrawer').hidden) return;
    if (action === 'btnOpenLibrary' || action === 'btnOpenSettings') returnTo = { action, button };
    $(action).click();
  });
  document.addEventListener('keydown', e => {
    if (enabled() && e.altKey && e.code === 'KeyM' && !e.repeat && !e.isComposing) {
      e.preventDefault();
      if (lobby.open) lobby.close();
      else open();
    }
  });
  // A short expanding ring follows the pointer without delaying the action.
  shell.addEventListener('pointerdown', e => {
    if (!enabled() || reduced.matches || e.button !== 0 || !e.target.closest('button')) return;
    const ripple = document.createElement('i');
    ripple.className = 'sky-ripple';
    ripple.style.left = e.clientX + 'px';
    ripple.style.top = e.clientY + 'px';
    (lobby.open ? lobby : shell).append(ripple);
    ripple.animate([
      { transform: 'scale(.15)', opacity: 1 },
      { transform: 'scale(1)', opacity: 0 }
    ], { duration: 360, easing: 'ease-out' }).finished.then(() => ripple.remove(), () => ripple.remove());
  });
  return { open, backFrom };
}
