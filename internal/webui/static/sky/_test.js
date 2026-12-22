// Run on an isolated, idle story with at least three turns, or a fresh
// empty scratch session to check that the two opening prompts never stack.
(async () => {
  const $ = id => document.getElementById(id);
  const shell = $('appShell');
  const lobby = $('skyLobby');
  const host = $('scriptHostFrame');
  const draft = $('composerInput');
  const position = () => parseInt($('scenePosition').value);
  const story = () => shell.classList.contains('in-scene');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
  const check = (ok, label) => { if (!ok) throw new Error(label); };
  async function click(id) {
    $(id).click();
    for (let i = 0; i < 7; i++) await new Promise(requestAnimationFrame);
  }
  check(!draft.value && !$('btnSend').disabled, 'use an idle story');
  await click('btnAppearance');
  await click('btnSky');
  check(lobby.open && document.activeElement === $('skyStart'), 'lobby and focus');
  if (reduced) check(!lobby.getAnimations({ subtree: true }).length, 'reduced lobby motion');
  await click('skyFocus');
  check(lobby.classList.contains('sky-photo') && document.activeElement === $('skyFocus'), 'art view keeps focus');
  await click('skyFocus');
  await click('skyStart');
  check(story() && $('sceneArt').offsetHeight && !lobby.open, 'continue on stage');
  if (reduced) check(!$('skyTransition').getAnimations().length, 'reduced scene transition');
  if (!$('messageList').children.length) {
    check($('sceneIntro').offsetHeight && draft.offsetHeight, 'empty stage');
    await click('btnAppearance');
    await click('btnCrimson');
    await click('inkResume');
    const prompt = document.querySelector('.ink-leader');
    check($('sceneIntro').offsetHeight && !prompt.offsetHeight, 'only the comic introduction');
    await click('sceneMode');
    check(!$('sceneIntro').offsetHeight && prompt.offsetHeight, 'only the log introduction');
    await click('btnAppearance');
    await click('btnCassette');
    check(document.querySelector('.tape-leader').offsetHeight && !prompt.offsetHeight, 'only the cassette introduction');
    return 'PASS empty sky, comic, log and cassette introductions';
  }
  const latest = position();
  check(latest >= 3 && !draft.offsetHeight, 'immersive reading');
  await click('scenePrev');
  check(position() === latest - 1, 'step to previous turn');
  await click('sceneMode');
  check(!story() && draft.offsetHeight, 'open chat');
  await click('sceneMode');
  check(position() === latest - 1, 'same turn after returning from chat');
  await click('sceneLast');
  await click('skyReply');
  check(position() === latest && document.activeElement === draft && draft.offsetHeight, 'resume and reply');
  const thinking = $('chatThinking');
  check(thinking.offsetWidth && thinking.options.length > 1, 'thinking control available');
  if (getComputedStyle($('composerForm')).display === 'grid') {
    const row = el => Math.round(el.getBoundingClientRect().top + el.offsetHeight / 2);
    check(Math.abs(row(thinking) - row($('modelSelect'))) <= 1, 'thinking control stays on model row');
  }
  draft.value = 'sky draft';
  await click('btnSkyLobby');
  lobby.querySelector('[data-sky="talk"]').click();
  check(!lobby.open && !story() && draft.offsetHeight, 'lobby opens chat');
  await click('btnAppearance');
  await click('btnCrimson');
  await click('inkResume');
  check(story() && $('skyReply').hidden && draft.offsetHeight, 'comic mode is independent');
  await click('btnCassette');
  check($('sceneArt').hidden && $('sceneNav').hidden, 'no scene in deck');
  check($('scriptHostFrame') === host && draft.value === 'sky draft', 'preserve host and draft');
  draft.value = '';
  await click('btnCassette');
  return 'PASS sky lobby, scene, chat, return position, reply, focus, draft and switch';
})()
