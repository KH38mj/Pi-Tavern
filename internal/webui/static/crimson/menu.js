// The command screen only dispatches existing UI actions. Opening it must
// never rebuild history, steal a draft, or reload a card's script host.
import { UI_THEME_API_VERSION, createResourceScope } from '../ui-registry.js';

export function setupCrimson(shell, ui) {
  const $ = id => document.getElementById(id);
  const dialog = $('inkMenu');
  const choices = [...$('inkChoices').querySelectorAll('button')];
  const resume = $('inkResume');
  const cut = $('inkCut');
  const reduced = matchMedia('(prefers-reduced-motion: reduce)');
  const scope = createResourceScope();
  let current = null, sessionId = null, returnChoice = null;
  let enabled = false, disposed = false;
  const active = () => enabled && !disposed;

  function highlight(choice) {
    $('inkHint').textContent = choice.dataset.hint;
    if (current === choice) return;
    current?.classList.remove('is-current');
    current = choice;
    choice.classList.add('is-current');
  }

  function open(previous) {
    if (!active() || dialog.open || !$('cardLibraryModal').hidden || !$('settingsModal').hidden) return;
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
    scope.listen(choice, 'focus', () => highlight(choice));
    scope.listen(choice, 'pointermove', event => {
      if (event.pointerType === 'mouse' && current !== choice) choice.focus({ preventScroll: true });
    });
    scope.listen(choice, 'click', () => {
      const action = choice.dataset.action;
      returnChoice = ['btnOpenLibrary', 'btnOpenSettings'].includes(action) ? choice : null;
      dialog.close();
      // Let the underlying action run in the same user activation, including
      // native pickers. Never wait on an animation or its completion event.
      if (!reduced.matches && !action?.startsWith('btnImport')) {
        cut.firstElementChild.textContent = choice.querySelector('span').textContent;
        cut.classList.add('play');
      }
      if (action) ui.run(action);
    });
  });
  scope.listen(cut, 'animationend', () => cut.classList.remove('play'));
  scope.listen($('inkBack'), 'click', () => dialog.close());
  scope.listen($('btnInkMenu'), 'click', () => open());
  scope.listen(dialog, 'keydown', e => {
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
  scope.listen(document, 'keydown', e => {
    if (active() && e.altKey && e.code === 'KeyM' && !e.repeat && !e.isComposing) {
      e.preventDefault();
      open();
    }
  });
  // A file dropped on the art still uses the normal workspace drop handler.
  scope.listen(dialog, 'dragenter', e => {
    if (e.dataTransfer?.types.includes('Files')) dialog.close();
  });

  function sync(id, sending) {
    const changed = id !== sessionId;
    sessionId = id;
    shell.classList.toggle('ink-writing', sending);
    if (!changed || !active()) return;
    if (dialog.open) dialog.close();
    if (id && !reduced.matches) {
      $('storyMasthead').animate([
        { clipPath: 'polygon(0 0, 0 0, 0 100%, 0 100%)', transform: 'translateX(-24px)' },
        { clipPath: 'polygon(0 0, 100% 0, 100% 100%, 0 100%)', transform: 'translateX(0)' }
      ], { duration: 235, easing: 'cubic-bezier(.15,.85,.25,1)' });
    }
  }
  function activate() { enabled = true; }
  function deactivate() {
    enabled = false;
    returnChoice = null;
    cut.classList.remove('play');
    shell.classList.remove('ink-writing');
    if (dialog.open) dialog.close();
  }
  function dispose() {
    if (disposed) return;
    disposed = true;
    deactivate();
    scope.dispose();
  }
  return { activate, deactivate, dispose, open, sync, backFrom, ready(hasActive) { if (!hasActive) open(); } };
}

export const crimsonTheme = {
  id: 'crimson',
  label: '绯红剧场',
  placeholder: '写下你的行动…',
  apiVersion: UI_THEME_API_VERSION,
  mount: ({ shell, ui }) => setupCrimson(shell, ui)
};
