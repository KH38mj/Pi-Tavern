// THEME-1 v1 palette packs: restricted color declarations that overlay only
// classic dark/light. The server validates every pack; this module repeats the
// checks before using any value and never treats pack content as markup, CSS,
// HTML, URLs or code.
import { createResourceScope } from './ui-registry.js';
import { createModalDialog } from './modal-dialog.js';

const ENDPOINT = '/api/settings/palettes';
const MAX_PACK_BYTES = 4096;
const MAX_PACKS = 12;
const RESERVED_IDS = new Set(['dark', 'light', 'cassette', 'crimson', 'sky', 'default']);
const ID_PATTERN = /^[a-z][a-z0-9-]{0,31}$/;
const NAME_PATTERN = /^[\u4e00-\u9fffA-Za-z0-9 -]{1,32}$/;
const VERSION_PATTERN = /^\d{1,3}\.\d{1,3}\.\d{1,3}$/;
const COLOR_PATTERN = /^#[0-9a-fA-F]{6}$/;
const SURFACES = { dark: '#1f1c19', light: '#faf7f0' };
const INKS = { dark: '#121110', light: '#fffaf1' };
const MIX = {
  dark: { active: 0.14, fill: 0.15, selection: 0.28 },
  light: { active: 0.1, fill: 0.12, selection: 0.2 }
};
const PACK_KEYS = ['apiVersion', 'id', 'name', 'version', 'resources'];
const STATE_KEYS = ['revision', 'active', 'packs'];
const RESOURCE_KEYS = ['dark', 'light'];

function localError(message) {
  const error = new Error(message);
  error.paletteLocal = true;
  return error;
}

function isPlainObject(value) {
  return !!value && typeof value === 'object' && !Array.isArray(value);
}

function hasExactKeys(value, keys) {
  const own = Object.keys(value);
  return own.length === keys.length && keys.every(key => Object.hasOwn(value, key));
}

function parseHex(hex) {
  return [1, 3, 5].map(offset => parseInt(hex.slice(offset, offset + 2), 16));
}

