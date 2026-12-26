// Shared WAI-ARIA APG Tablist roving-tabindex and arrow-key navigation helper.

export function initTablist(tablistEl, options = {}) {
  if (!tablistEl) return { sync() {}, dispose() {} };
  const {
    getTabs = () => [...tablistEl.querySelectorAll('[role="tab"]:not([hidden]):not(:disabled)')],
    onSelect = () => {}
  } = options;

  function sync() {
    const tabs = getTabs();
    if (!tabs.length) return;
    let activeIdx = tabs.findIndex(t => t.getAttribute('aria-selected') === 'true');
    if (activeIdx < 0) activeIdx = 0;
    tabs.forEach((tab, idx) => {
      tab.setAttribute('tabindex', idx === activeIdx ? '0' : '-1');
    });
  }

  function handleKeydown(e) {
    const tabs = getTabs();
    if (!tabs.length) return;
    const currentIdx = tabs.indexOf(e.target);
    if (currentIdx < 0) return;

    let nextIdx = -1;
    if (e.key === 'ArrowRight') nextIdx = (currentIdx + 1) % tabs.length;
    else if (e.key === 'ArrowLeft') nextIdx = (currentIdx - 1 + tabs.length) % tabs.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = tabs.length - 1;
    else return;

    e.preventDefault();
    const nextTab = tabs[nextIdx];
    if (!nextTab) return;
    onSelect(nextTab, nextIdx);
    sync();
    // Re-query in case onSelect re-rendered the tablist (e.g. dynamic canvas tabs).
    const updatedTabs = getTabs();
    const focusTarget = updatedTabs[nextIdx] || nextTab;
    if (focusTarget && typeof focusTarget.focus === 'function') {
      focusTarget.focus({ preventScroll: true });
    }
  }

  tablistEl.addEventListener('keydown', handleKeydown);
  sync();

  return {
    sync,
    dispose() {
      tablistEl.removeEventListener('keydown', handleKeydown);
    }
  };
}
