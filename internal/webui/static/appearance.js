// Appearance popover: the host owns preference, registration and switching;
// this module only keeps the menu visuals, trigger label and placeholder in sync.
import { createResourceScope } from './ui-registry.js';

export function setupAppearance(shell, host) {
  const $ = id => document.getElementById(id);
  const panel = $('appearancePanel');
  const trigger = $('btnAppearance');
  const basePlaceholder = $('composerInput').placeholder;
  const options = [...panel.querySelectorAll('[data-style]')];
  const scope = createResourceScope();

  function render() {
    const style = host.getStyle();
    const meta = host.describe(style);
    const label = meta.label || '外观';
    for (const option of options) option.setAttribute('aria-pressed', String(option.dataset.style === style));
    $('appearanceLabel').textContent = label;
    trigger.setAttribute('aria-label', label);
    $('composerInput').placeholder = meta.placeholder || basePlaceholder;
  }

  function place() {
    if (!panel.matches(':popover-open')) return;
    const rect = trigger.getBoundingClientRect();
    panel.style.left = Math.max(8, Math.min(rect.right, innerWidth - 8) - panel.offsetWidth) + 'px';
    panel.style.top = Math.max(8, Math.min(rect.bottom + 6, innerHeight - panel.offsetHeight - 8)) + 'px';
  }
  scope.listen(panel, 'toggle', place);
  scope.listen(window, 'resize', place);
  for (const option of options) {
    scope.listen(option, 'click', () => {
      if (panel.matches(':popover-open')) {
        panel.hidePopover();
        trigger.focus();
      }
      host.select(option.dataset.style);
    });
  }
  scope.listen($('btnThemeToggle'), 'click', () => host.toggleClassic());
  scope.add(host.subscribe(render));
  render();

  return {
    render,
    dispose() { scope.dispose(); }
  };
}