function rgba(hex, alpha) {
  const [r, g, b] = parseHex(hex);
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

function luminance(hex) {
  const channels = parseHex(hex).map(value => {
    const unit = value / 255;
    return unit <= 0.03928 ? unit / 12.92 : ((unit + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2];
}

function contrast(a, b) {
  const high = Math.max(luminance(a), luminance(b));
  const low = Math.min(luminance(a), luminance(b));
  return (high + 0.05) / (low + 0.05);
}

function validatePalettePack(pack) {
  if (!isPlainObject(pack) || !hasExactKeys(pack, PACK_KEYS)) {
    throw localError('配色数据包含缺失或多余字段');
  }
  if (pack.apiVersion !== 1) throw localError('配色版本不受支持');
  if (typeof pack.id !== 'string' || !ID_PATTERN.test(pack.id) || RESERVED_IDS.has(pack.id)) {
    throw localError('配色 id 不符合规范');
  }
  if (typeof pack.name !== 'string' || !NAME_PATTERN.test(pack.name) || pack.name.trim() !== pack.name) {
    throw localError('配色名称不符合规范');
  }
  if (typeof pack.version !== 'string' || !VERSION_PATTERN.test(pack.version)) {
    throw localError('配色版本号不符合规范');
  }
  if (!isPlainObject(pack.resources) || !hasExactKeys(pack.resources, RESOURCE_KEYS)) {
    throw localError('配色资源字段不符合规范');
  }
  for (const mode of RESOURCE_KEYS) {
    const color = pack.resources[mode];
    if (typeof color !== 'string' || !COLOR_PATTERN.test(color)) {
      throw localError('配色色值不符合规范');
    }
    if (contrast(color, SURFACES[mode]) < 4.5) {
      throw localError('配色对比度未达到 4.5:1');
    }
  }
  return Object.freeze({
    apiVersion: 1,
    id: pack.id,
    name: pack.name,
    version: pack.version,
    resources: Object.freeze({ dark: pack.resources.dark, light: pack.resources.light })
  });
}

function validatePaletteState(raw) {
  if (!isPlainObject(raw) || !hasExactKeys(raw, STATE_KEYS)) {
    throw localError('配色服务返回的设置状态无效');
  }
  if (!Number.isInteger(raw.revision) || raw.revision < 0) {
    throw localError('配色服务返回的设置状态无效');
  }
  if (typeof raw.active !== 'string') throw localError('配色服务返回的设置状态无效');
  if (!Array.isArray(raw.packs) || raw.packs.length > MAX_PACKS) {
    throw localError('配色服务返回的设置状态无效');
  }
  const packs = [];
  const ids = new Set();
  for (const candidate of raw.packs) {
    let pack;
    try {
      pack = validatePalettePack(candidate);
    } catch {
      throw localError('配色服务返回的配色数据无效');
    }
    if (ids.has(pack.id)) throw localError('配色服务返回了重复的配色 id');
    ids.add(pack.id);
    packs.push(pack);
  }
  if (raw.active && (!ids.has(raw.active) || RESERVED_IDS.has(raw.active))) {
    throw localError('配色服务返回的启用项无效');
  }
  return Object.freeze({ revision: raw.revision, active: raw.active, packs: Object.freeze(packs) });
}

function httpStatus(error) {
  const match = /HTTP\s+(\d{3})/.exec(String(error?.message || ''));
  return match ? Number(match[1]) : 0;
}

function describeError(error, fallback) {
  if (error?.paletteLocal) return error.message;
  const status = httpStatus(error);
  if (status === 400) return '配色被拒绝：文件未通过校验，或已存在同 id 配色包';
  if (status === 409) return '配色设置已更新，请重试';
  if (status === 413) return '配色文件超过 4096 字节上限';
  if (status === 404) return '当前服务不支持自定义配色';
  if (status >= 500) return '配色服务暂时不可用，已保留当前配色';
  return fallback;
}

function paletteCss(pack) {
  const rule = mode => {
    const color = pack.resources[mode];
    const mix = MIX[mode];
    return `.app-shell.app-shell[data-theme="${mode}"] { --accent: ${color}; --accent-fill: ${rgba(color, mix.fill)}; --selection: ${rgba(color, mix.selection)}; --active: ${rgba(color, mix.active)}; --accent-ink: ${INKS[mode]}; --role-ribbon: ${color} !important; }`;
  };
  return `${rule('dark')}\n${rule('light')}\n`;
}

function decodeRawPack(text) {
  const raw = String(text);
  if (!raw) throw localError('配色文件为空');
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw localError('配色文件不是合法的 JSON');
  }
  if (!isPlainObject(parsed)) throw localError('配色文件顶层必须是单个 JSON 对象');
  return raw;
}

export function setupPalettes(shell, { api, notify } = {}) {
  if (typeof api !== 'function') throw new TypeError('setupPalettes 需要 api');
  const doc = shell.ownerDocument || document;
  const $ = selector => shell.querySelector(selector);
  const panel = $('#appearancePanel');
  const trigger = $('#btnPalettes');
  const dialog = $('#paletteDialog');
  const closeBtn = $('#paletteClose');
  const fileInput = $('#paletteFile');
  const statusEl = $('#paletteStatus');
  const previewEl = $('#palettePreview');
  const previewName = $('#palettePreviewName');
  const previewMeta = $('#palettePreviewMeta');
  const swatchDark = $('#paletteSwatchDark');
  const swatchLight = $('#paletteSwatchLight');
  const darkHex = $('#paletteDarkHex');
  const lightHex = $('#paletteLightHex');
  const installBtn = $('#paletteInstall');
  const resetBtn = $('#paletteReset');
  const listEl = $('#paletteList');
  const emptyEl = $('#paletteEmpty');
  const toast = typeof notify === 'function' ? notify : () => {};
  const scope = createResourceScope();

  let state = null;
  let previewPack = null;
  let busy = false;
  let disposed = false;
  let previewToken = 0;
  let readToken = 0;
  let styleEl = null;
  let observer = null;
  let listButtons = [];

  function setStatus(text, kind = '') {
    statusEl.textContent = text;
    statusEl.dataset.kind = kind;
  }

  function clearPreview() {
    previewPack = null;
    previewEl.hidden = true;
    previewName.textContent = '';
    previewMeta.textContent = '';
    darkHex.textContent = '';
    lightHex.textContent = '';
    for (const swatch of [swatchDark, swatchLight]) {
      for (const key of ['--palette-sample', '--palette-sample-ink', '--palette-sample-fill']) {
        swatch.style.removeProperty(key);
      }
    }
    try { fileInput.value = ''; } catch { /* The input may be read-only in tests. */ }
    installBtn.disabled = true;
  }

  function resetTransient() {
    previewToken += 1;
    clearPreview();
    setStatus('');
  }

  function activePack() {
    if (!state || !state.active) return null;
    return state.packs.find(pack => pack.id === state.active) || null;
  }

  function removeStyle() {
    if (!styleEl) return;
    styleEl.remove();
    styleEl = null;
  }

  function syncApplied() {
    if (disposed) return;
    const pack = activePack();
    const theme = shell.dataset.theme;
    const classic = theme === 'dark' || theme === 'light';
    if (!pack || !classic) {
      removeStyle();
      return;
    }
    if (!styleEl) {
      styleEl = doc.createElement('style');
      styleEl.id = 'paletteOverride';
      styleEl.setAttribute('data-palette-style', 'true');
    }
    styleEl.textContent = paletteCss(pack);
    const host = doc.head || doc.body;
    if (host && styleEl.parentElement !== host) host.appendChild(styleEl);
  }

  function updateButtons() {
    installBtn.disabled = busy || !previewPack || !state;
    resetBtn.disabled = busy || !state || state.active === '';
    for (const entry of listButtons) entry.button.disabled = busy || entry.alwaysDisabled;
  }

  function setBusy(next) {
    busy = !!next;
    updateButtons();
  }

  function renderPreview(pack) {
    previewPack = pack;
    previewEl.hidden = false;
    previewName.textContent = pack.name;
    previewMeta.textContent = `${pack.id} · v${pack.version} · 安装后不会自动启用`;
    darkHex.textContent = pack.resources.dark;
    lightHex.textContent = pack.resources.light;
    const samples = [
      [swatchDark, pack.resources.dark, 'dark'],
      [swatchLight, pack.resources.light, 'light']
    ];
    for (const [swatch, color, mode] of samples) {
      swatch.style.setProperty('--palette-sample', color);
      swatch.style.setProperty('--palette-sample-ink', INKS[mode]);
      swatch.style.setProperty('--palette-sample-fill', rgba(color, MIX[mode].fill));
    }
    updateButtons();
  }

  function renderList() {
    listButtons = [];
    const fragment = doc.createDocumentFragment();
    const packs = state?.packs || [];
    if (!packs.length) {
      const emptyText = state ? '尚未安装配色包' : '尚未读取配色设置';
      listEl.replaceChildren();
      if (emptyEl) {
        emptyEl.textContent = emptyText;
        emptyEl.hidden = false;
        listEl.hidden = true;
      } else {
        listEl.hidden = false;
        const empty = doc.createElement('li');
        empty.className = 'palette-empty';
        empty.textContent = emptyText;
        fragment.append(empty);
        listEl.replaceChildren(fragment);
      }
      updateButtons();
      return;
    }
    if (emptyEl) {
      emptyEl.hidden = true;
      emptyEl.textContent = '';
    }
    listEl.hidden = false;
    for (const pack of packs) {
      const active = state.active === pack.id;
      const item = doc.createElement('li');
      item.className = 'palette-item';
      const info = doc.createElement('div');
      info.className = 'palette-item-info';
      const title = doc.createElement('strong');
      title.textContent = pack.name;
      const meta = doc.createElement('span');
      meta.className = 'palette-meta';
      meta.textContent = `${pack.id} · v${pack.version}${active ? ' · 已启用' : ''}`;
      info.append(title, meta);
      const actions = doc.createElement('div');
      actions.className = 'palette-item-actions';
      const enable = doc.createElement('button');
      enable.type = 'button';
      enable.textContent = active ? '已启用' : '启用';
      enable.setAttribute('aria-pressed', String(active));
      enable.setAttribute('aria-label', active ? `已启用配色 ${pack.name}` : `启用配色 ${pack.name}`);
      enable.addEventListener('click', () => selectPack(pack));
      const remove = doc.createElement('button');
      remove.type = 'button';
      remove.textContent = '卸载';
      remove.setAttribute('aria-label', `卸载配色 ${pack.name}`);
      remove.addEventListener('click', () => removePack(pack));
      actions.append(enable, remove);
      item.append(info, actions);
      fragment.append(item);
      listButtons.push({ button: enable, alwaysDisabled: active }, { button: remove, alwaysDisabled: false });
    }
    listEl.replaceChildren(fragment);
    updateButtons();
  }

  function readState(raw) {
    return validatePaletteState(raw);
  }

  async function refreshState({ report = false } = {}) {
    const token = ++readToken;
    try {
      const next = readState(await api('settings/palettes'));
      if (disposed || token !== readToken) return false;
      state = next;
      syncApplied();
      renderList();
      return true;
    } catch (error) {
      if (report && !disposed && token === readToken && dialog.open) {
        setStatus(describeError(error, '读取配色设置失败，已保留当前界面'), 'error');
      }
      return false;
    }
  }

  async function decodeFile(file) {
    if (!file || typeof file.name !== 'string' || !/\.(ptui|json)$/i.test(file.name)) {
      throw localError('只能导入单个 .ptui 或 .json 配色文件');
    }
    if (file.size > MAX_PACK_BYTES) throw localError('配色文件超过 4096 字节上限');
    let bytes;
    try {
      bytes = new Uint8Array(await file.arrayBuffer());
    } catch {
      throw localError('无法读取配色文件');
    }
    if (!bytes.length) throw localError('配色文件为空');
    if (bytes.length > MAX_PACK_BYTES) throw localError('配色文件超过 4096 字节上限');
    if (bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) {
      throw localError('配色文件必须是 UTF-8 且不能带 BOM');
    }
    let text;
    try {
      text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    } catch {
      throw localError('配色文件不是有效的 UTF-8 文本');
    }
    return decodeRawPack(text);
  }

  // Wrap the uploaded raw text as the value of the single preview field so the
  // server's strict JSON parser still sees duplicate keys instead of a
  // browser-collapsed object. The raw text was already verified to be one JSON
  // object above, so it cannot contribute another top-level request field.
  async function requestPreview(raw) {
    let response;
    try {
      response = await fetch(ENDPOINT, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: `{"action":"preview","pack":${raw}}`
      });
    } catch {
      throw localError('无法连接配色服务');
    }
    if (!response.ok) throw localError(describeError({ message: `HTTP ${response.status}` }, '配色预览失败'));
    let data;
    try {
      data = await response.json();
    } catch {
      throw localError('配色服务返回了无效响应');
    }
    if (!isPlainObject(data) || !hasExactKeys(data, ['pack'])) {
      throw localError('配色服务返回了无效响应');
    }
    try {
      return validatePalettePack(data.pack);
    } catch (error) {
      throw localError(error?.paletteLocal ? error.message : '配色服务返回的配色数据未通过校验');
    }
  }

  async function onFileChange() {
    const file = fileInput.files?.[0];
    const token = ++previewToken;
    if (!file) return;
    clearPreview();
    setStatus('正在校验并生成预览…');
    try {
      const raw = await decodeFile(file);
      if (disposed || token !== previewToken) return;
      const pack = await requestPreview(raw);
      if (disposed || token !== previewToken) return;
      renderPreview(pack);
      setStatus('预览已就绪，尚未安装', 'ok');
    } catch (error) {
      if (disposed || token !== previewToken) return;
      clearPreview();
      setStatus(describeError(error, '配色预览失败，请检查文件后重试'), 'error');
    }
  }

  async function mutate(body, successMessage) {
    if (disposed || busy || !state) return false;
    setBusy(true);
    try {
      const next = readState(await api('settings/palettes', { ...body, revision: state.revision }));
      if (disposed) return false;
      state = next;
      syncApplied();
      renderList();
      setStatus(successMessage, 'ok');
      toast(successMessage);
      return true;
    } catch (error) {
      if (disposed) return false;
      if (httpStatus(error) === 409) {
        const conflict = '配色设置已在别处更新，已刷新列表，请重试';
        setStatus(conflict, 'error');
        toast(conflict);
        await refreshState({ report: false });
        return false;
      }
      const message = describeError(error, '配色操作失败，已保留当前配色');
      setStatus(message, 'error');
      toast(message);
      return false;
    } finally {
      if (!disposed) setBusy(false);
    }
  }

  async function installPreview() {
    if (!previewPack || busy) return;
    if (state?.packs.some(p => p.id === previewPack.id)) {
      setStatus('已安装相同 ID 的配色。要替换它，请先卸载旧版。', 'error');
      return;
    }
    const pack = previewPack;
    const ok = await mutate({ action: 'install', pack }, `已安装「${pack.name}」，尚未启用`);
    if (ok && previewPack === pack) {
      clearPreview();
      updateButtons();
    }
  }

  async function selectPack(pack) {
    if (busy || !state || state.active === pack.id) return;
    await mutate({ action: 'select', id: pack.id }, `已启用配色「${pack.name}」`);
  }

  async function resetPalette() {
    if (busy || !state || state.active === '') return;
    await mutate({ action: 'select', id: '' }, '已恢复默认配色');
  }

  async function removePack(pack) {
    if (busy || !state) return;
    const wasActive = state.active === pack.id;
    await mutate({ action: 'remove', id: pack.id }, wasActive ? `已卸载配色「${pack.name}」并恢复默认` : `已卸载配色「${pack.name}」`);
  }

  const modalCtrl = createModalDialog(dialog, {
    doc,
    initialFocus: () => closeBtn,
    fallbackOpener: () => doc.getElementById('btnAppearance') || $('#btnAppearance'),
    onClose: () => {
      if (disposed) return;
      previewToken += 1;
      clearPreview();
      setStatus('');
    }
  });

  async function openDialog() {
    if (disposed || dialog.open || busy) return;
    resetTransient();
    renderList();
    modalCtrl.open({ opener: trigger });
    setBusy(true);
    await refreshState({ report: true });
    if (!disposed) setBusy(false);
  }

  function closeDialog() {
    modalCtrl.close();
  }

  scope.listen(trigger, 'click', () => {
    if (disposed) return;
    if (panel?.matches?.(':popover-open')) panel.hidePopover();
    openDialog();
  });
  scope.listen(closeBtn, 'click', closeDialog);
  scope.listen(fileInput, 'change', () => { onFileChange(); });
  scope.listen(installBtn, 'click', () => { installPreview(); });
  scope.listen(resetBtn, 'click', () => { resetPalette(); });
  scope.add(() => modalCtrl.dispose());

  const view = doc.defaultView || globalThis;
  const Observer = view.MutationObserver || globalThis.MutationObserver;
  if (typeof Observer === 'function') {
    observer = new Observer(() => syncApplied());
    observer.observe(shell, { attributes: true, attributeFilter: ['data-theme'] });
  }

  renderList();
  clearPreview();
  void refreshState();

  return {
    dispose() {
      if (disposed) return;
      disposed = true;
      previewToken += 1;
      try { observer?.disconnect(); } catch { /* Continue teardown. */ }
      observer = null;
      try { closeDialog(); } catch { /* The dialog may not be open. */ }
      scope.dispose();
      removeStyle();
      listButtons = [];
    }
  };
}
