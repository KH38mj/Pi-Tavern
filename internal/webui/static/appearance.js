// Keep the classic preference separate: a second press on the deck returns
// to the reader's previous light/dark choice, including on older profiles.
export function setupAppearance(shell, { cassette, crimson, scenes, sky }) {
  const $ = id => document.getElementById(id);
  const panel = $('appearancePanel');
  const trigger = $('btnAppearance');
  const placeholder = $('composerInput').placeholder;
  const options = [...panel.querySelectorAll('[data-style]')];
  let classic = 'dark';
  let initial = 'dark';
  try {
    if (localStorage.getItem('pi-tavern-theme') === 'light') classic = 'light';
    initial = localStorage.getItem('pi-tavern-style') ||
      (localStorage.getItem('pi-tavern-cassette') === 'true' ? 'cassette' : classic);
  } catch { /* A private window can still switch appearances. */ }

  function apply(style, save) {
    if (!options.some(b => b.dataset.style === style)) style = classic;
    if (style === 'light' || style === 'dark') classic = style;
    shell.dataset.theme = style;
    for (const option of options) option.setAttribute('aria-pressed', String(option.dataset.style === style));
    $('appearanceLabel').textContent = { crimson: '绯红剧场', cassette: '磁带未来主义', sky: '晴空通信' }[style] || '外观';
    $('composerInput').placeholder = {
      crimson: '写下你的行动…', cassette: '输入消息…   Shift + Enter 换行', sky: '输入回复…'
    }[style] || placeholder;
    scenes.syncTheme();
    cassette.syncTheme();
    if (!save) return;
    if (preview()) history.replaceState(history.state, '', location.pathname + location.search);
    try {
      localStorage.setItem('pi-tavern-theme', classic);
      localStorage.setItem('pi-tavern-style', style);
      localStorage.setItem('pi-tavern-cassette', String(style === 'cassette'));
    } catch { /* Retain the choice in this window. */ }
    if (style === 'crimson') crimson.open();
    if (style === 'sky') sky.open();
  }

  function place() {
    if (!panel.matches(':popover-open')) return;
    const rect = trigger.getBoundingClientRect();
    panel.style.left = Math.max(8, Math.min(rect.right, innerWidth - 8) - panel.offsetWidth) + 'px';
    panel.style.top = Math.max(8, Math.min(rect.bottom + 6, innerHeight - panel.offsetHeight - 8)) + 'px';
  }
  panel.addEventListener('toggle', place);
  window.addEventListener('resize', place);
  for (const option of options) option.addEventListener('click', () => {
    const style = option.dataset.style;
    if (panel.matches(':popover-open')) {
      panel.hidePopover();
      trigger.focus();
    }
    apply(style === 'cassette' && shell.dataset.theme === style ? classic : style, true);
  });
  $('btnThemeToggle').addEventListener('click', () => apply(shell.dataset.theme === 'light' ? 'dark' : 'light', true));
  // An explicit preview link does not overwrite a saved preference.
  const preview = () => ({ '#crimson': 'crimson', '#sky': 'sky' })[location.hash];
  apply(preview() || initial, false);
  window.addEventListener('hashchange', () => {
    const style = preview();
    if (!style) return;
    for (const id of ['skyLobby', 'inkMenu']) $(id).close();
    apply(style, false);
    if (style === 'sky') sky.open();
    else if ($('btnSend').disabled) crimson.open();
  });
}
