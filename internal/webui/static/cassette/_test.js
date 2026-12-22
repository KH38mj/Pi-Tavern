// Browser regression for an isolated test profile with a freshly loaded,
// scrollable 40+ turn fixture. Evaluate with browser.js(Path(...).read_text())
// in the Edge harness. The underscore excludes this file from the embedded UI.
(async () => {
  const $ = id => document.getElementById(id);
  const viewport = $('messageViewport');
  const slider = $('tapeSeek');
  const input = $('composerInput');
  const theme = () => $('appShell').dataset.theme;
  const check = (ok, label) => { if (!ok) throw new Error(label); };
  const settle = async () => {
    for (let n = 0; n < 5; n++) await new Promise(requestAnimationFrame);
  };
  const click = async id => { $(id).click(); await settle(); };
  const selected = floor => {
    const box = viewport.getBoundingClientRect();
    const row = $('messageList').querySelector(`[data-floor="${floor}"]`)?.getBoundingClientRect();
    check(row && row.top >= box.top - 1 && row.top < box.bottom, 'visible header #' + floor);
    check(slider.valueAsNumber === floor && Number($('tapePosition').textContent) === floor, 'floor counter');
  };

  check(theme() === 'dark' && !input.value && !$('btnSend').disabled, 'use fresh QA profile');
  await click('btnThemeToggle');
  check(theme() === 'light', 'classic light');
  await click('btnCassette');
  const total = Number(slider.max);
  check(theme() === 'cassette' && total >= 40 && $('tapeNext').disabled, 'initial deck');
  check($('startupStatus').hidden && $('chatThinking').offsetWidth, 'ready with thinking control');
  input.value = 'QA draft';
  const scroll = viewport.scrollTop;
  slider.value = '5';
  slider.dispatchEvent(new Event('input'));
  await settle();
  check(viewport.scrollTop === scroll && Number($('tapePosition').textContent) === 5, 'preview without jumping');
  slider.dispatchEvent(new Event('change'));
  await settle();
  selected(5);
  await click('tapePrev');
  selected(4);
  await click('tapeNext');
  selected(5);
  check($('messageList').childElementCount < total, 'history stays windowed');
  await click('tapeLatest');
  check(slider.valueAsNumber === total && viewport.scrollHeight - viewport.scrollTop <= viewport.clientHeight + 2, 'return to latest');
  const height = viewport.clientHeight;
  await click('tapeFold');
  check(!input.offsetHeight && viewport.clientHeight > height && slider.offsetWidth > 0, 'reading mode');
  await click('tapeFold');
  check(input.offsetHeight && input.value === 'QA draft', 'draft preserved');
  await click('btnCassette');
  check(theme() === 'light' && !slider.offsetWidth && input.value === 'QA draft', 'restore classic');
  input.value = '';
  await click('btnThemeToggle');
  check(theme() === 'dark', 'classic dark');
  return 'PASS cassette preview, seek, stepping, latest, fold, draft and classic themes';
})()
