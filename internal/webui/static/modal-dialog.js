// Shared native <dialog> focus lifecycle and backdrop dismissal helper.
// Ensures top-layer modal containment, deterministic initial focus, and
// safe focus restoration back to a visible opener (or fallback trigger).
// The legacy `hidden` flag is mirrored on the dialog so existing browser
// regression scripts and devtools state probes can keep querying visibility.

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'summary',
  '[tabindex]:not([tabindex="-1"])'
].join(', ');

function isFocusableVisible(el) {
  if (!el || typeof el.focus !== 'function') return false;
  if (el.isConnected === false || el.hidden || el.disabled) return false;
  if (typeof el.closest === 'function') {
    if (el.closest('[hidden], [inert]')) return false;
    const pop = el.closest('[popover]');
    if (pop && typeof pop.matches === 'function' && !pop.matches(':popover-open')) return false;
  }
  if (typeof el.getClientRects === 'function' && el.getClientRects().length === 0) return false;
  return true;
}

export function createModalDialog(dialog, options = {}) {
  const {
    initialFocus = null,
    fallbackOpener = null,
    onBeforeOpen = null,
    onClose = null,
    closeOnBackdrop = true,
    doc = dialog?.ownerDocument || document
  } = options;

  let opener = null;
  let closeMeta = undefined;
  if (!dialog.open) dialog.hidden = true;

  function resolveInitialFocus() {
    if (typeof initialFocus === 'function') return initialFocus();
    return initialFocus;
  }

  function restoreFocus() {
    const primary = opener;
    opener = null;
    if (isFocusableVisible(primary)) {
      primary.focus({ preventScroll: true });
      return;
    }
    const fallback = typeof fallbackOpener === 'function' ? fallbackOpener() : fallbackOpener;
    if (isFocusableVisible(fallback)) {
      fallback.focus({ preventScroll: true });
    }
  }

  function handleClose() {
    dialog.hidden = true;
    const meta = closeMeta;
    closeMeta = undefined;
    if (typeof onClose === 'function') onClose(meta);
    restoreFocus();
  }

  function handleKeydown(e) {
    if (!dialog.open) return;
    if (e.key === 'Escape') {
      if (e.isComposing || e.defaultPrevented) return;
      e.preventDefault();
      dialog.close();
      return;
    }
    if (e.key !== 'Tab') return;
    const focusables = typeof dialog.querySelectorAll === 'function'
      ? [...dialog.querySelectorAll(FOCUSABLE_SELECTOR)].filter(isFocusableVisible)
      : [];
    if (focusables.length === 0) {
      e.preventDefault();
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = doc.activeElement;
    const inside = typeof dialog.contains === 'function' ? dialog.contains(active) : focusables.includes(active);
    if (e.shiftKey) {
      if (active === first || !inside) {
        e.preventDefault();
        last.focus();
      }
    } else if (active === last || !inside) {
      e.preventDefault();
      first.focus();
    }
  }

  function handleBackdropClick(e) {
    if (!closeOnBackdrop || !dialog.open || e.target !== dialog) return;
    const surface = dialog.firstElementChild;
    if (surface && surface.classList?.contains('modal-surface')) {
      dialog.close();
      return;
    }
    if (typeof dialog.getBoundingClientRect === 'function') {
      const rect = dialog.getBoundingClientRect();
      if (rect.width > 0 && rect.height > 0) {
        const inside = e.clientX >= rect.left && e.clientX <= rect.right &&
          e.clientY >= rect.top && e.clientY <= rect.bottom;
        if (!inside) dialog.close();
      }
    }
  }

  dialog.addEventListener('close', handleClose);
  dialog.addEventListener('click', handleBackdropClick);
  dialog.addEventListener('keydown', handleKeydown);

  return {
    get isOpen() {
      return !!dialog.open;
    },
    open(openOptions = {}) {
      if (dialog.open) return false;
      opener = openOptions.opener ?? doc.activeElement ?? null;
      if (typeof onBeforeOpen === 'function') onBeforeOpen(openOptions);
      dialog.hidden = false;
      if (typeof dialog.showModal === 'function') dialog.showModal();
      else dialog.open = true;
      const target = resolveInitialFocus();
      if (target && typeof target.focus === 'function') {
        target.focus({ preventScroll: true });
      }
      return true;
    },
    close(meta) {
      if (!dialog.open) return false;
      closeMeta = meta;
      if (typeof dialog.close === 'function') dialog.close();
      else {
        dialog.open = false;
        handleClose();
      }
      dialog.hidden = true;
      return true;
    },
    dispose() {
      dialog.removeEventListener('close', handleClose);
      dialog.removeEventListener('click', handleBackdropClick);
      dialog.removeEventListener('keydown', handleKeydown);
    }
  };
}

// Reusable async <dialog> prompt helper built on createModalDialog.
// Supports confirm, select (clickable + keyboard-navigable option list),
// input (single-line), and editor (multiline textarea) modes with FIFO queuing
// so concurrent Pi extension UI requests always resolve in order.
export function createPromptDialog(dialog, options = {}) {
  const doc = options.doc || dialog?.ownerDocument || document;
  let activeRequest = null;
  let queue = Promise.resolve();
  let initialFocusEl = null;

  const modalCtrl = createModalDialog(dialog, {
    doc,
    closeOnBackdrop: options.closeOnBackdrop ?? true,
    fallbackOpener: options.fallbackOpener ?? null,
    initialFocus: () => initialFocusEl,
    onClose: meta => {
      const req = activeRequest;
      activeRequest = null;
      initialFocusEl = null;
      if (!req) return;
      if (meta && meta.resolved) {
        req.resolve(meta.result);
      } else {
        req.resolve(req.cancelResult);
      }
    }
  });

  function makeEl(tag, cls, text) {
    const el = doc.createElement(tag);
    if (cls) el.className = cls;
    if (text != null) el.textContent = text;
    return el;
  }

  function showRequest(spec) {
    return new Promise(resolve => {
      const mode = spec.mode || 'confirm';
      const titleText = String(spec.title || '').trim() || (
        mode === 'select' ? '请选择' :
        mode === 'input' ? '请输入' :
        mode === 'editor' ? '编辑内容' : '请确认'
      );
      const messageText = String(spec.message || '').trim();
      const confirmLabel = spec.confirmLabel || (mode === 'confirm' ? '确认' : '确定');
      const cancelLabel = spec.cancelLabel || '取消';
      const cancelResult = mode === 'confirm'
        ? { confirmed: false, cancelled: true }
        : { value: null, cancelled: true };

      activeRequest = { resolve, cancelResult };

      const surface = makeEl('div', 'modal-surface prompt-surface');
      const header = makeEl('header', 'modal-header prompt-header');
      const titleId = dialog.getAttribute('aria-labelledby') || 'appPromptTitle';
      const heading = makeEl('h2', 'prompt-title', titleText);
      heading.id = titleId;
      const closeBtn = makeEl('button', 'prompt-close-btn', '×');
      closeBtn.type = 'button';
      closeBtn.setAttribute('aria-label', '关闭对话框');
      closeBtn.addEventListener('click', () => modalCtrl.close({ resolved: false }));
      header.append(heading, closeBtn);

      const body = makeEl('div', 'prompt-body');
      if (messageText) {
        body.append(makeEl('p', 'prompt-message', messageText));
      }

      const footer = makeEl('footer', 'prompt-actions');
      const cancelBtn = makeEl('button', 'prompt-btn-cancel', cancelLabel);
      cancelBtn.type = 'button';
      cancelBtn.addEventListener('click', () => modalCtrl.close({ resolved: false }));

      const submitResult = result => modalCtrl.close({ resolved: true, result });

      if (mode === 'confirm') {
        const okBtn = makeEl('button', `prompt-btn-confirm${spec.danger ? ' is-danger' : ''}`, confirmLabel);
        okBtn.type = 'button';
        okBtn.addEventListener('click', () => submitResult({ confirmed: true, cancelled: false }));
        footer.append(cancelBtn, okBtn);
        initialFocusEl = okBtn;
      } else if (mode === 'select') {
        const opts = Array.isArray(spec.options) ? spec.options.map(v => String(v)) : [];
        let selectedIdx = opts.length ? Math.max(0, opts.indexOf(String(spec.defaultValue ?? ''))) : -1;
        const list = makeEl('div', 'prompt-option-list');
        list.setAttribute('role', 'listbox');
        list.setAttribute('aria-label', titleText);
        const optionBtns = [];

        const updateSelection = (nextIdx, focusIt = false) => {
          if (!optionBtns.length) return;
          selectedIdx = ((nextIdx % optionBtns.length) + optionBtns.length) % optionBtns.length;
          optionBtns.forEach((btn, idx) => {
            const active = idx === selectedIdx;
            btn.classList.toggle('is-selected', active);
            btn.setAttribute('aria-selected', String(active));
            btn.tabIndex = active ? 0 : -1;
          });
          if (focusIt && typeof optionBtns[selectedIdx].focus === 'function') {
            optionBtns[selectedIdx].focus();
          }
        };

        if (!opts.length) {
          body.append(makeEl('p', 'prompt-empty-hint', '没有可选项'));
        } else {
          opts.forEach((opt, idx) => {
            const btn = makeEl('button', 'prompt-option-btn', opt);
            btn.type = 'button';
            btn.setAttribute('role', 'option');
            btn.dataset.optionValue = opt;
            btn.addEventListener('click', () => {
              updateSelection(idx);
              submitResult({ value: opt, cancelled: false });
            });
            btn.addEventListener('keydown', e => {
              if (e.key === 'ArrowDown') {
                e.preventDefault();
                updateSelection(idx + 1, true);
              } else if (e.key === 'ArrowUp') {
                e.preventDefault();
                updateSelection(idx - 1, true);
              } else if (e.key === 'Home') {
                e.preventDefault();
                updateSelection(0, true);
              } else if (e.key === 'End') {
                e.preventDefault();
                updateSelection(opts.length - 1, true);
              } else if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault();
                submitResult({ value: opt, cancelled: false });
              }
            });
            optionBtns.push(btn);
            list.append(btn);
          });
          updateSelection(selectedIdx >= 0 ? selectedIdx : 0, false);
          body.append(list);
        }

        const okBtn = makeEl('button', 'prompt-btn-confirm', confirmLabel);
        okBtn.type = 'button';
        okBtn.disabled = !opts.length;
        okBtn.addEventListener('click', () => {
          if (selectedIdx >= 0 && selectedIdx < opts.length) {
            submitResult({ value: opts[selectedIdx], cancelled: false });
          } else {
            modalCtrl.close({ resolved: false });
          }
        });
        footer.append(cancelBtn, okBtn);
        initialFocusEl = optionBtns[selectedIdx >= 0 ? selectedIdx : 0] || cancelBtn;
      } else if (mode === 'input') {
        const input = makeEl('input', 'prompt-input');
        input.type = 'text';
        input.value = String(spec.defaultValue ?? '');
        if (spec.placeholder) input.placeholder = String(spec.placeholder);
        input.setAttribute('aria-label', titleText);
        const submit = () => submitResult({ value: input.value, cancelled: false });
        input.addEventListener('keydown', e => {
          if (e.key === 'Enter' && !e.isComposing) {
            e.preventDefault();
            submit();
          }
        });
        body.append(input);
        const okBtn = makeEl('button', 'prompt-btn-confirm', confirmLabel);
        okBtn.type = 'button';
        okBtn.addEventListener('click', submit);
        footer.append(cancelBtn, okBtn);
        initialFocusEl = input;
      } else {
        const area = makeEl('textarea', 'prompt-editor');
        area.rows = Math.max(4, Number(spec.rows) || 8);
        area.value = String(spec.prefill ?? spec.defaultValue ?? '');
        if (spec.placeholder) area.placeholder = String(spec.placeholder);
        area.setAttribute('aria-label', titleText);
        const submit = () => submitResult({ value: area.value, cancelled: false });
        area.addEventListener('keydown', e => {
          if ((e.ctrlKey || e.metaKey) && e.key === 'Enter' && !e.isComposing) {
            e.preventDefault();
            submit();
          }
        });
        body.append(area);
        const hint = makeEl('span', 'prompt-shortcut-hint', 'Ctrl/Cmd + Enter 提交');
        const okBtn = makeEl('button', 'prompt-btn-confirm', confirmLabel);
        okBtn.type = 'button';
        okBtn.addEventListener('click', submit);
        footer.append(hint, cancelBtn, okBtn);
        initialFocusEl = area;
      }

      surface.append(header, body, footer);
      if (typeof dialog.replaceChildren === 'function') {
        dialog.replaceChildren(surface);
      } else {
        dialog.children = [surface];
      }
      modalCtrl.open({ opener: spec.opener });
    });
  }

  function enqueue(spec) {
    const task = queue.then(() => showRequest(spec));
    queue = task.then(() => undefined, () => undefined);
    return task;
  }

  return {
    get isOpen() {
      return modalCtrl.isOpen;
    },
    confirm(opts = {}) {
      return enqueue({ ...opts, mode: 'confirm' });
    },
    select(opts = {}) {
      return enqueue({ ...opts, mode: 'select' });
    },
    input(opts = {}) {
      return enqueue({ ...opts, mode: 'input' });
    },
    editor(opts = {}) {
      return enqueue({ ...opts, mode: 'editor' });
    },
    cancelCurrent() {
      if (modalCtrl.isOpen) modalCtrl.close({ resolved: false });
    },
    dispose() {
      modalCtrl.dispose();
    }
  };
}
