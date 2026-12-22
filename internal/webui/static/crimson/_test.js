// Evaluate via the Edge regression harness on an isolated, idle story.
// The underscore keeps this browser test out of the embedded UI.
(async () => {
  const $ = id => document.getElementById(id);
  const menu = $('inkMenu');
  const input = $('composerInput');
  const host = $('scriptHostFrame');
  const check = (ok, message) => { if (!ok) throw new Error(message); };
  const tick = () => new Promise(resolve => requestAnimationFrame(resolve));
  async function click(id) {
    $(id).click();
    await tick();
    await tick();
  }
  function key(key) {
    document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));
  }
  const active = () => document.activeElement.dataset.action;
  const animates = () => menu.getAnimations({ subtree: true }).length > 0;
  check(!input.value && !$('btnSend').disabled && !menu.open, 'use an isolated story');
  input.value = 'ink test';
  await click('btnAppearance');
  check($('appearancePanel').matches(':popover-open'), 'appearance picker');
  await click('btnCrimson');
  check(menu.open && document.activeElement === $('inkResume'), 'story menu and initial focus');
  if (matchMedia('(prefers-reduced-motion: reduce)').matches) check(!animates(), 'reduced motion');
  key('ArrowUp');
  check(active() === 'btnOpenSettings', 'wrap to final action');
  key('ArrowDown');
  key('ArrowDown');
  check(active() === 'btnOpenLibrary', 'focus library');
  key('Enter');
  await tick();
  check(!menu.open && !$('cardLibraryModal').hidden, 'open library');
  await click('modalCloseBtn');
  check(menu.open && active() === 'btnOpenLibrary', 'return to calling choice');
  key('Home');
  key('Enter');
  check(!menu.open && input.value === 'ink test' && $('scriptHostFrame') === host, 'resume without remount');
  await click('btnOpenLibrary');
  await click('modalCloseBtn');
  check(!menu.open, 'direct library access must not open menu');
  await click('btnAppearance');
  await click('btnCassette');
  check($('appShell').dataset.theme === 'cassette' && $('tapeSeek').offsetWidth > 0, 'switch to deck');
  await click('btnAppearance');
  await click('btnCassette');
  check(['light','dark'].includes($('appShell').dataset.theme) && input.value === 'ink test', 'return to classic');
  input.value = '';
  return 'PASS crimson focus, wrap, confirm, return path, resume, draft, host and theme compatibility';
})()
