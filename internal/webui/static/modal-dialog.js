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
