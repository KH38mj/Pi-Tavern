// Desktop sessions get a new loopback port at launch. Keep the preference in
// the app data directory rather than origin-specific localStorage.
export function setupReading(api) {
  const $ = id => document.getElementById(id);
  const panel = $('readingPanel');
  const trigger = $('btnReading');
  const auto = $('readAuto');
  const status = $('readingStatus');
  const style = $('centerPane').style;
  const sliders = [...panel.querySelectorAll('input[type=range]')];
  let available = 0;
  let edited = false;
  let writes = Promise.resolve();
  let revision = 0;
  const units = { width: '%', fontSize: ' px', lineHeight: ' 倍', paragraphGap: ' px', panelWidth: '%' };

  function place() {
    if (!panel.matches(':popover-open')) return;
    const rect = trigger.getBoundingClientRect();
    panel.style.left = `${Math.max(8, Math.min(rect.right, innerWidth - 8) - panel.offsetWidth)}px`;
    panel.style.top = `${Math.max(8, Math.min(rect.bottom + 8, innerHeight - panel.offsetHeight - 8))}px`;
  }
  panel.addEventListener('toggle', place);
  window.addEventListener('resize', place);

  function layout() {
    if (!available) return;
    const scaled = percent => Math.min(available, Math.max(280, available * percent / 100));
    const automatic = auto.getAttribute('aria-pressed') === 'true';
    const width = automatic
      ? Math.min(available, Math.max(720, Math.min(960, available * 0.82)))
      : scaled($('readWidth').valueAsNumber);
    if (automatic) $('readWidth').value = Math.round(width / available * 100);
    style.setProperty('--thread-width', `${width}px`);
    style.setProperty('--panel-width', `${scaled($('readPanelWidth').valueAsNumber)}px`);
    style.setProperty('--read-size', `${$('readSize').value}px`);
    style.setProperty('--read-line', $('readLine').value);
    style.setProperty('--read-gap', `${$('readGap').value}px`);
    for (const slider of sliders) {
      const value = automatic && slider.name === 'width' ? `${Math.round(width)} px` : slider.value + units[slider.name];
      panel.querySelector(`output[for="${slider.id}"]`).value = value;
      slider.setAttribute('aria-valuetext', value);
    }
  }
  // Measure the usable column after sidebars, scrollbars and viewport padding.
  new ResizeObserver(([entry]) => {
    if (available === entry.contentRect.width) return;
    available = entry.contentRect.width;
    layout();
    place();
  }).observe($('messageViewport'));

  function save() {
    edited = true;
    const prefs = Object.fromEntries(sliders.map(s => [s.name, s.valueAsNumber]));
    if (auto.getAttribute('aria-pressed') === 'true') prefs.width = 0;
    status.textContent = '正在保存…';
    const current = ++revision;
    writes = writes.then(async () => {
      if (current !== revision) return;
      try {
        await api('settings/reading', prefs);
        if (current === revision) status.textContent = '已保存 · 所有角色共用';
      } catch {
        if (current === revision) status.textContent = '未能保存，请再试一次';
      }
    });
  }
  panel.addEventListener('input', e => {
    edited = true;
    if (e.target === $('readWidth')) auto.setAttribute('aria-pressed', 'false');
    layout();
  });
  panel.addEventListener('change', save);
  auto.addEventListener('click', () => {
    auto.setAttribute('aria-pressed', String(auto.getAttribute('aria-pressed') !== 'true'));
    layout();
    save();
  });
  $('readReset').addEventListener('click', () => {
    for (const s of sliders) s.value = s.defaultValue;
    auto.setAttribute('aria-pressed', 'true');
    layout();
    save();
  });
  api('settings/reading').then(prefs => {
    if (edited) return;
    auto.setAttribute('aria-pressed', String(prefs.width === 0));
    for (const s of sliders) s.value = prefs[s.name];
    layout();
  }, () => { if (!edited) status.textContent = '读取失败，暂用默认值'; });
}
