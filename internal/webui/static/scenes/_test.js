// Run with an isolated, idle, multi-turn story using the browser harness.
(async () => {
  const $ = id => document.getElementById(id);
  const shell = $('appShell');
  const input = $('composerInput');
  const host = $('scriptHostFrame');
  const turn = () => parseInt($('scenePosition').value);
  const check = (ok, message) => { if (!ok) throw Error(message); };
  async function click(id) {
    $(id).click();
    for (let i = 0; i < 8; i++) await new Promise(requestAnimationFrame);
  }
  check(!input.value && !$('btnSend').disabled, 'use an idle story');
  input.value = 'scene draft';
  await click('btnAppearance');
  await click('btnCrimson');
  await click('inkResume');
  check(shell.classList.contains('in-scene') && turn() > 2, 'start with newest panel');
  const last = turn();
  await click('scenePrev');
  check(turn() === last - 1, 'previous panel');
  const row = document.querySelector('[data-floor="' + turn() + '"]');
  await click('sceneMode');
  check(!shell.classList.contains('in-scene') && row.isConnected, 'log keeps the original article');
  await click('sceneMode');
  await click('sceneLast');
  check(turn() === last, 'return to latest');
  await click('btnAppearance');
  await click('btnCassette');
  check($('sceneNav').hidden && $('sceneArt').hidden && $('tapeSeek').offsetWidth, 'leave scene');
  check(input.value === 'scene draft' && $('scriptHostFrame') === host, 'draft and script host');
  await click('btnThemeToggle');
  input.value = '';
  return 'PASS comic panels, previous, live log, latest, host, draft, leave scene';
})()
