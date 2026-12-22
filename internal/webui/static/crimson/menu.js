// The command screen only dispatches existing UI actions. Opening it must
// never rebuild history, steal a draft, or reload a card's script host.
export function setupCrimson(shell) {
  const $ = id => document.getElementById(id);
  const dialog = $('inkMenu');
  const choices = [...$('inkChoices').querySelectorAll('button')];
  const resume = $('inkResume');
  const cut = $('inkCut');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  let current = null, sessionId = null, returnChoice = null;
  const enabled = () => shell.dataset.theme === 'crimson';

  function highlight(choice) {
    $('inkHint').textContent = choice.dataset.hint;
    if (current === choice) return;
    current?.classList.remove('is-current');
    current = choice;
    choice.classList.add('is-current');
  }

  function open(previous) {
    if (!enabled() || dialog.open || !$('cardLibraryModal').hidden || !$('settingsModal').hidden) return;
    resume.hidden = !sessionId;
    cut.classList.remove('play');
    resume.dataset.hint = $('storySessionName').textContent;
    const first = previous || choices.find(b => !b.hidden);
    dialog.showModal();
    highlight(first);
    first.focus({ preventScroll: true });
  }

  // Only a child launched from this menu returns here. A card chosen in the
  // library must take the user straight into the story.
  function backFrom(action, enteringStory = false) {
    if (returnChoice?.dataset.action !== action) return;
    const previous = returnChoice;
    returnChoice = null;
    if (!enteringStory) requestAnimationFrame(() => open(previous));
  }

  choices.forEach((choice, i) => {
    choice.style.setProperty('--index', i);
    choice.addEventListener('focus', () => highlight(choice));
    choice.addEventListener('pointermove', event => {
      if (event.pointerType === 'mouse' && current !== choice) choice.focus({ preventScroll: true });
    });
    choice.addEventListener('click', () => {
      const action = choice.dataset.action;
      returnChoice = ['btnOpenLibrary', 'btnOpenSettings'].includes(action) ? choice : null;
      dialog.close();
      // Let the underlying action run in the same user activation, including
      // native pickers. Never wait on an animation or its completion event.
      if (!reduced.matches && !action?.startsWith('btnImport')) {
        cut.firstElementChild.textContent = choice.querySelector('span').textContent;
        cut.classList.add('play');
      }
      if (action) $(action).click();
    });
  });
  cut.addEventListener('animationend', () => cut.classList.remove('play'));
  $('inkBack').addEventListener('click', () => dialog.close());
  $('btnInkMenu').addEventListener('click', () => open());
  dialog.addEventListener('keydown', e => {
    e.stopPropagation();
    if (e.isComposing) return;
    if (e.key === 'Enter') {
      e.preventDefault();
      if (!e.repeat) e.target.closest('button')?.click();
      return;
    }
    const step = { ArrowDown: 1, ArrowRight: 1, ArrowUp: -1, ArrowLeft: -1 }[e.key];
    if (!step && e.key !== 'Home' && e.key !== 'End') return;
    e.preventDefault();
    const list = choices.filter(b => !b.hidden);
    const next = e.key === 'Home' ? 0 : e.key === 'End' ? list.length - 1 :
      (list.indexOf(current) + step + list.length) % list.length;
    list[next].focus();
  });
  document.addEventListener('keydown', e => {
    if (enabled() && e.altKey && e.code === 'KeyM' && !e.repeat && !e.isComposing) {
      e.preventDefault();
      open();
    }
  });
  // A file dropped on the art still uses the normal workspace drop handler.
  dialog.addEventListener('dragenter', e => {
    if (e.dataTransfer?.types.includes('Files')) dialog.close();
  });

  function sync(id, sending) {
    const changed = id !== sessionId;
    sessionId = id;
    shell.classList.toggle('ink-writing', sending);
    if (!changed || !enabled()) return;
    if (dialog.open) dialog.close();
    if (id && !reduced.matches) {
      $('storyMasthead').animate([
        { clipPath: 'polygon(0 0, 0 0, 0 100%, 0 100%)', transform: 'translateX(-24px)' },
        { clipPath: 'polygon(0 0, 100% 0, 100% 100%, 0 100%)', transform: 'translateX(0)' }
      ], { duration: 235, easing: 'cubic-bezier(.15,.85,.25,1)' });
    }
  }
  return { open, sync, backFrom };
}
