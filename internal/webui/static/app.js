import { setupWorld } from './world-panel.js';
import { setupWorldKnowledgePanel } from './world-knowledge-panel.js';
import { createStrictViewController } from './strict-view.js';
import { activityReport } from './activity-report.js';
import { setupCatchup } from './catchup-panel.js';
import { setupMessageAccess } from './message-access.js';
import { setupReading } from './reading.js';
import { setupPalettes } from './palettes.js';
import { setupUIHost } from './ui-host.js';
import { createModalDialog, createPromptDialog } from './modal-dialog.js';
import {
  cloneImmutableImages, buildRetrySnapshot, resolveRetryExecution,
  computeTurnVersion, captureTailState, reconcileUnknownRetrySnapshot,
  createSidecarEditorStore
} from './retry-sidecar-state.js';
import { initTablist } from './aria-tabs.js';
import { createWorkspaceUI } from './ui-actions.js';
import { formatSTMessage, markdownRuleApplies } from './message-renderer.js';
import { makeBridge } from './sandbox-bridge.js';
import { auditType, slashGeneration, isTrustedBridgePolicy, bridgeLlmCapability, bridgeIngressAllowed } from './bridge-policy.js';
import { MessageVirtualList, MESSAGE_ROW_ESTIMATE } from './message-virtual-list.js';
import { createTurnStateCache, createSliceGuard, planHistorySync, turnUsesLastMessageId } from './history-sync.js';
import {
  budgetSummary, buildMemoryActionPayload, formatCost, formatCount, formatRunId,
  isMemoryHidden, isMemoryLocked, matchReasonLabel, memoryHistory, memoryRevision, normalizeAttempt,
  protocolLabel, purposeLabel, recallReasonLabel, statusLabel, summarizeAttempts
} from './memory-panel.js';
import {
  activityKindLabel, activityPermissionLabel, activityStoryLabel, activityToolStatusLabel,
  formatActivityCandidate, formatActivityDuration, formatActivityTurn, isStaleUsageResponse,
  mergeUsageAndActivity, normalizeActivityList
} from './activity-view.js';
import {
  PROTOCOL_OPTIONS, NATIVE_PROVIDER_SUGGESTIONS, COMPAT_BOOLEAN_KEYS, COMPAT_TRISTATE_OPTIONS, COMPAT_MAX_TOKENS_OPTIONS,
  isDirectSupportedProtocol, protocolShortLabel, suggestApiForNativeProvider,
  credentialStatusInfo, piModelsConfigStatusInfo, unselectableReasonLabel, formatRouteApiError,
  isMultiRouteMode, modelsForRoute, findCatalogModel, preferredModelForRoute,
  modelSupportsVision, summarizeModelCapabilities, buildCreateRoutePayload, buildUpdateRoutePayload,
  buildStoredProbePayload, buildDraftProbePayload, routeDraftScopeKey, shouldClearDraftCredential,
  formatTurnRouteSummary
} from './routes-ui.js';

(() => {
  'use strict';

  function init() {
    const $ = id => document.getElementById(id);
    const shell = $('appShell');
    const modal = $('cardLibraryModal');
    const settingsModal = $('settingsModal');
    const viewport = $('libVirtualViewport');
    const spacer = $('libVirtualSpacer');
    let dock = $('artifactFrame');
    const ROW_H = 56;
    const sandbox = 'allow-scripts allow-modals';
    const frameStorageMap = new Map();
    const collapsed = new Set();
    const greetingIndices = new Map();
    let cards = [], sessions = [], presets = [], filtered = [], filter = 'all';
    let starting = true;
    let active = null, detail = null, worldbookEntries = [], greetings = [], turns = [], greeting = 0;
    let prevVars = {}, currVars = {}, rules = [], settings = null;
    const pendingReceipts = new Map();
    let generation = 0, activeGeneration = -1, sending = false, abortCtrl = null, inline = false, inlineFrame = null;
    let canvasItems = [], activeCanvasIdx = 0, inlineLiveFrames = new Map(), canvasItemByKey = new Map();
    let activeStreamRow = null;
    let scriptHostSession = null;
    const frameContexts = new WeakMap();
    const bridgeTurns = () => turns.filter(t => !t.__pending);
    const activeColorScheme = () => {
      const cs = shell ? String(getComputedStyle(shell).colorScheme || '').trim().toLowerCase() : '';
      if (cs === 'light' || cs === 'dark') return cs;
      return shell?.dataset?.theme === 'light' || shell?.dataset?.theme === 'sky' ? 'light' : 'dark';
    };
    const bindFrame = (frame, opts = {}) => {
      if (opts.iframeName) frame.name = opts.iframeName;
      const initial = currVars;
      frameContexts.set(frame, { sessionId: active?.id, generation: activeGeneration });
      // postMessage can arrive before a new document installs its listener.
      frame.addEventListener('load', () => {
        if (!frameIsCurrent(frame)) return;
        if (currVars !== initial) syncCanvasVars(frame);
        syncFrameTheme(frame);
      }, { once: true });
    };
    const frameIsCurrent = frame => frame?.isConnected && frameContexts.get(frame)?.sessionId === active?.id && frameContexts.get(frame)?.generation === generation;
    let renderedTurns = new Map();
    let indexedTurns = [];
    const turnStateCache = createTurnStateCache();
    const cardSliceGuard = createSliceGuard();
    let loadedCardDetail = null;
    const panelDirty = { memory: false, usage: false, diff: false };
    let artifact = null, frameTurn = null, animation = 0, modalOpener = null;
    let scanBusy = false, varsBusy = false, toastTimer = 0, swipeSeq = 0;
    let scriptButtonsMap = new Map();
    let loreOverrides = {}, loreModeFilter = 'all', inspectorSubTab = 'lore', expandedLoreKeys = new Set();
    let sessionChapters = [], expandedChapterIds = new Set(), rollupBusy = false;
    let longTermMemories = [], longTermEphemeral = false, memoryRefreshSeq = 0, memoryEditId = null;
    const memoryActionBusy = new Set();
    let varsLedger = [], ledgerRefreshSeq = 0;
    let usageAttempts = [], usageActivity = [], usageEphemeral = false, usageError = '', usageMeta = null, usageRefreshSeq = 0;
    const expandedUsageRuns = new Set(), seenUsageRuns = new Set();
    let piModels = [], piStatus = null, piModelsConfig = 'missing', effectiveRuntimeMode = 'direct', selectedRuntimeMode = '';
    let routesState = {
      configVersion: 1,
      schemaVersion: 1,
      activeSelection: { routeId: '', modelId: '', summaryStatus: 'follow_active', summaryRouteId: '', summaryModelId: '', summaryUnresolvedRaw: '' },
      routes: [],
      piModelsConfig: 'missing',
      piModelsNotice: ''
    };
    let routeCatalog = [], routesReadOnlyNotice = '';
    let routeEditorState = null, routeCredTargetId = '', routeDraftScopeSeq = 0, routeCredScopeSeq = 0;
    let lastTurnRoute = null, lastTurnCompatNote = '';
    let settingsDraftModelsSource = '', settingsFetchSeq = 0, chatSelectSnapshot = null;
    let personas = [], editingPersonaId = '', editingPersonaAvatar = '', effectivePersona = null;
    let worldbooks = [], externalEntries = [], pendingImages = [];
    const MAX_DECLARATIVE_MANIFEST_BYTES = 65536;
    const sidecarCache = new Map();
    const workspaceCache = new Map();
    const detectedOwnedPathsBySession = new Map();
    let ephemeralStreamError = null;
    let compatExportState = null;
    const sidecarEditorStore = createSidecarEditorStore();
    const promptDialog = createPromptDialog($('appPromptDialog'));

    class ApiError extends Error {
      constructor(message, { status = 0, route = '', code = '', conflicts = [], fieldErrors = [], data = null } = {}) {
        super(message || '请求失败');
        this.name = 'ApiError';
        this.status = status;
        this.route = route;
        this.code = code;
        this.conflicts = Array.isArray(conflicts) ? conflicts : [];
        this.fieldErrors = Array.isArray(fieldErrors) ? fieldErrors : [];
        this.data = data;
      }
    }

    async function parseApiError(res, route = '') {
      const status = Number(res?.status) || 0;
      let data = null;
      let rawText = '';
      try {
        rawText = await res.text();
        if (rawText) {
          try { data = JSON.parse(rawText); } catch { data = null; }
        }
      } catch {
        rawText = '';
      }
      if (status === 409 && (route === 'turns/swipe' || route === 'turns/swipes')) {
        return new ApiError('该楼之后还有剧情，请先从该楼分支后再切换或替换候选', { status, route, code: 'swipe_conflict', data });
      }
      const serverErr = typeof data?.error === 'string' ? data.error.trim() : '';
      const code = typeof data?.code === 'string' && data.code.trim()
        ? data.code.trim()
        : (/^[a-z][a-z0-9_]+$/.test(serverErr) ? serverErr : '');
      const conflicts = Array.isArray(data?.conflicts) ? data.conflicts.map(String) : [];
      const fieldErrors = Array.isArray(data?.fieldErrors)
        ? data.fieldErrors.filter(e => e && typeof e === 'object').map(e => ({
          field: String(e.field || ''),
          code: String(e.code || ''),
          message: String(e.message || '')
        }))
        : [];
      let message = serverErr;
      if (serverErr === 'workspace_export_conflict') {
        message = conflicts.length
          ? `工作区导出冲突（${conflicts.length} 个文件已被手动修改，未覆盖任何文件）`
          : '工作区导出冲突，未覆盖任何文件';
      } else if (!message) {
        const plain = rawText.trim().slice(0, 180);
        message = plain && !plain.startsWith('<') ? plain : `请求失败 (HTTP ${status || '网络错误'})`;
      }
      return new ApiError(message, { status, route, code, conflicts, fieldErrors, data });
    }

    function formatErrorToast(err) {
      if (!err) return '操作失败';
      const base = String(err.message || err).trim() || '操作失败';
      if (err instanceof ApiError) {
        if (err.conflicts.length) {
          return `${base}：${err.conflicts.slice(0, 3).join('、')}${err.conflicts.length > 3 ? ` 等 ${err.conflicts.length} 项` : ''}`;
        }
        if (err.fieldErrors.length) {
          const first = err.fieldErrors[0];
          const detailStr = [first.field, first.message || first.code].filter(Boolean).join(': ');
          return detailStr ? `${base}（${detailStr}${err.fieldErrors.length > 1 ? ` 等 ${err.fieldErrors.length} 项` : ''}）` : base;
        }
      }
      return base;
    }

    function activeUserName() {
      return effectivePersona?.name || settings?.userName || 'Player';
    }
    function activeUserAvatar() {
      return effectivePersona?.avatar || '';
    }

    function showToast(msg, opts = {}) {
      const bar = $('toastBar');
      if (!bar || !msg) return;
      const tone = opts.tone || 'info';
      bar.textContent = msg;
      bar.classList.toggle('is-error', tone === 'error');
      bar.classList.toggle('is-warn', tone === 'warn');
      bar.setAttribute('role', tone === 'error' ? 'alert' : 'status');
      bar.hidden = false;
      clearTimeout(toastTimer);
      const duration = opts.duration || (tone === 'error' ? 5200 : 3200);
      toastTimer = setTimeout(() => { bar.hidden = true; }, duration);
    }

    function clearInlineAlert(el) {
      if (!el) return;
      el.replaceChildren();
      el.hidden = true;
    }

    function renderInlineAlert(el, err, opts = {}) {
      if (!el) return;
      if (!err) {
        clearInlineAlert(el);
        return;
      }
      const message = typeof err === 'string' ? err : (err.message || '操作失败');
      const code = typeof err === 'object' ? err.code : '';
      const conflicts = typeof err === 'object' && Array.isArray(err.conflicts) ? err.conflicts : [];
      const fieldErrors = typeof err === 'object' && Array.isArray(err.fieldErrors) ? err.fieldErrors : [];
      const title = opts.title || '';
      const note = opts.note || '';

      el.replaceChildren();
      const head = node('div', 'inline-alert-head');
      const textWrap = node('div', 'inline-alert-body');
      if (title) textWrap.append(node('strong', 'inline-alert-title', title));
      const msgLine = node('p', 'inline-alert-msg', message);
      textWrap.append(msgLine);
      if (code && code !== message) {
        textWrap.append(node('span', 'inline-alert-code', code));
      }
      if (note) {
        textWrap.append(node('p', 'inline-alert-note', note));
      }
      const closeBtn = node('button', 'inline-alert-dismiss', '×');
      closeBtn.type = 'button';
      closeBtn.setAttribute('aria-label', '关闭提示');
      closeBtn.addEventListener('click', () => clearInlineAlert(el));
      head.append(textWrap, closeBtn);
      el.append(head);

      if (conflicts.length) {
        const ul = node('ul', 'inline-alert-list');
        for (const p of conflicts) {
          ul.append(node('li', 'inline-alert-mono', p));
        }
        el.append(ul);
      }
      if (fieldErrors.length) {
        const ul = node('ul', 'inline-alert-list');
        for (const fe of fieldErrors) {
          const li = node('li');
          if (fe.field) li.append(node('code', 'inline-alert-field', fe.field), ' ');
          if (fe.code) li.append(node('span', 'inline-alert-code', fe.code), ' ');
          li.append(document.createTextNode(fe.message || '校验失败'));
          ul.append(li);
        }
        el.append(ul);
      }
      el.hidden = false;
    }

    function reportError(err, opts = {}) {
      const toastMsg = formatErrorToast(err);
      showToast(toastMsg, { tone: 'error', duration: opts.duration || 5600 });
      if (opts.bannerEl) {
        renderInlineAlert(opts.bannerEl, err, opts);
      } else if (modal.open && $('scanStatusText')) {
        $('scanStatusText').textContent = toastMsg;
      } else if (settingsModal?.open && $('settingsStatusText')) {
        $('settingsStatusText').textContent = toastMsg;
      } else if (!shell.classList.contains('right-collapsed') && activeRightTab() === 'memory' && opts.scope === 'memory') {
        renderInlineAlert($('memoryErrorBanner'), err, { title: '记忆操作失败' });
      }
    }

    function reportStatus(message) {
      const badge = $('cacheStatusBadge');
      if (badge) badge.textContent = message;
      // Reading layouts can hide just the toolbar, even with an active story.
      if (badge && !badge.getClientRects().length && !modal.open && !settingsModal.open) showToast(message);
    }

    let fieldSeq = 0;
    function node(tag, cls, text) {
      const e = document.createElement(tag);
      if (cls) e.className = cls;
      if (text != null) e.textContent = text;
      return e;
    }
    function button(cls, text, action, label) {
      const b = node('button', cls, text);
      b.type = 'button';
      if (label) b.setAttribute('aria-label', label);
      b.addEventListener('click', e => { e.stopPropagation(); run(action); });
      return b;
    }
    function disclosureButton(cls, expanded, controlsId, onToggle, children = []) {
      const b = node('button', cls);
      b.type = 'button';
      b.setAttribute('aria-expanded', String(!!expanded));
      if (controlsId) b.setAttribute('aria-controls', controlsId);
      if (children.length) b.append(...children);
      b.addEventListener('click', e => { e.stopPropagation(); onToggle(e); });
      return b;
    }
    function actionCardButton(cls, onActivate, label, children = []) {
      const b = node('button', cls);
      b.type = 'button';
      if (label) b.setAttribute('aria-label', label);
      if (children.length) b.append(...children);
      b.addEventListener('click', e => { e.stopPropagation(); onActivate(e); });
      return b;
    }
    function labeledField(labelText, control, { cls = 'lore-field-row', labelCls = '', idPrefix = 'pt-field' } = {}) {
      const wrap = node('div', cls);
      if (!control.id) control.id = `${idPrefix}-${++fieldSeq}`;
      const lbl = node('label', labelCls, labelText);
      lbl.htmlFor = control.id;
      wrap.append(lbl, control);
      return wrap;
    }
    function restoreFocusByKey(container, attr, key) {
      if (!container || key == null) return;
      for (const el of container.querySelectorAll(`[${attr}]`)) {
        if (el.getAttribute(attr) === String(key)) {
          el.focus({ preventScroll: true });
          return;
        }
      }
    }
    function run(fn, opts = {}) {
      Promise.resolve().then(fn).catch(err => {
        reportError(err, opts);
      });
    }
    function on(id, event, fn) {
      $(id).addEventListener(event, e => run(() => fn(e)));
    }
    function onFiles(id, consume) {
      // Snapshot File objects before clearing the live FileList or deferring work.
      const input = $(id);
      input.addEventListener('change', () => {
        const files = Array.from(input.files || []);
        input.value = '';
        if (files.length) run(() => consume(files));
      });
    }
    let authPromptPromise = null;
    function promptWebAuth() {
      if (authPromptPromise) return authPromptPromise;
      const dlg = $('authLoginDialog');
      const form = $('authLoginForm');
      const input = $('authTokenInput');
      const errEl = $('authLoginError');
      const submitBtn = $('authLoginSubmit');
      if (!dlg || !form || !input) {
        return Promise.reject(new Error('需要身份验证'));
      }
      authPromptPromise = new Promise(resolve => {
        const showError = msg => {
          errEl.textContent = msg;
          errEl.hidden = !msg;
        };
        const onCancel = e => {
          e.preventDefault();
        };
        const onSubmit = async e => {
          e.preventDefault();
          const token = input.value.trim();
          input.value = '';
          if (!token) {
            showError('请输入访问令牌');
            input.focus();
            return;
          }
          submitBtn.disabled = true;
          showError('');
          try {
            const res = await fetch('/api/auth/login', {
              method: 'POST',
              headers: { 'Content-Type': 'application/json' },
              body: JSON.stringify({ token }),
              credentials: 'same-origin',
              cache: 'no-store'
            });
            if (res.ok) {
              dlg.removeEventListener('cancel', onCancel);
              form.removeEventListener('submit', onSubmit);
              dlg.close();
              authPromptPromise = null;
              resolve();
              return;
            }
            if (res.status === 429) {
              showError('登录尝试过于频繁，请稍后再试');
            } else {
              showError('令牌无效，请检查启动终端输出或配置的令牌');
            }
            input.focus();
          } catch {
            showError('网络错误，无法连接到 Pi-Tavern 服务');
            input.focus();
          } finally {
            submitBtn.disabled = false;
          }
        };
        dlg.addEventListener('cancel', onCancel);
        form.addEventListener('submit', onSubmit);
        showError('');
        input.value = '';
        if (!dlg.open) dlg.showModal();
        input.focus();
      });
      return authPromptPromise;
    }

    async function api(path, body, method = body === undefined ? 'GET' : 'POST', retried = false) {
      const res = await fetch(`/api/${path}`, {
        method,
        credentials: 'same-origin',
        headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body)
      });
      const route = path.split('?')[0];
      if (res.status === 401 && route !== 'auth/login' && !retried) {
        await promptWebAuth();
        return api(path, body, method, true);
      }
      if (!res.ok) {
        throw await parseApiError(res, route);
      }
      return res.json();
    }
    async function trustedRouteApi(path, body, method = 'POST') {
      const route = path.split('?')[0];
      if (typeof archiveChannel?.routeRequest === 'function') {
        const res = await archiveChannel.routeRequest(`/api/${path}`, method, body);
        if (!res.ok) {
          throw await parseApiError(res, route);
        }
        return res.json();
      }
      return api(path, body, method);
    }
    const query = id => `?id=${encodeURIComponent(id)}`;
    const hasCardAvatar = card => /\.png$/i.test(card?.filePath || '') ||
      (/\.charx$/i.test(card?.filePath || '') && card?.compatibility?.hasEmbeddedAvatar !== false);
    const lower = value => String(value ?? '').toLocaleLowerCase();
    const matches = (values, term) => values.some(v => lower(v).includes(term));
    const recent = () => [...sessions].sort((a, b) =>
      (Date.parse(b.updatedAt || b.createdAt) || 0) - (Date.parse(a.updatedAt || a.createdAt) || 0));
    function upsert(s) {
      if (!s || s.ephemeral) return;
      sessions = [s, ...sessions.filter(item => item.id !== s.id)];
    }
    function tree() {
      const groups = new Map();
      for (const s of recent()) {
        if (s.ephemeral) continue;
        if (!groups.has(s.cardId)) groups.set(s.cardId, []);
        groups.get(s.cardId).push(s);
      }
      if (groups.size < 3) {
        const featured = cards.filter(c => !groups.has(c.id)).sort((a, b) =>
          Number(!!(b.hasRegexHtml || b.hasWorldbook)) - Number(!!(a.hasRegexHtml || a.hasWorldbook)));
        featured.slice(0, 6).forEach(c => groups.set(c.id, []));
      }
      const term = lower($('sidebarSearch').value.trim());
      const frag = document.createDocumentFragment();
      const names = new Map(cards.map(c => [c.id, c.name]));
      names.set('__scratch__', '灵感归档');
      for (const [id, items] of groups) {
        const isScratchGroup = id === '__scratch__';
        const name = names.get(id) || items[0]?.cardName || id;
        const visible = items.filter(s => matches([name, s.title], term));
        if (!visible.length && !matches([name], term)) continue;
        const group = node('section', 'project-group');
        const head = node('div', 'project-header');
        const icon = node('span', 'project-icon', [...name][0] || '');
        icon.style.cssText = 'width:18px;height:18px;flex:none';
        const toggle = () => {
          if (!items.length) return isScratchGroup ? createScratch() : create(id);
          if (!collapsed.delete(id)) collapsed.add(id);
          tree();
        };
        const title = button('project-name', name, toggle);
        title.setAttribute('aria-expanded', String(!!term || !collapsed.has(id)));
        head.append(icon, title, button('btn-project-add', '+', () => (isScratchGroup ? createScratch() : create(id)), `新建 ${name} 会话`));
        head.addEventListener('click', () => run(toggle));
        const list = node('div', 'thread-list');
        list.hidden = !term && collapsed.has(id);
        for (const s of visible) {
          const item = node('div', `thread-item${active?.id === s.id ? ' is-active' : ''}`);
          item.append(button('thread-title', s.title || name, () => ui.run('sessions.open', s.id)),
            button('btn-thread-del', '×', () => remove(s), '删除会话'));
          item.addEventListener('click', () => run(() => ui.run('sessions.open', s.id)));
          list.append(item);
        }
        group.append(head, list);
        frag.append(group);
      }
      $('projectTree').replaceChildren(frag);
      $('tapeCount').textContent = String(sessions.length).padStart(2, '0');
      $('tapeShelfHint').textContent = term ? '没有匹配的会话' : '还没有保存的会话';
    }
    async function remove(s) {
      const { confirmed } = await promptDialog.confirm({
        title: '删除会话',
        message: `确定删除「${s.title || s.cardName}」？此操作不可撤销。`,
        confirmLabel: '删除',
        cancelLabel: '取消',
        danger: true
      });
      if (!confirmed) return;
      await api(`sessions${query(s.id)}`, undefined, 'DELETE');
      sessions = sessions.filter(item => item.id !== s.id);
      greetingIndices.delete(s.id);
      strictView.deleteSession(s.id);
      if (active?.id === s.id) {
        clear();
        if (sessions.length) await select(recent()[0].id);
      }
      tree();
    }
    const cardLibraryDialog = createModalDialog(modal, {
      initialFocus: () => $('libSearchInput'),
      onClose: meta => {
        uiHost.backFrom('btnOpenLibrary', !!meta?.enteringStory);
      }
    });
    function openModal() {
      cardLibraryDialog.open();
      applyFilter();
      run(loadDirs);
    }
    function closeModal({ enteringStory = false } = {}) {
      cardLibraryDialog.close({ enteringStory });
    }
    function applyFilter() {
      const term = lower($('libSearchInput').value.trim());
      const key = { lore: 'hasWorldbook', mvu: 'hasMvu', ejs: 'hasEjs', html: 'hasRegexHtml' }[filter];
      filtered = cards.filter(c => (!key || c[key]) && matches([c.name, c.creator, c.filePath, ...(c.tags || [])], term));
      $('libraryCountBadge').textContent = cards.length;
      $('tapeLibraryEmpty').hidden = filtered.length > 0;
      $('tapeLibraryHint').textContent = cards.length ? '没有匹配的卡片，试试其他关键词或筛选条件。' : '将 .png、.json 或 .charx 角色卡拖到这里。';
      spacer.style.position = 'relative';
      spacer.style.height = `${filtered.length * ROW_H}px`;
      viewport.scrollTop = 0;
      cardSliceGuard.invalidate();
      schedule();
    }
    function schedule() {
      if (!animation) animation = requestAnimationFrame(renderSlice);
    }
    function renderSlice() {
      animation = 0;
      if (modal.hidden) return;
      const top = viewport.scrollTop;
      const start = Math.max(0, Math.floor(top / ROW_H) - 6);
      const end = Math.min(filtered.length, Math.ceil((top + viewport.clientHeight) / ROW_H) + 6);
      if (!cardSliceGuard.shouldRender(start, end)) return;
      const frag = document.createDocumentFragment();
      for (let i = start; i < end; i++) {
        const c = filtered[i];
        const row = node('div', 'lib-row');
        row.style.cssText = `position:absolute;inset-inline:0;top:${i * ROW_H}px;height:${ROW_H}px;box-sizing:border-box`;
        const avatar = node('span', 'lib-avatar', [...c.name][0]);
        if (hasCardAvatar(c)) {
          const img = node('img', 'lib-avatar');
          img.alt = '';
          img.onload = () => avatar.replaceChildren(img);
          img.src = `/api/cards/avatar${query(c.id)}`;
        }
        const info = node('div', 'lib-info');
        info.append(node('div', 'lib-title', c.name), node('div', 'lib-meta', [c.creator, c.spec].filter(Boolean).join(' · ')));
        const actWrap = node('div', 'lib-actions');
        const trialBtn = button('btn-trial-card', '试玩', () => create(c.id, 0, true), `无痕试玩 ${c.name}`);
        trialBtn.title = '无痕试玩（不留存档，满意可随时一键转正）';
        actWrap.append(trialBtn, button('btn-start-card', '开始', () => create(c.id, 0, false)));
        row.append(avatar, info, node('div', 'lib-tags', (c.tags || []).join(' · ')), actWrap);
        row.addEventListener('click', () => run(() => create(c.id, 0, false)));
        frag.append(row);
      }
      spacer.replaceChildren(frag);
    }
    async function refreshCards() {
      loadedCardDetail = null;
      cards = (await api('cards')).cards || [];
      applyFilter();
      tree();
    }
    async function loadDirs() {
      const bar = $('watchedDirsBar');
      if (!bar) return;
      const { dirs = [], detected = [] } = await api('cards/dirs');
      bar.replaceChildren();
      for (const d of dirs) {
        const chip = node('span', 'dir-chip');
        const label = d.dirPath || d.id;
        const ref = d.id ? { id: d.id } : { dir: d.dirPath };
        const delQuery = d.id ? `id=${encodeURIComponent(d.id)}` : `dir=${encodeURIComponent(d.dirPath)}`;
        chip.append(
          node('span', '', `${label} (${d.cardCount})`),
          button('', '↻', () => mountDir(ref), '重新扫描该目录'),
          button('', '×', async () => {
            await api(`cards/dirs?${delQuery}`, undefined, 'DELETE');
            await Promise.all([refreshCards(), loadDirs()]);
          }, '移除该目录')
        );
        bar.append(chip);
      }
      for (const cand of detected) {
        bar.append(button('dir-chip dir-chip-detected', `+ 一键挂载酒馆目录：${cand}`, () => mountDir(cand)));
      }
    }
    function renderImportDiagnostics({ source = 'upload', importedCount = 0, rejected = [], warningsByCard = [] } = {}) {
      const box = $('cardImportDiagnostics');
      if (!box) return;
      const rejList = Array.isArray(rejected) ? rejected : [];
      const warnList = Array.isArray(warningsByCard) ? warningsByCard.filter(w => w?.warnings?.length) : [];
      if (!rejList.length && !warnList.length && importedCount <= 0) {
        box.replaceChildren();
        box.hidden = true;
        return;
      }
      box.replaceChildren();
      box.classList.toggle('has-errors', rejList.length > 0);
      box.classList.toggle('has-warnings', rejList.length === 0 && warnList.length > 0);

      const head = node('div', 'import-diag-head');
      const summaryParts = [];
      summaryParts.push(source === 'scan' ? `扫描完成：已索引 ${importedCount} 张角色卡` : `导入完成：成功 ${importedCount} 张`);
      if (rejList.length) summaryParts.push(`${rejList.length} 个文件被拒绝`);
      const totalWarnCount = warnList.reduce((acc, item) => acc + item.warnings.length, 0);
      if (totalWarnCount) summaryParts.push(`${totalWarnCount} 条兼容警告`);

      head.append(node('strong', 'import-diag-title', summaryParts.join(' · ')));
      const closeBtn = node('button', 'import-diag-dismiss', '×');
      closeBtn.type = 'button';
      closeBtn.setAttribute('aria-label', '关闭导入诊断');
      closeBtn.addEventListener('click', () => {
        box.replaceChildren();
        box.hidden = true;
      });
      head.append(closeBtn);
      box.append(head);

      if (rejList.length) {
        const sec = node('div', 'import-diag-section');
        sec.append(node('div', 'import-diag-subtitle', '已拒绝的文件'));
        const ul = node('ul', 'import-diag-list');
        for (const r of rejList) {
          const li = node('li', 'import-diag-item is-rejected');
          li.append(node('code', 'import-diag-file', r.filename || '未知文件'));
          if (r.code) li.append(node('span', 'import-diag-code', r.code));
          li.append(node('span', 'import-diag-reason', r.reason || '解析失败'));
          ul.append(li);
        }
        sec.append(ul);
        box.append(sec);
      }

      if (warnList.length) {
        const sec = node('div', 'import-diag-section');
        sec.append(node('div', 'import-diag-subtitle', '兼容性警告'));
        const ul = node('ul', 'import-diag-list');
        for (const item of warnList) {
          for (const w of item.warnings) {
            const li = node('li', 'import-diag-item is-warning');
            li.append(node('strong', 'import-diag-card-name', item.name || item.id || '角色卡'));
            li.append(node('span', 'import-diag-reason', w));
            ul.append(li);
          }
        }
        sec.append(ul);
        box.append(sec);
      }

      box.hidden = false;
    }
    async function mountDir(target) {
      if (scanBusy) return;
      scanBusy = true;
      $('scanStatusText').textContent = '正在扫描文件夹…';
      try {
        const payload = typeof target === 'string' ? { dir: target } : target;
        const { stats, indexed, reports = [] } = await api('cards/scan', payload);
        await Promise.all([refreshCards(), loadDirs()]);
        $('scanStatusText').textContent = `已挂载 ${indexed} 张卡 · ${stats.elapsedMs} ms`;
        showToast(`已导入 ${indexed} 张卡`);
        const warningsByCard = (reports || [])
          .filter(r => r?.compatibility?.warnings?.length)
          .map(r => ({ id: r.id, name: r.name, warnings: r.compatibility.warnings }));
        if (warningsByCard.length || modal.open) {
          renderImportDiagnostics({ source: 'scan', importedCount: indexed || 0, rejected: [], warningsByCard });
        }
      } finally { scanBusy = false; }
    }
    async function pickFolder() {
      if (scanBusy) return;
      scanBusy = true;
      try {
        const res = await api('cards/pick-dir', {});
        if (res.fallback === 'webkitdirectory') {
          scanBusy = false;
          $('fallbackDirInput').click();
          return;
        }
        if (res.canceled) return;
        await Promise.all([refreshCards(), loadDirs()]);
        const msg = `已挂载 ${res.indexed} 张卡 · ${res.stats?.elapsedMs ?? 0} ms`;
        $('scanStatusText').textContent = msg;
        showToast(msg);
        const warningsByCard = (res.reports || [])
          .filter(r => r?.compatibility?.warnings?.length)
          .map(r => ({ id: r.id, name: r.name, warnings: r.compatibility.warnings }));
        if (warningsByCard.length) {
          renderImportDiagnostics({ source: 'scan', importedCount: res.indexed || 0, rejected: [], warningsByCard });
        }
      } finally { scanBusy = false; }
    }
    async function pickFiles() {
      const res = await api('cards/pick-files', {});
      if (res.fallback === 'files') {
        $('fallbackFileInput').click();
        return;
      }
      if (res.canceled || (!res.imported?.length && !res.rejected?.length)) return;
      await refreshCards();
      $('scanStatusText').textContent = `已导入 ${res.count} 张角色卡`;
      showToast(`已导入 ${res.count} 张卡`);
      const warningsByCard = (res.imported || [])
        .filter(c => c?.compatibility?.warnings?.length)
        .map(c => ({ id: c.id, name: c.name, warnings: c.compatibility.warnings }));
      if ((res.rejected?.length) || warningsByCard.length) {
        renderImportDiagnostics({ source: 'upload', importedCount: res.count || 0, rejected: res.rejected || [], warningsByCard });
      }
      if (res.imported?.length === 1 && !(res.rejected?.length)) await create(res.imported[0].id);
    }
    async function uploadFileList(fileList) {
      const arr = [...(fileList || [])];
      const jsonls = arr.filter(f => /\.jsonl$/i.test(f.name));
      const imgsOnly = (!modal.open && active)
        ? arr.filter(f => /^image\//i.test(f.type) && !/\.(png|charx)$/i.test(f.name))
        : [];
      if (jsonls.length) {
        await uploadJsonlFiles(jsonls);
      }
      if (imgsOnly.length && active) {
        await addComposerImageFiles(imgsOnly);
      }
      const handled = new Set([...jsonls, ...imgsOnly]);
      const candidates = modal.open
        ? arr.filter(f => !handled.has(f))
        : arr.filter(f => !handled.has(f) && /\.(png|json|charx)$/i.test(f.name));
      if (!candidates.length) return;
      if ($('scanStatusText')) $('scanStatusText').textContent = `正在导入 ${candidates.length} 个文件…`;
      const fd = new FormData();
      for (const f of candidates) fd.append('files', f, f.name);
      const r = await fetch('/api/cards/upload', { method: 'POST', credentials: 'same-origin', body: fd });
      if (!r.ok) {
        // Check if the dropped .json is actually a standalone worldbook!
        if (candidates.length && candidates.every(f => /\.json$/i.test(f.name))) {
          await uploadWorldbooks(candidates);
          return;
        }
        throw await parseApiError(r, 'cards/upload');
      }
      const data = await r.json();
      await refreshCards();
      const imported = Array.isArray(data.imported) ? data.imported : [];
      const rejected = Array.isArray(data.rejected) ? data.rejected : [];
      const warningsByCard = imported
        .filter(c => c?.compatibility?.warnings?.length)
        .map(c => ({ id: c.id, name: c.name, warnings: c.compatibility.warnings }));
      const msg = rejected.length
        ? `已导入 ${data.count || 0} 张角色卡，拒绝 ${rejected.length} 个文件`
        : `已导入 ${data.count || 0} 张角色卡`;
      if ($('scanStatusText')) $('scanStatusText').textContent = msg;
      showToast(msg, { tone: rejected.length ? 'warn' : 'info' });
      renderImportDiagnostics({ source: 'upload', importedCount: data.count || 0, rejected, warningsByCard });
      if (imported.length === 1 && !rejected.length && !warningsByCard.length) {
        await create(imported[0].id);
      }
    }

    // =========================================================================
    // 1. User Persona Library & Session Binding
    // =========================================================================
    function fillAvatarNode(el, avatarUrl, fallbackText = '?') {
      if (!el) return;
      el.replaceChildren();
      if (avatarUrl) {
        const im = document.createElement('img');
        im.src = avatarUrl;
        im.alt = '';
        im.className = 'persona-avatar-img';
        el.append(im);
      } else {
        el.textContent = fallbackText;
      }
    }
    function renderTopbarPersona() {
      const nameEl = $('topbarPersonaName');
      const avEl = $('topbarPersonaAvatar');
      const nm = activeUserName();
      if (nameEl) nameEl.textContent = nm;
      fillAvatarNode(avEl, activeUserAvatar(), [...nm][0] || '?');
      const expBtn = $('btnExportJsonl');
      if (expBtn) expBtn.hidden = !active;
    }
    function selectPersonaForEdit(p) {
      if (!p) {
        editingPersonaId = '';
        editingPersonaAvatar = '';
        if ($('personaFormName')) $('personaFormName').value = '';
        if ($('personaFormDesc')) $('personaFormDesc').value = '';
        if ($('personaFormDefault')) $('personaFormDefault').checked = personas.length === 0;
        fillAvatarNode($('personaFormAvatarPreview'), '', '?');
        if ($('btnDeletePersonaCard')) $('btnDeletePersonaCard').hidden = true;
      } else {
        editingPersonaId = p.id;
        editingPersonaAvatar = p.avatar || '';
        if ($('personaFormName')) $('personaFormName').value = p.name || '';
        if ($('personaFormDesc')) $('personaFormDesc').value = p.description || '';
        if ($('personaFormDefault')) $('personaFormDefault').checked = !!p.isDefault;
        fillAvatarNode($('personaFormAvatarPreview'), editingPersonaAvatar, [...(p.name || '?')][0]);
        if ($('btnDeletePersonaCard')) $('btnDeletePersonaCard').hidden = false;
      }
      renderPersonaChips();
    }
    function renderPersonaChips() {
      const chipsEl = $('personaChipsList');
      const bindSel = $('sessionPersonaSelect');
      if (bindSel) {
        const defP = personas.find(x => x.isDefault);
        const defLabel = defP ? `跟随全局默认（${defP.name}）` : `跟随全局默认（${settings?.userName || 'Player'}）`;
        const opts = [Object.assign(node('option', '', defLabel), { value: '' })];
        for (const p of personas) {
          const o = node('option', '', `${p.name}${p.isDefault ? ' ★默认' : ''}`);
          o.value = p.id;
          opts.push(o);
        }
        bindSel.replaceChildren(...opts);
        bindSel.value = active?.personaId && personas.some(x => x.id === active.personaId) ? active.personaId : '';
        bindSel.disabled = !active;
      }
      if (!chipsEl) return;
      chipsEl.replaceChildren();
      if (!personas.length) {
        chipsEl.append(node('span', 'drop-hint', '尚无已存主控人设卡，在下方填写即可创建第一张主控卡'));
        return;
      }
      for (const p of personas) {
        const isBound = active?.personaId ? active.personaId === p.id : !!p.isDefault;
        const isEditing = editingPersonaId === p.id;
        const chip = node('button', `persona-chip${isEditing ? ' is-editing' : ''}${isBound ? ' is-bound' : ''}`);
        chip.type = 'button';
        chip.setAttribute('aria-pressed', String(isEditing));
        const av = node('span', 'persona-mini-avatar');
        fillAvatarNode(av, p.avatar, [...(p.name || '?')][0]);
        const txt = node('span', 'persona-chip-name', p.name + (p.isDefault ? ' ★' : ''));
        chip.append(av, txt);
        if (isBound && active) chip.append(node('span', 'persona-bound-dot', '本局'));
        chip.addEventListener('click', () => selectPersonaForEdit(p));
        chipsEl.append(chip);
      }
    }
    function togglePersonaDrawer(force) {
      const drawer = $('personaDrawer');
      if (!drawer) return;
      const nextOpen = typeof force === 'boolean' ? force : drawer.hidden;
      if (nextOpen && mobileSidebarQuery?.matches) {
        closeAllMobileOverlays({ except: 'persona' });
      }
      drawer.hidden = !nextOpen;
      $('btnTopbarPersona')?.setAttribute('aria-expanded', String(nextOpen));
      if (nextOpen) {
        const curBound = personas.find(p => p.id === active?.personaId) || personas.find(p => p.isDefault) || personas[0] || null;
        selectPersonaForEdit(curBound);
      }
      syncMobileScrim();
    }
    async function bindSessionPersona(personaId, silent = false) {
      if (!active) return;
      const res = await api('sessions/persona', { sessionId: active.id, personaId: personaId || '' });
      if (res?.session) {
        active.personaId = res.session.personaId || '';
        upsert(active);
      }
      if (res?.effectivePersona) effectivePersona = res.effectivePersona;
      renderTopbarPersona();
      renderPersonaChips();
      refreshActiveTurnRegexRendering();
      if (!silent) {
        showToast(active.personaId ? `本局已切换主控为「${activeUserName()}」` : `本局已恢复跟随默认主控「${activeUserName()}」`);
      }
    }
    async function savePersonaCard() {
      const name = ($('personaFormName')?.value || '').trim();
      if (!name) {
        showToast('请填写主控名字');
        $('personaFormName')?.focus();
        return;
      }
      const payload = {
        id: editingPersonaId,
        name,
        avatar: editingPersonaAvatar,
        description: ($('personaFormDesc')?.value || '').trim(),
        isDefault: !!$('personaFormDefault')?.checked
      };
      const res = await api('personas', payload);
      personas = res.personas || personas;
      if (res.settings) settings = res.settings;
      if (res.persona) {
        editingPersonaId = res.persona.id;
        if (active) {
          await bindSessionPersona(res.persona.id, true);
        } else {
          effectivePersona = {
            name: res.persona.name,
            description: res.persona.description,
            avatar: res.persona.avatar,
            persona: res.persona.description
          };
          renderTopbarPersona();
        }
        selectPersonaForEdit(res.persona);
      }
      showToast(active ? `已保存主控「${name}」并绑定到当前会话` : `已保存主控人设卡「${name}」`);
    }
    async function deletePersonaCard() {
      if (!editingPersonaId) return;
      const target = personas.find(p => p.id === editingPersonaId);
      const res = await api(`personas?id=${encodeURIComponent(editingPersonaId)}`, undefined, 'DELETE');
      personas = res.personas || [];
      if (active && active.personaId === editingPersonaId) {
        await bindSessionPersona('', true);
      }
      selectPersonaForEdit(personas[0] || null);
      showToast(`已删除主控「${target?.name || ''}」`);
    }
    function readImageFileAsDataUrl(file, maxEdge = 1536) {
      return new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onerror = () => reject(new Error('读取图片失败'));
        reader.onload = () => {
          const rawUrl = String(reader.result || '');
          if (!rawUrl.startsWith('data:image/')) return reject(new Error('不支持的图片格式'));
          // Downscale huge screenshots/avatars cleanly via canvas if needed
          const img = new Image();
          img.onload = () => {
            if (img.width <= maxEdge && img.height <= maxEdge && rawUrl.length < 2_400_000) {
              return resolve({ dataUrl: rawUrl, mimeType: file.type || 'image/png', name: file.name || 'image.png' });
            }
            const scale = Math.min(1, maxEdge / Math.max(img.width, img.height));
            const cv = document.createElement('canvas');
            cv.width = Math.max(1, Math.round(img.width * scale));
            cv.height = Math.max(1, Math.round(img.height * scale));
            const ctx = cv.getContext('2d');
            ctx.drawImage(img, 0, 0, cv.width, cv.height);
            const outMime = file.type === 'image/png' && maxEdge <= 256 ? 'image/png' : 'image/jpeg';
            const outUrl = cv.toDataURL(outMime, 0.88);
            resolve({ dataUrl: outUrl, mimeType: outMime, name: file.name || 'image.jpg' });
          };
          img.onerror = () => resolve({ dataUrl: rawUrl, mimeType: file.type || 'image/png', name: file.name || 'image.png' });
          img.src = rawUrl;
        };
        reader.readAsDataURL(file);
      });
    }

    // =========================================================================
    // 2. External Standalone Worldbooks (.json)
    // =========================================================================
    function renderExternalWorldbooks() {
      const box = $('extWbList');
      const cntEl = $('extWbActiveCount');
      if (!box) return;
      const boundSet = new Set(active?.worldbookIds || []);
      let activeCnt = 0;
      for (const wb of worldbooks) {
        if (wb.globalEnabled || boundSet.has(wb.id)) activeCnt++;
      }
      if (cntEl) cntEl.textContent = String(activeCnt);
      box.replaceChildren();
      if (!worldbooks.length) {
        box.append(node('div', 'ext-wb-empty', '支持挂载独立世界书 (.json)，可设为全局常驻或仅勾选挂载到本局'));
        return;
      }
      for (const wb of worldbooks) {
        const isGlobal = !!wb.globalEnabled;
        const isSession = boundSet.has(wb.id);
        const row = node('div', `ext-wb-row${(isGlobal || isSession) ? ' is-mounted' : ''}`);
        const info = node('div', 'ext-wb-info');
        info.append(
          node('span', 'ext-wb-name', wb.name),
          node('small', 'ext-wb-meta', `${wb.entryCount || 0} 条`)
        );
        const ctrls = node('div', 'ext-wb-ctrls');
        const sessBtn = button(`lore-seg-btn${isSession ? ' is-selected' : ''}`, isSession ? '✓ 本局挂载' : '+ 本局', async () => {
          if (!active) return showToast('请先打开一个会话');
          const next = new Set(active.worldbookIds || []);
          if (next.has(wb.id)) next.delete(wb.id);
          else next.add(wb.id);
          const res = await api('sessions/worldbooks', { sessionId: active.id, worldbookIds: [...next] });
          if (res?.session) {
            active.worldbookIds = res.session.worldbookIds || [];
            upsert(active);
          }
          externalEntries = Array.isArray(res?.externalEntries) ? res.externalEntries : [];
          renderExternalWorldbooks();
          lore();
          showToast(next.has(wb.id) ? `已将「${wb.name}」挂载到本局会话` : `已从本局卸载「${wb.name}」`);
        });
        sessBtn.disabled = !active;

        const globBtn = button(`lore-seg-btn${isGlobal ? ' is-selected' : ''}`, isGlobal ? '🌐 全局常驻' : '全局', async () => {
          const res = await api('worldbooks/toggle', { id: wb.id, globalEnabled: !isGlobal, sessionId: active?.id || '' });
          worldbooks = res.worldbooks || worldbooks;
          if (Array.isArray(res?.externalEntries)) externalEntries = res.externalEntries;
          renderExternalWorldbooks();
          lore();
          showToast(!isGlobal ? `已设为全局常驻世界书：「${wb.name}」` : `已取消全局常驻：「${wb.name}」`);
        });

        const delBtn = button('lore-seg-btn', '×', async () => {
          const res = await api(`worldbooks?id=${encodeURIComponent(wb.id)}&sessionId=${encodeURIComponent(active?.id || '')}`, undefined, 'DELETE');
          worldbooks = res.worldbooks || [];
          if (Array.isArray(res?.externalEntries)) externalEntries = res.externalEntries;
          renderExternalWorldbooks();
          lore();
          showToast(`已移除独立世界书：「${wb.name}」`);
        }, `移除世界书 ${wb.name}`);

        ctrls.append(sessBtn, globBtn, delBtn);
        row.append(info, ctrls);
        box.append(row);
      }
    }
    async function uploadWorldbooks(fileList) {
      if (!fileList?.length) return;
      const fd = new FormData();
      for (const f of fileList) fd.append('files', f, f.name);
      if (active?.id) fd.append('sessionId', active.id);
      const res = await fetch('/api/worldbooks/upload', { method: 'POST', body: fd });
      const data = await res.json();
      if (!res.ok) throw new Error(data?.error || '世界书导入失败');
      worldbooks = data.worldbooks || worldbooks;
      if (data.session && active && data.session.id === active.id) {
        active.worldbookIds = data.session.worldbookIds || [];
        upsert(active);
      }
      if (Array.isArray(data.externalEntries)) externalEntries = data.externalEntries;
      renderExternalWorldbooks();
      lore();
      const names = (data.imported || []).map(w => w.name).join('、');
      showToast(`📚 已导入并挂载世界书：${names}`);
    }

    // =========================================================================
    // 3. Multimodal Composer Images (Paste / File Upload / Bubble Preview)
    // =========================================================================
    function renderPendingImages() {
      const strip = $('composerImagesStrip');
      if (!strip) return;
      if (!pendingImages.length) {
        strip.hidden = true;
        strip.replaceChildren();
        renderComposerRouteMeta();
        return;
      }
      strip.hidden = false;
      strip.replaceChildren(...pendingImages.map((im, idx) => {
        const item = node('div', 'composer-img-chip');
        const img = document.createElement('img');
        img.src = im.dataUrl;
        img.alt = im.name || 'image';
        const rm = button('composer-img-rm', '×', () => {
          pendingImages.splice(idx, 1);
          renderPendingImages();
        }, '移除此图片');
        item.append(img, rm);
        return item;
      }));
      renderComposerRouteMeta();
    }
    async function addComposerImageFiles(files) {
      for (const f of files || []) {
        if (!/^image\//i.test(f.type)) continue;
        if (pendingImages.length >= 4) {
          showToast('单轮最多附带 4 张参考图片');
          break;
        }
        const parsed = await readImageFileAsDataUrl(f, 1536);
        pendingImages.push(parsed);
      }
      renderPendingImages();
    }

    // =========================================================================
    // 4. SillyTavern `.jsonl` Chat Import & Export
    // =========================================================================
    function exportActiveSessionJsonl() {
      if (!active) return;
      const a = document.createElement('a');
      a.href = `/api/sessions/export?id=${encodeURIComponent(active.id)}`;
      a.download = '';
      document.body.append(a);
      a.click();
      a.remove();
      showToast('💾 已导出 SillyTavern (.jsonl) 聊天存档');
    }
    async function uploadJsonlFiles(fileList) {
      if (!fileList?.length) return;
      const fd = new FormData();
      for (const f of fileList) fd.append('files', f, f.name);
      if (active?.cardId && active.cardId !== '__scratch__') {
        fd.append('cardId', active.cardId);
      }
      const res = await fetch('/api/sessions/import-jsonl', { method: 'POST', body: fd });
      const data = await res.json();
      if (!res.ok) throw new Error(data?.error || '导入 .jsonl 存档失败');
      if (Array.isArray(data.sessions)) sessions = data.sessions;
      else if (data.session) upsert(data.session);
      tree();
      if (data.session) {
        collapsed.delete(data.session.cardId);
        await select(data.session.id);
        showToast(`📥 已无损导入存档：「${data.session.title}」（共 ${data.turns?.length || turns.length} 楼）`);
      }
    }

    let rightTabs = null;
    let canvasTabs = null;
    let inspectorSubtabs = null;
    function activeRightTab() {
      return document.querySelector('.tab-btn.is-active[data-tab]')?.dataset.tab || 'canvas';
    }
    function markPanelsDirty({ memory = true, usage = true, diff = true } = {}) {
      if (memory) panelDirty.memory = true;
      if (usage) panelDirty.usage = true;
      if (diff) panelDirty.diff = true;
    }
    function refreshVisibleDirtyPanels() {
      if (!active || shell.classList.contains('right-collapsed')) return;
      const curTab = activeRightTab();
      if (curTab === 'memory') {
        if (panelDirty.memory) {
          panelDirty.memory = false;
          loadLongTermMemories();
        }
        if (panelDirty.usage) {
          panelDirty.usage = false;
          loadUsage();
        }
      } else if (curTab === 'diff') {
        if (panelDirty.diff) {
          panelDirty.diff = false;
          loadVarsLedger();
        }
        ensureSidecarLoaded(active.cardId).then(() => renderVarsOwnedPaths());
      } else if (curTab === 'inspector' && inspectorSubTab === 'meta') {
        ensureWorkspaceLoaded(active.cardId);
      }
    }
    function tab(name) {
      if (mobileSidebarQuery?.matches) {
        closeAllMobileOverlays({ except: 'right' });
      }
      shell.classList.remove('right-collapsed');
      $('btnToggleRight').setAttribute('aria-expanded', 'true');
      for (const b of document.querySelectorAll('.tab-btn[data-tab]')) {
        const selected = b.dataset.tab === name;
        b.classList.toggle('is-active', selected);
        b.classList.toggle('active', selected);
        b.setAttribute('aria-selected', String(selected));
        const panel = $(`panel${b.dataset.tab[0].toUpperCase()}${b.dataset.tab.slice(1)}`);
        panel.hidden = !selected;
        panel.classList.toggle('is-active', selected);
        panel.classList.toggle('active', selected);
      }
      rightTabs?.sync();
      refreshVisibleDirtyPanels();
      syncMobileScrim();
    }
    function compile(list) {
      const out = [];
      for (const rule of list || []) {
        if (rule.disabled || !rule.markdownOnly || !rule.findRegex) continue;
        // Placement 2 = AI_OUTPUT (default when missing/empty), 1 = USER_INPUT
        const places = Array.isArray(rule.placement) && rule.placement.length ? rule.placement : [2];
        try {
          const raw = rule.findRegex;
          const m = raw.startsWith('/') && /^\/([\s\S]*)\/([a-z]*)$/i.exec(raw);
          if (raw.startsWith('/') && !m) continue;
          const tpl = String(rule.replaceString ?? '');
          const trimStrings = Array.isArray(rule.trimStrings) ? rule.trimStrings : [];
          out.push({ name: String(rule.scriptName || ''), re: new RegExp(m ? m[1] : raw, m ? m[2] : ''), tpl, places, trimStrings, minDepth: rule.minDepth, maxDepth: rule.maxDepth, markdownOnly: !!rule.markdownOnly, promptOnly: !!rule.promptOnly, disabled: !!rule.disabled });
        } catch { /* Invalid patterns do not invalidate the rest of the card. */ }
      }
      return out;
    }
    function applyMacros(input) {
      return String(input ?? '')
        .replace(/\{\{user\}\}|<user>/gi, () => activeUserName())
        .replace(/\{\{persona\}\}/gi, () => effectivePersona?.persona || settings?.userPersona || '')
        .replace(/\{\{char\}\}|<char>/gi, () => detail?.summary?.name || '')
        .replace(/\{\{lastMessageId\}\}/gi, () => String(Math.max(0, turns.length - 1)));
    }
    function safeReplace(input, rule) {
      return input.replace(rule.re, (...args) => {
        const match = args[0];
        const maybeGroups = args[args.length - 1];
        const namedGroups = (maybeGroups && typeof maybeGroups === 'object' && !Array.isArray(maybeGroups)) ? maybeGroups : null;
        const groups = args.slice(1, namedGroups ? -3 : -2);
        const clean = v => {
          let s = String(v ?? '');
          for (const ts of rule.trimStrings) {
            if (ts) s = s.split(ts).join('');
          }
          return s;
        };
        let out = rule.tpl
          .replace(/\{\{match\}\}/gi, () => match)
          .replace(/\$<([^>]+)>/g, (tok, name) => (namedGroups && Object.hasOwn(namedGroups, name)) ? clean(namedGroups[name]) : tok)
          .replace(/\$(\d+)/g, (tok, d) => {
            const idx = Number(d);
            if (idx === 0) return match;
            return idx - 1 < groups.length && groups[idx - 1] !== undefined ? clean(groups[idx - 1]) : tok;
          });
        out = applyMacros(out);
        if (rule.name && /<!doctype\s+html\b|<html\b/i.test(out)) {
          const tag = `<!-- PT_RULE:${rule.name.replace(/-->/g, '')} -->`;
          if (/<!doctype\s+html\b[^>]*>/i.test(out)) {
            out = out.replace(/<!doctype\s+html\b[^>]*>/i, m => `${m}\n${tag}`);
          } else if (/```html[ \t]*\r?\n?/i.test(out)) {
            out = out.replace(/```html[ \t]*\r?\n?/i, m => `${m}${tag}\n`);
          } else {
            out = `${tag}\n${out}`;
          }
        }
        return out;
      });
    }
    function extractBlockTitle(html, idx, kind) {
      const rm = /<!--\s*PT_RULE:([^>\r\n]+?)\s*-->/.exec(html);
      if (rm) return rm[1].trim();
      const tm = /<title[^>]*>([^<]{1,40})<\/title>/i.exec(html);
      if (tm && !/\$\{/.test(tm[1])) return tm[1].trim();
      const cm = /<!--\s*([^\r\n-]{2,36})\s*-->/.exec(html);
      if (cm) return cm[1].trim();
      return kind === 'inline' ? `内嵌交互 #${idx + 1}` : `前端面板 #${idx + 1}`;
    }
    function isTailWidget(html, title) {
      if (/yuzi-phone|xiaobaix|data-nvwa-tabs|StatusPlaceHolder|<nav\b|sidebar|tab-panel|dashboard/i.test(title + '\n' + html.slice(0, 800))) return false;
      if (html.length >= 45000) return false;
      if (/(选项|option|变量|updatevariable|骰子|check|判定|选择|choice|branch|footer)/i.test(title)) return true;
      const hasSend = /triggerSlash\s*\(\s*['"]\/(?:send|setinput)|sendTavernMessage|createChatMessages/i.test(html);
      return hasSend && html.length < 28000;
    }
    function extract(content, role = 'assistant', depth = 0) {
      let text = applyMacros(content);
      const targetPlace = role === 'user' ? 1 : 2;
      if (role === 'assistant' && !/<StatusPlaceHolderImpl\s*\/?>/i.test(text) && !/^【开00始】\s*$/.test(text.trim())) {
        const hasStatusRule = rules.some(rule => {
          if (!markdownRuleApplies(rule, targetPlace, depth)) return false;
          rule.re.lastIndex = 0;
          return rule.re.test('<StatusPlaceHolderImpl/>');
        });
        if (hasStatusRule) text += '\n<StatusPlaceHolderImpl/>';
      }
      for (const rule of rules) {
        if (!markdownRuleApplies(rule, targetPlace, depth)) continue;
        text = safeReplace(text, rule);
      }
      // Fallback: strip any raw <UpdateVariable> block that wasn't transformed by card regex_scripts
      text = text.replace(/<UpdateVariables?>[\s\S]*?<\/UpdateVariables?>/gi, '');
      const blocks = [];
      const pushBlock = rawHtml => {
        const html = String(rawHtml ?? '').trim();
        if (!html) return '\n';
        const rawTitle = extractBlockTitle(html, blocks.length, 'panel');
        const tailWidget = isTailWidget(html, rawTitle);
        const isStatusWidget = /status[-_\s]?bar|状态栏|StatusPlaceHolder/i.test(rawTitle + '\n' + html.slice(0, 1600));
        // Generated statusbars and ordinary card frontends belong in message order.
        // Only known full-screen app shells are promoted to the side canvas.
        const isHeavy = !isStatusWidget && !tailWidget && /class=["'][^"']*phone|yuzi-phone|xiaobaix|data-nvwa-tabs/i.test(html);
        const kind = isHeavy ? 'canvas' : 'inline-iframe';
        const idx = blocks.length;
        blocks.push({ idx, kind, html, title: extractBlockTitle(html, idx, kind === 'canvas' ? 'canvas' : 'inline') });
        return `\n[[PT_BLOCK_${idx}]]\n`;
      };
      // Treat HTML code fences as widget blocks, consuming their delimiters too;
      // leaving the fence around the panel makes the chat look broken. Card
      // frontends (TavernHelper-style) also wrap full HTML documents in
      // ```text fences, so accept any fence whose body is an HTML document.
      const fencedBlockPattern = /(^|\n)([ \t]*)(```|~~~)([^\n]*)\r?\n([\s\S]*?)\r?\n\2\3(?=[ \t]*(?:\r?\n|$))/gi;
      text = text.replace(fencedBlockPattern, (whole, prefix, _indent, _fence, info, body) => {
        const lang = String(info ?? '').trim().toLowerCase();
        const explicitHtml = /^(?:html|xhtml)\b/.test(lang);
        const htmlDocument = /<!doctype\s+html\b/i.test(body)
          || /^\s*<(?:html|head|body)(?:\s|>)/i.test(body)
          || (/<\/?(?:html|head|body)\b/i.test(body) && /<(?:script|style|link|div)\b/i.test(body));
        if (!explicitHtml && !htmlDocument) return whole;
        return `${prefix}${pushBlock(body)}`;
      });
      const fullPattern = /(?:<!doctype\s+html\b[^>]*>[\s\S]*?|<html\b[^>]*>)[\s\S]*?<\/html\s*>/gi;
      text = text.replace(fullPattern, whole => pushBlock(whole));
      return { text: text.trim(), blocks };
    }
    function replaceVhInContent(content) {
      if (!/\bmin-height\b/i.test(content) || !/\d+(?:\.\d+)?vh\b/i.test(content)) return content;
      const conv = val => val.replace(/(\d+(?:\.\d+)?)vh\b/gi, (m, num) => {
        const p = parseFloat(num);
        if (!Number.isFinite(p)) return m;
        return p === 100 ? 'var(--TH-viewport-height)' : `calc(var(--TH-viewport-height) * ${p / 100})`;
      });
      content = content.replace(/(min-height\s*:\s*)([^;{}]*?\d+(?:\.\d+)?vh)(?=\s*[;}])/gi, (_, p1, p2) => p1 + conv(p2));
      content = content.replace(/(style\s*=\s*(["']))([^"']*?)(\2)/gi, (m, p1, _q, sc, p4) => {
        if (!/min-height\s*:\s*[^;]*vh/i.test(sc)) return m;
        return p1 + sc.replace(/(min-height\s*:\s*)([^;]*?\d+(?:\.\d+)?vh)/gi, (_, a, b) => a + conv(b)) + p4;
      });
      return content;
    }
    const LOCAL_CDN_IMPORT_REWRITES = [
      [/https?:\/\/[^'"\s)]*MagVarUpdate[^'"\s)]*bundle(?:\.min)?\.js/gi, '/vendor/mvu-bundle-shim.js'],
      [/https?:\/\/[^'"\s)]*mvu_zod(?:\.min)?\.js/gi, '/vendor/mvu_zod.js'],
      [/https?:\/\/[^'"\s)]*(?:自动关闭前端卡不兼容选项|%E8%87%AA%E5%8A%A8%E5%85%B3%E9%97%AD%E5%89%8D%E7%AB%AF%E5%8D%A1%E4%B8%8D%E5%85%BC%E5%AE%B9%E9%80%89%E9%A1%B9)[^'"\s)]*/g, '/vendor/tavhelper-auto-frontend-options.js'],
      [/https?:\/\/[^'"\s)]*(?:自动开启角色卡局部正则|%E8%87%AA%E5%8A%A8%E5%BC%80%E5%90%AF%E8%A7%92%E8%89%B2%E5%8D%A1%E5%B1%80%E9%83%A8%E6%AD%A3%E5%88%99)[^'"\s)]*/g, '/vendor/tavhelper-auto-char-regex.js'],
      [/https?:\/\/[^'"\s)]*three(?:\.js)?[@/][^'"\s)]*\/three(?:\.min)?\.js/gi, '/vendor/three.r128.min.js'],
      [/https?:\/\/[^'"\s)]*three(?:\.js)?[@/][^'"\s)]*\/OrbitControls(?:\.min)?\.js/gi, '/vendor/three.r128.OrbitControls.js']
    ];
    function rewriteCardCDNImports(text) {
      let out = String(text ?? '');
      for (const [re, target] of LOCAL_CDN_IMPORT_REWRITES) out = out.replace(re, target);
      // Keep card scripts alive when an external CDN module is unreachable or lacks CORS:
      // side-effect imports become guarded dynamic imports instead of aborting the module.
      const remoteSideEffect = /(^|[;\n\r])([ \t]*)import\s*(['"])(https?:\/\/[^'"]+)\3\s*;?/g;
      out = out.replace(remoteSideEffect,
        (m, pre, ws, q, url) => pre + ws + 'import(' + q + url + q + ').catch(e=>console.warn("[pi-tavern] remote card module unavailable:", ' + q + url + q + ', e));');
      return out;
    }
    function bridgeCardMeta() {
      const charName = detail?.summary?.name || 'Character';
      const card = detail || {};
      const lore = getEffectiveLoreEntries();
      const regexScripts = (card.regexScripts || []).map(r => ({
        id: r.id || '', scriptName: r.scriptName || '', findRegex: r.findRegex || '', replaceString: r.replaceString || '',
        disabled: !!r.disabled, placement: r.placement || [], markdownOnly: !!r.markdownOnly, promptOnly: !!r.promptOnly
      }));
      const entries = lore.filter(e => !e.world || e.world === charName).map(e => ({
        id: e.uid, comment: e.comment || '', content: e.content || e.preview || '', enabled: e.enabled !== false,
        constant: !!e.constant, keys: Array.isArray(e.keys) ? e.keys : []
      }));
      const worldbookNames = [charName, ...new Set((externalEntries || []).map(e => e.world).filter(Boolean))];
      const normalizedLore = lore.map(e => Object.assign({}, e, { world: e.world || charName }));
      return {
        charName,
        worldbookNames,
        normalizedLore,
        meta: {
          regexScripts,
          worldName: charName,
          worldbookNames,
          characterBook: { name: charName, entries },
          cardFields: {
            name: charName,
            description: card.description || '',
            personality: card.personality || '',
            scenario: card.scenario || '',
            first_mes: card.firstMessage || '',
            mes_example: card.mesExample || '',
            system_prompt: card.systemPrompt || '',
            post_history_instructions: card.postHistoryInstructions || '',
            alternate_greetings: Array.isArray(card.altGreetings) ? card.altGreetings : []
          }
        }
      };
    }
    function withBridge(html, opts = {}) {
      html = rewriteCardCDNImports(replaceVhInContent(String(html ?? '')));
      const storeSeed = active ? (frameStorageMap.get(active.id) || {}) : {};
      const cardMeta = bridgeCardMeta();
      const meta = {
        user: activeUserName(),
        char: cardMeta.charName,
        sessionId: active?.id || '',
        viewportWidth: window.innerWidth,
        ...cardMeta.meta
      };
      const origin = window.location.origin;
      const scheme = activeColorScheme();
      // Match the embedding shell's resolved color-scheme. Chromium paints an opaque
      // white canvas when a transparent iframe and its parent disagree on color-scheme.
      const vendorHead = `<base href="${origin}/"><meta name="color-scheme" content="${scheme}"><style>*,*::before,*::after{box-sizing:border-box;}html{--TH-viewport-height:${window.innerHeight || 800}px;color-scheme:${scheme};}html,body{margin:0;max-width:100%;background:transparent;}</style><script src="${origin}/vendor/lodash.min.js"><\/script><script src="${origin}/vendor/jquery-3.5.1.min.js"><\/script><script src="${origin}/vendor/showdown.min.js"><\/script><script src="${origin}/vendor/vue.global.prod.min.js"><\/script><script src="${origin}/vendor/vue-router.global.prod.min.js"><\/script><script src="${origin}/vendor/zod-yaml.min.js"><\/script>`;
      const safeTurns = bridgeTurns();
      const b = vendorHead + makeBridge(currVars, storeSeed, safeTurns.length, meta, {
        turns: safeTurns,
        worldbookEntries: cardMeta.normalizedLore,
        ...opts
      });
      const head = /<head(?:\s[^>]*)?>/i;
      if (head.test(html)) return html.replace(head, m => m + b);
      const root = /<html(?:\s[^>]*)?>/i;
      if (root.test(html)) return html.replace(root, m => `${m}<head>${b}</head>`);
      return html.replace(/^(?:\s*<!doctype[^>]*>)?/i, m => m + b);
    }
    function syncCanvasVars(only = null) {
      const safeTurns = bridgeTurns();
      const payload = { type: 'pi-tavern-sync-vars', vars: currVars, msgCount: safeTurns.length, turns: safeTurns };
      const seen = new Set();
      const targets = only ? [only] : [inlineFrame, dock, $('scriptHostFrame'), ...inlineLiveFrames.values()];
      for (const f of targets) {
        const win = f?.contentWindow;
        if (!frameIsCurrent(f) || !win || seen.has(win)) continue;
        if (f.id !== 'scriptHostFrame' && f.hidden) continue;
        seen.add(win);
        try { win.postMessage(payload, '*'); } catch {}
      }
    }
    function syncFrameTheme(only = null) {
      const payload = { type: 'pi-tavern-sync-theme', colorScheme: activeColorScheme() };
      const seen = new Set();
      const targets = only ? [only] : [inlineFrame, dock, $('scriptHostFrame'), ...inlineLiveFrames.values()];
      for (const f of targets) {
        const win = f?.contentWindow;
        if (!frameIsCurrent(f) || !win || seen.has(win)) continue;
        if (f.id !== 'scriptHostFrame' && f.hidden) continue;
        seen.add(win);
        try { win.postMessage(payload, '*'); } catch {}
      }
    }
    if (shell && typeof MutationObserver === 'function') {
      new MutationObserver(() => syncFrameTheme()).observe(shell, {
        attributes: true,
        attributeFilter: ['data-theme']
      });
    }
    function renderCanvasTabs() {
      const bar = $('canvasTabBar');
      const previewPanel = $('canvasPreviewPanel');
      if (!bar) return;
      if (canvasItems.length <= 1) {
        bar.hidden = true;
        bar.replaceChildren();
        if (previewPanel) previewPanel.removeAttribute('aria-labelledby');
        return;
      }
      bar.hidden = false;
      bar.replaceChildren(...canvasItems.map((item, idx) => {
        const selected = idx === activeCanvasIdx;
        const btn = button(`canvas-tab-btn${selected ? ' is-active' : ''}`, item.title || `面板 #${idx + 1}`, () => {
          activeCanvasIdx = idx;
          artifact = canvasItems[idx];
          canvas(true);
        });
        btn.id = `canvasTab-${idx}`;
        btn.dataset.canvasIdx = String(idx);
        btn.setAttribute('role', 'tab');
        btn.setAttribute('aria-controls', 'canvasPreviewPanel');
        btn.setAttribute('aria-selected', String(selected));
        return btn;
      }));
      if (previewPanel) previewPanel.setAttribute('aria-labelledby', `canvasTab-${activeCanvasIdx}`);
      canvasTabs?.sync();
    }
    function canvas(reveal = false) {
      inlineFrame?.remove();
      inlineFrame = null;
      frameTurn = null;
      const nextDock = dock.cloneNode(false);
      nextDock.removeAttribute('srcdoc');
      dock.replaceWith(nextDock);
      dock = nextDock;
      dock.hidden = !artifact || inline;
      $('canvasLiveDot').classList.toggle('is-live', !!artifact);
      $('canvasLiveDot').classList.toggle('active', !!artifact);
      $('canvasEmptyState').hidden = !!artifact && !inline;
      $('canvasTitle').textContent = artifact ? `${detail.summary.name} · ${artifact.title || '前端面板'}` : '画布';
      $('btnCanvasInlineToggle').setAttribute('aria-pressed', String(inline));
      $('btnCanvasInlineToggle').textContent = inline ? '停靠到右侧' : '内联显示';
      renderCanvasTabs();
      if (!artifact) return;
      let frame = dock;
      if (inline) {
        inlineFrame = frame = node('iframe', 'artifact-frame inline-artifact');
        if (!artifact.row?.isConnected) messageVirtual.scrollToIndex(artifact.turnIndex);
        if (!artifact.row?.isConnected) {
          inline = false;
          inlineFrame = null;
          return canvas(reveal);
        }
        artifact.row.append(frame);
      } else if (reveal) tab('canvas');
      frame.title = $('canvasTitle').textContent;
      frame.setAttribute('sandbox', sandbox);
      frame.referrerPolicy = 'no-referrer';
      const blockIdx = Number(String(artifact.key).split(':').pop()) || 0;
      const iframeName = `TH-message--${artifact.turnIndex}--${blockIdx}`;
      bindFrame(frame, { iframeName });
      frame.srcdoc = withBridge(artifact.html, { iframeName, messageId: artifact.turnIndex });
      frameTurn = active.id;
    }
    function makeTraceItem(title, detailText) {
      const item = node('div', 'tool-trace-item');
      item.append(node('div', 'tool-trace-item-title', title || '工具调用'));
      const body = node('div', 'tool-trace-body');
      body.append(node('pre', '', detailText || ''));
      item.append(body);
      return item;
    }
    function appendTraceEntry(traceSlot, title, detailText) {
      if (!traceSlot) return null;
      let group = traceSlot.querySelector(':scope > details.tool-trace-group');
      let summary, list;
      if (!group) {
        group = node('details', 'tool-trace-group');
        summary = node('summary', 'tool-trace-chip', '工具与上下文 · 0 步');
        list = node('div', 'tool-trace-list');
        group.append(summary, list);
        group.addEventListener('toggle', () => {
          messageVirtual?.scheduleExtentUpdate?.();
        });
        traceSlot.append(group);
      } else {
        summary = group.querySelector(':scope > summary.tool-trace-chip');
        list = group.querySelector(':scope > .tool-trace-list');
      }
      list.append(makeTraceItem(title, detailText));
      const count = list.childElementCount;
      if (summary) summary.textContent = `工具与上下文 · ${count} 步`;
      traceSlot.hidden = false;
      return group;
    }
    async function switchSwipe(turnId, nextIdx) {
      const token = generation, reqSessionId = active?.id;
      if (!reqSessionId) return;
      const seq = ++swipeSeq;
      const res = await api('turns/swipe', { id: turnId, index: nextIdx });
      if (!res?.turn || !active || active.id !== reqSessionId || seq !== swipeSeq || token !== generation) return;
      clearStreamErrorNotice();
      const idx = turns.findIndex(x => x.id === turnId);
      if (idx !== -1) turns[idx] = res.turn;
      if (res.session) {
        active = res.session;
        upsert(active);
      }
      await select(reqSessionId, { session: active, turns }, undefined, generation, { keepScriptHost: true });
    }
    async function forkFromTurn(turnId) {
      if (!active) return;
      const sourceId = active.id, token = generation;
      const res = await api('sessions/fork', { sessionId: sourceId, upToTurnId: turnId });
      if (!res?.session) return;
      if (!res.session.ephemeral) {
        upsert(res.session);
        collapsed.delete(res.session.cardId);
        tree();
      }
      if (token !== generation || active?.id !== sourceId) return;
      await select(res.session.id, res);
    }
    async function deleteTurnItem(turnId) {
      if (!active) return;
      const id = active.id, token = generation;
      const res = await fetch(`/api/turns?id=${encodeURIComponent(turnId)}`, { method: 'DELETE', credentials: 'same-origin' });
      if (!res.ok) throw await parseApiError(res, 'turns');
      if (active?.id !== id || generation !== token) return;
      clearStreamErrorNotice();
      await select(id);
    }
    function startEditTurn(row, proseEl, t) {
      if (row.querySelector('.turn-edit-area')) return;
      const area = node('textarea', 'turn-edit-area');
      area.value = t.content;
      const field = labeledField('编辑消息内容', area, { cls: 'turn-edit-field', labelCls: 'sr-only', idPrefix: 'turn-edit' });
      const bar = node('div', 'msg-actions');
      bar.append(
        button('', '保存修改', async () => {
          const id = active?.id, token = generation;
          const res = await fetch('/api/turns', {
            method: 'PUT',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ id: t.id, content: area.value })
          });
          if (!res.ok) throw await parseApiError(res, 'turns');
          if (active?.id === id && generation === token) {
            clearStreamErrorNotice();
            await select(id);
          }
        }),
        button('', '取消', () => { field.remove(); bar.remove(); proseEl.hidden = false; })
      );
      proseEl.hidden = true;
      proseEl.after(field, bar);
      area.focus();
    }
    // Canvas discovery must not depend on the virtual viewport.
    function indexHistory({ preferNewest = false } = {}) {
      const previousKey = artifact?.key;
      const previousKeys = new Set(canvasItemByKey.keys());
      renderedTurns = new Map();
      indexedTurns = [];
      canvasItems = [];
      canvasItemByKey.clear();
      const n = turns.length;
      turns.forEach((turn, i) => {
        if (turn.__pending) return;
        const depth = n - 1 - i;
        const key = String(turn.id ?? `d${depth}`);
        const parsed = extract(turn.content, turn.role, depth);
        renderedTurns.set(turn, parsed);
        indexedTurns[i] = {
          id: turn.id,
          role: turn.role,
          content: turn.content,
          stateJson: turn.stateJson,
          key,
          depth,
          hasLastMsgIdMacro: turnUsesLastMessageId(turn, rules),
          parsed
        };
        for (const block of parsed.blocks) {
          if (block.kind !== 'canvas') continue;
          const item = { key: `${key}:${block.idx}`, row: null, html: block.html, title: block.title, turnIndex: i };
          canvasItems.push(item);
          canvasItemByKey.set(item.key, item);
        }
      });
      const newest = canvasItems.at(-1);
      artifact = (preferNewest && newest && !previousKeys.has(newest.key) ? newest : canvasItemByKey.get(previousKey)) || newest || null;
      activeCanvasIdx = Math.max(0, canvasItems.indexOf(artifact));
    }
    function syncHistoryIncremental({ preferNewest = false } = {}) {
      const plan = planHistorySync({ prevIndexed: indexedTurns, turns, rules, markdownRuleApplies });
      if (plan.fullReset) return null;

      const previousKey = artifact?.key;
      const previousKeys = new Set(canvasItemByKey.keys());
      const prevLen = indexedTurns.length;
      const n = turns.length;
      const extractSet = new Set(plan.extractIndices);
      const nextRendered = new Map();
      const nextIndexed = new Array(n);

      for (let i = 0; i < n; i++) {
        const turn = turns[i];
        const depth = n - 1 - i;
        const key = String(turn.id ?? `d${depth}`);
        if (i < prevLen && !extractSet.has(i)) {
          const prev = indexedTurns[i];
          nextRendered.set(turn, prev.parsed);
          nextIndexed[i] = {
            id: turn.id,
            role: turn.role,
            content: turn.content,
            stateJson: turn.stateJson,
            key,
            depth,
            hasLastMsgIdMacro: prev.hasLastMsgIdMacro,
            parsed: prev.parsed
          };
        } else {
          const parsed = extract(turn.content, turn.role, depth);
          nextRendered.set(turn, parsed);
          nextIndexed[i] = {
            id: turn.id,
            role: turn.role,
            content: turn.content,
            stateJson: turn.stateJson,
            key,
            depth,
            hasLastMsgIdMacro: turnUsesLastMessageId(turn, rules),
            parsed
          };
        }
      }

      renderedTurns = nextRendered;
      indexedTurns = nextIndexed;

      if (plan.prefixReExtracted) {
        const prevRowByKey = new Map();
        for (const [k, item] of canvasItemByKey) {
          if (item.row) prevRowByKey.set(k, item.row);
        }
        canvasItems = [];
        canvasItemByKey.clear();
        for (let i = 0; i < n; i++) {
          const entry = indexedTurns[i];
          for (const block of entry.parsed.blocks) {
            if (block.kind !== 'canvas') continue;
            const itemKey = `${entry.key}:${block.idx}`;
            const item = { key: itemKey, row: prevRowByKey.get(itemKey) || null, html: block.html, title: block.title, turnIndex: i };
            canvasItems.push(item);
            canvasItemByKey.set(itemKey, item);
          }
        }
      } else {
        for (let i = prevLen; i < n; i++) {
          const entry = indexedTurns[i];
          for (const block of entry.parsed.blocks) {
            if (block.kind !== 'canvas') continue;
            const itemKey = `${entry.key}:${block.idx}`;
            const item = { key: itemKey, row: null, html: block.html, title: block.title, turnIndex: i };
            canvasItems.push(item);
            canvasItemByKey.set(itemKey, item);
          }
        }
      }

      const newest = canvasItems.at(-1);
      artifact = (preferNewest && newest && !previousKeys.has(newest.key) ? newest : canvasItemByKey.get(previousKey)) || newest || null;
      activeCanvasIdx = Math.max(0, canvasItems.indexOf(artifact));
      return plan;
    }
    function renderBlockInProse(row, block, isRecentTurn, turnKey = 't', turnIndex = -1) {
      if (block.kind === 'canvas') {
        const a = canvasItemByKey.get(`${turnKey}:${block.idx}`);
        if (!a) return node('span', 'artifact-chip', block.title || '前端面板');
        a.row = row;
        return button('artifact-chip', `${a.title} · 在右侧画布查看`, () => {
          activeCanvasIdx = canvasItems.indexOf(a);
          artifact = a;
          inline = false;
          canvas(true);
        });
      }
      // inline-iframe: mount live iframe for the newest 2 turns; older turns collapse into a click-to-wake button
      if (!isRecentTurn) {
        const wakeBtn = button('inline-iframe-sleep', `▸ 唤醒内嵌交互面板 · ${block.title || '点击展开'}`, () => {
          const mounted = mountInlineIframe(block, turnKey, turnIndex);
          wakeBtn.replaceWith(mounted);
        });
        return wakeBtn;
      }
      return mountInlineIframe(block, turnKey, turnIndex);
    }
    function mountInlineIframe(block, turnKey = 't', turnIndex = -1) {
      const wrap = node('div', 'inline-iframe-wrap');
      const frame = node('iframe', 'inline-iframe-embed');
      const frameKey = `${turnKey}:${block.idx}`;
      const iframeName = `TH-message--${turnIndex}--${block.idx}`;
      frame.title = block.title || '内嵌交互面板';
      frame.setAttribute('sandbox', sandbox);
      frame.referrerPolicy = 'no-referrer';
      bindFrame(frame, { iframeName });
      frame.srcdoc = withBridge(block.html, { isInline: true, blockIdx: block.idx, frameKey, iframeName, messageId: turnIndex });
      inlineLiveFrames.set(frameKey, frame);
      wrap.append(frame);
      return wrap;
    }
    function renderScriptButtonsBar() {
      const bar = $('scriptButtonsBar');
      if (!bar) return;
      const items = [];
      for (const s of detail?.tavernScripts || []) {
        if (!s.enabled || !s.buttonEnabled) continue;
        const list = scriptButtonsMap.has(s.id) ? scriptButtonsMap.get(s.id) : (s.buttons || []);
        for (const b of list) {
          if (b && b.name && b.visible !== false) items.push({ scriptId: s.id, name: b.name });
        }
      }
      if (!items.length) {
        bar.hidden = true;
        bar.replaceChildren();
        return;
      }
      bar.hidden = false;
      bar.replaceChildren(...items.map(it => button('script-btn-pill', it.name, () => {
        const host = $('scriptHostFrame');
        if (host?.contentWindow) {
          host.contentWindow.postMessage({
            type: 'pi-tavern-event',
            eventName: `script_button_${it.scriptId}_${it.name}`,
            args: []
          }, '*');
        }
      })));
    }
    let scriptHostActive = false, hostProbeRaf = 0, hostProbeX = -1, hostProbeY = -1;
    function setScriptHostInteractive(on, host = $('scriptHostFrame')) {
      scriptHostActive = !!on;
      if (host) host.style.pointerEvents = on ? 'auto' : 'none';
    }
    function probeScriptHostAt(x, y) {
      const host = $('scriptHostFrame');
      if (!host || !host.contentWindow || scriptHostActive) return;
      try { host.contentWindow.postMessage({ type: 'pi-tavern-host-probe', x, y }, '*'); } catch { /* ignore */ }
    }
    let scriptSourceVersion = '';
    const archiveChannel = window.__ptClaimCatchup?.();
    function isOperatorAvailable() {
      return typeof archiveChannel?.stream === 'function';
    }
    const strictView = createStrictViewController({ operatorAvailable: isOperatorAvailable });
    function collectStrictPresent(expectedSessionId = active?.id) {
      return strictView.collectPresent(expectedSessionId);
    }
    function syncStrictPresentDOM(st) {
      const presetsEl = $('strictPresentPresets');
      const customInput = $('strictPresentCustomInput');
      const clearBtn = $('btnStrictPresentClear');
      const interactive = Boolean(st?.operatorAvailable && st?.bound && st?.enabled);
      if (presetsEl) {
        const list = Array.isArray(st?.publicParticipants) ? st.publicParticipants : [];
        const selected = new Set(Array.isArray(st?.selectedPublic) ? st.selectedPublic : []);
        presetsEl.replaceChildren();
        presetsEl.hidden = list.length === 0;
        for (const name of list) {
          const label = node('label', 'composer-present-chip');
          const cb = document.createElement('input');
          cb.type = 'checkbox';
          cb.name = 'strictPresent';
          cb.value = name;
          cb.checked = interactive && selected.has(name);
          cb.disabled = !interactive;
          const span = node('span', '', name);
          label.append(cb, span);
          presetsEl.append(label);
        }
      }
      if (customInput) {
        const nextVal = st?.bound && st?.operatorAvailable ? (st.customRaw || '') : '';
        if (customInput.value !== nextVal) customInput.value = nextVal;
        customInput.disabled = !interactive;
      }
      if (clearBtn) {
        clearBtn.disabled = !interactive || !(st?.present?.length > 0 || st?.customRaw);
      }
    }
    function formatWindowShort(win) {
      if (!Number.isInteger(win) || win <= 0) return '未知';
      if (win >= 1000000) return `${(win / 1000000).toFixed(win % 1000000 === 0 ? 0 : 1)}M`;
      if (win >= 1000) return `${Math.round(win / 1000)}k`;
      return String(win);
    }
    function renderComposerContextStatus() {
      const pill = $('composerContextPill');
      const label = $('composerContextLabel');
      const magicStateEl = $('composerMagicState');
      const windowStateEl = $('composerWindowState');
      const strictToggle = $('strictViewToggle');
      const strictHint = $('strictViewHint');
      const presentGroup = $('strictPresentGroup');
      const isOn = settings?.magicContextEnabled !== false;
      const contextWindow = Number.isInteger(settings?.contextWindow) && settings.contextWindow >= 1024 && settings.contextWindow <= CONTEXT_WINDOW_MAX
        ? settings.contextWindow
        : 0;
      const windowUnknown = contextWindow === 0;
      const st = strictView.getState(active?.id || '');
      const canOperate = isOperatorAvailable();
      const hasBoundSession = Boolean(st?.bound && active?.id && st.sessionId === active.id);
      const strictActive = Boolean(canOperate && hasBoundSession && st.enabled);
      const presentCount = strictActive ? st.present.length : 0;
      const unconfirmedStrict = strictActive && !st.confirmed;
      const winLabel = windowUnknown ? '窗口未知' : `窗口 ${formatWindowShort(contextWindow)}`;
      const strictLabel = strictActive
        ? (presentCount ? `严格视角: 开 (${presentCount})` : '严格视角: 仅公开')
        : '严格视角: 关';
      if (label) {
        label.textContent = `${isOn ? 'Magic Context' : 'Magic Context: 关'} · ${winLabel}${canOperate ? ` · ${strictLabel}` : ''}`;
      }
      if (pill) {
        pill.classList.toggle('is-warn', windowUnknown);
        pill.classList.toggle('is-off', !isOn);
        pill.classList.toggle('is-strict', strictActive);
      }
      if (magicStateEl) {
        magicStateEl.textContent = `Magic Context：${isOn ? '已开启' : '已暂停'}`;
      }
      if (windowStateEl) {
        windowStateEl.textContent = windowUnknown
          ? '上下文窗口：未知（0）— 建议在记忆长卷中设置实际窗口容量'
          : `上下文窗口：${contextWindow.toLocaleString()} tokens（${formatWindowShort(contextWindow)}）`;
        windowStateEl.classList.toggle('is-warn', windowUnknown);
      }
      if (strictToggle) {
        strictToggle.disabled = !canOperate || !hasBoundSession;
        strictToggle.checked = strictActive;
      }
      if (strictHint) {
        if (!canOperate) {
          strictHint.textContent = '桌面端专属：浏览器（--web）模式不支持严格视角，请在桌面应用中使用。';
        } else if (!hasBoundSession) {
          strictHint.textContent = '请先打开一个会话再配置严格视角。';
        } else if (unconfirmedStrict) {
          strictHint.textContent = '当前会话视角未确认，默认仅检索公开信息（present: []）；如需特定参与者可见内容，请在本会话手动输入。';
        } else if (strictActive && presentCount === 0) {
          strictHint.textContent = '当前会话仅检索公开信息（present: []）；不会暴露任何私密世界事实。';
        } else {
          strictHint.textContent = '仅检索当前会话已选在场参与者可见的世界事实与记忆；切换或分支会话后不会沿用别局选择。';
        }
        strictHint.classList.toggle('is-warn', unconfirmedStrict);
      }
      if (presentGroup) {
        presentGroup.classList.toggle('is-disabled', !strictActive);
      }
      syncStrictPresentDOM(st);
    }
    const worldRoot = $('worldPanel');
    const worldPanel = setupWorld({root:worldRoot, request:archiveChannel?.world,
      current:()=>active?.id || '', busy:()=>sending || varsBusy || awaitingReceipt(active?.id)});
    const worldKnowledgeRoot = $('worldKnowledgePanel');
    if (worldKnowledgeRoot && archiveChannel?.worldKnowledge) worldKnowledgeRoot.hidden = false;
    const worldWebNotice = $('worldWebNotice');
    if (worldWebNotice) worldWebNotice.hidden = Boolean(archiveChannel?.world || archiveChannel?.worldKnowledge);
    const worldKnowledgePanel = setupWorldKnowledgePanel({root:worldKnowledgeRoot, request:archiveChannel?.worldKnowledge,
      currentSession:()=>active?.id || '', busy:()=>sending || varsBusy || awaitingReceipt(active?.id)});
    function syncWorld() {
      worldPanel.reset();
      worldKnowledgePanel.reset();
      if (worldRoot.open && active) worldPanel.refresh();
      if (worldKnowledgeRoot?.open && active) worldKnowledgePanel.refresh();
    }
    const catchup = setupCatchup({send:archiveChannel?.request, current:()=>active?.id || '', notice:showToast});
    const messageAccess = setupMessageAccess({
      current: () => ({ sessionId: active?.id, generation, sourceVersion: scriptSourceVersion,
        turnId: bridgeTurns().findLast(t => t.role !== 'system')?.id, sending }),
      mount: mountScriptHost, notice: showToast,
      redraw(turnId, scope) {
        // Only re-create visible rows, never the script host or an active editor.
        for (const [index, row] of [...messageRows]) {
          if ((scope === 'all' || turns[index]?.id === turnId) && !row.contains(document.activeElement)) {
            disposeMessageRow(index, row);
          }
        }
        renderMessageWindow(true);
      }
    });
    function mountScriptHost(messagePage = null, messageDocument = null, messageViews = []) {
      const oldHost = $('scriptHostFrame');
      if (!oldHost) return;
      const host = oldHost.cloneNode(false);
      host.removeAttribute('srcdoc');
      host.style.pointerEvents = 'none';
      scriptHostActive = false;
      oldHost.replaceWith(host);
      scriptHostSession = active?.id || null;
      scriptButtonsMap = new Map();
      const activeScripts = (detail?.tavernScripts || []).filter(s => s.enabled && String(s.content || '').trim());
      if (!activeScripts.length || !active) {
        renderScriptButtonsBar();
        return;
      }
      const chunks = activeScripts.map(s => {
        const cfg = { scriptId: s.id, scriptName: s.name || s.id, buttons: s.buttons || [] };
        const safeCode = rewriteCardCDNImports(String(s.content || '')).replace(/<\/script>/gi, '<\\/script>');
        return `<script>(()=>{const _c=${JSON.stringify(cfg).replace(/</g,'\\u003c')};window.getScriptId=()=>_c.scriptId;window.getScriptName=()=>_c.scriptName;window.getButtonEvent=n=>\`script_button_\${_c.scriptId}_\${String(n??'')}\`;window.eventOnButton=(n,fn)=>window.eventOn(window.getButtonEvent(n),fn);window.getScriptButtons=()=>structuredClone(_c.buttons);window.replaceScriptButtons=bs=>{_c.buttons=Array.isArray(bs)?bs:[];parent.postMessage({type:'pi-tavern-script-buttons',scriptId:_c.scriptId,buttons:_c.buttons},'*')};})();<\/script>\n<script type="module">\n${safeCode}\n<\/script>`;
      }).join('\n');
      const hostHtml = `<!doctype html><html><head><meta charset="utf-8"></head><body>${chunks}</body></html>`;
      const iframeName = `TH-script--global--${active?.id || 'standby'}`;
      bindFrame(host, { iframeName });
      host.srcdoc = withBridge(hostHtml, { isHost: true, iframeName, messagePage, messageDocument, messageViews });
      renderScriptButtonsBar();
      return host;
    }
    function renderMessageProse(container, row, text, blocks, isRecentTurn, turnKey, turnIndex = -1) {
      container.replaceChildren();
      for (const part of text.split(/(\[\[PT_BLOCK_\d+\]\])/)) {
        const marker = /^\[\[PT_BLOCK_(\d+)\]\]$/.exec(part);
        if (marker) {
          const block = blocks[Number(marker[1])];
          if (block) container.append(renderBlockInProse(row, block, isRecentTurn, turnKey, turnIndex));
        } else if (part) {
          const formatted = document.createElement('template');
          formatted.innerHTML = formatSTMessage(part);
          container.append(formatted.content);
        }
      }
    }
    function renderTurn(t, isLatestAssistant = false, turnDepth = 0, turnIndex = -1, appendTo = $('messageList')) {
      const user = t.role === 'user';
      const row = node('article', `msg-row msg-${user ? 'user' : 'assistant'}`);
      const idxInTurns = turnIndex >= 0 ? turnIndex : turns.indexOf(t);
      const floorNum = idxInTurns >= 0 ? idxInTurns + 1 : 0;
      if (floorNum > 0) row.dataset.floor = String(floorNum);
      const { text, blocks } = t.__pending ? { text: String(t.content || ''), blocks: [] } : (renderedTurns.get(t) || extract(t.content, t.role, turnDepth));
      const speakerLabel = user ? activeUserName() : detail.summary.name;
      const metaRow = node('div', 'msg-meta');
      if (user && activeUserAvatar()) {
        const av = document.createElement('img');
        av.src = activeUserAvatar();
        av.alt = '';
        av.className = 'msg-user-avatar';
        metaRow.append(av);
      }
      metaRow.append(node('span', '', floorNum > 0 ? `${speakerLabel} · #${floorNum}` : speakerLabel));
      row.append(metaRow);
      const st = turnStateCache.get(t);
      if (st && !user && Array.isArray(st.traces) && st.traces.length) {
        const traceSlot = node('div', 'msg-traces');
        for (const tr of st.traces) {
          appendTraceEntry(traceSlot, tr.title || tr.toolName, tr.detail || '');
        }
        row.append(traceSlot);
      }
      const turnImages = Array.isArray(t.images) && t.images.length ? t.images : (Array.isArray(st?.images) ? st.images : []);
      if (turnImages.length) {
        const gal = node('div', 'msg-images-grid');
        for (const im of turnImages) {
          const src = im.dataUrl || (im.data ? `data:${im.mimeType || 'image/png'};base64,${im.data}` : '');
          if (!src) continue;
          const imgEl = document.createElement('img');
          imgEl.src = src;
          imgEl.alt = im.name || '附件图片';
          imgEl.className = 'msg-attached-img';
          imgEl.loading = 'lazy';
          const imgBtn = actionCardButton(
            'msg-attached-img-btn',
            () => window.open(src, '_blank', 'noopener'),
            `在新标签页查看图片：${im.name || '附件图片'}`,
            [imgEl]
          );
          gal.append(imgBtn);
        }
        if (gal.childNodes.length) row.append(gal);
      }
      const proseEl = node('div', 'msg-prose');
      const isRecentTurn = turnDepth <= 1;
      const turnKey = String(t.id ?? `d${turnDepth}`);
      if (t.__pending) proseEl.textContent = text;
      else renderMessageProse(proseEl, row, text, blocks, isRecentTurn, turnKey, idxInTurns);
      row.append(proseEl);
      const actions = node('div', 'msg-actions');
      if (!user && st?.swipes?.length > 1) {
        const curIdx = st.swipeIndex ?? (st.swipes.length - 1);
        const pill = node('span', 'swipe-pill');
        pill.append(
          button('', '‹', ui.command('history.swipe').bind(null, t.id, curIdx - 1), '上一条回复'),
          node('span', '', `${curIdx + 1} / ${st.swipes.length}`),
          button('', '›', ui.command('history.swipe').bind(null, t.id, curIdx + 1), '下一条回复')
        );
        actions.append(pill);
      }
      if (!user && isLatestAssistant) {
        actions.append(button('', '↻ 重新生成', ui.command('chat.regenerate')));
      }
      if (t.id && !t.__pending) {
        actions.append(
          button('', '编辑', () => startEditTurn(row, proseEl, t)),
          button('', '从此处分支', () => forkFromTurn(t.id)),
          button('', '删除', () => deleteTurnItem(t.id))
        );
      }
      if (actions.childNodes.length) row.append(actions);
      if (appendTo) appendTo.append(row);
      return row;
    }

    const messageVirtual = new MessageVirtualList({
      viewport: $('messageViewport'),
      list: $('messageList'),
      getTurns: () => turns,
      renderTurn: (turn, latest, depth, index) => renderTurn(turn, latest, depth, index, null),
      getTrailingRow: () => activeStreamRow,
      beforeDispose: row => {
        if (inlineFrame && row.contains(inlineFrame)) {
          inlineFrame = null;
          frameTurn = null;
        }
        for (const frame of row.querySelectorAll('iframe')) {
          for (const [key, value] of inlineLiveFrames) {
            if (value === frame) inlineLiveFrames.delete(key);
          }
          frame.removeAttribute('srcdoc');
        }
        for (const item of canvasItems) if (item.row === row) item.row = null;
      }
    });
    const messageRows = messageVirtual.rows;
    // All built-ins dispatch the same player actions as the classic controls.
    const controls = ['btnOpenLibrary', 'btnNewScratch', 'btnImportFiles', 'btnImportJsonl',
      'btnOpenSettings', 'btnTopbarPersona', 'btnToggleLeft', 'btnToggleRight'];
    const workspace = createWorkspaceUI(() => ({
      id: active?.id, generation, sending, ready: !active || generation === activeGeneration,
      floors: turns.length, player: activeUserName(), cards: cards.length, saves: sessions.length,
      active: active ? Object.freeze({ id: active.id, title: active.title }) : null
    }), {
      ...Object.fromEntries(controls.map(id => [id, () => $(id).click()])),
      'chat.submit': () => send($('composerInput').value, true),
      'chat.stop': () => abortCtrl?.abort(),
      'chat.regenerate': () => !sending && send('', false, true),
      'history.jump': scrollToFloor,
      'history.swipe': (id, index) => !sending && turns.some(t => t.id === id && !t.__pending) && switchSwipe(id, index),
      'variables.open': () => tab('diff'),
      'variables.apply': saveVars,
      'memory.open': () => tab('memory'),
      'memory.refresh': () => { loadLongTermMemories(); loadUsage(); },
      'sessions.open': id => sessions.some(s => s.id === id) && select(id),
    }, showToast);
    const { ui, publish } = workspace;
    const uiHost = setupUIHost(shell, {
      history: messageVirtual, jumpToFloor: floor => ui.run('history.jump', floor), ui
    });
    const palettes = setupPalettes(shell, { api, notify: showToast });
    window.addEventListener('pagehide', e => {
      if (!e.persisted) { palettes.dispose(); uiHost.dispose(); workspace.dispose(); }
    });
    const messageHeights = messageVirtual.heights;
    const rebuildMessagePrefix = () => messageVirtual.rebuildPrefix();
    const disposeMessageRow = (index, row) => messageVirtual.disposeRow(index, row);
    const clearMessageRows = () => messageVirtual.clearRows();
    const scheduleMessageWindow = () => messageVirtual.schedule();
    const renderMessageWindow = force => messageVirtual.render(force);
    const resetMessageWindow = options => {
      indexHistory({ preferNewest: options?.preferNewest });
      messageVirtual.reset(options);
      uiHost.reset();
      publish('history.changed');
    };
    const syncMessageWindow = options => {
      const plan = syncHistoryIncremental({ preferNewest: options?.preferNewest });
      if (!plan) {
        resetMessageWindow({ stickToBottom: options?.stickToBottom ?? true, keepMeasurements: true, preferNewest: options?.preferNewest });
        return;
      }
      messageVirtual.syncTail({
        dirtyIndices: plan.dirtyIndices,
        minChangedIndex: plan.minChangedIndex,
        stickToBottom: options?.stickToBottom
      });
      uiHost.reset();
      publish('history.changed');
    };
    const bottom = () => messageVirtual.bottom();

    function objectJSON(raw) {
      const obj = JSON.parse(raw || '{}');
      if (!obj || Array.isArray(obj) || typeof obj !== 'object') throw new Error('变量必须是 JSON 对象');
      return obj;
    }
    function getWorldOwnedPaths() {
      const paths = new Set();
      const specBindings = detail?.worldSpec?.bindings;
      if (Array.isArray(specBindings)) {
        for (const b of specBindings) {
          if (b?.path) paths.add(String(b.path));
        }
      }
      const cardId = active?.cardId;
      if (cardId && cardId !== '__scratch__') {
        const sc = sidecarCache.get(cardId);
        if (Array.isArray(sc?.manifest?.mirrors)) {
          for (const m of sc.manifest.mirrors) {
            if (m?.statPath) paths.add(String(m.statPath));
          }
        }
      }
      if (active?.id) {
        const extra = detectedOwnedPathsBySession.get(active.id);
        if (extra) {
          for (const p of extra) paths.add(p);
        }
      }
      return [...paths].sort();
    }
    function extractWorldOwnedPath(errMsg) {
      const m = String(errMsg || '').match(/owned by world state:\s*([^\s,;]+)/i);
      return m ? m[1] : '';
    }
    function renderVarsOwnedPaths() {
      const box = $('varsOwnedNotice');
      if (!box) return;
      const owned = getWorldOwnedPaths();
      if (!active || !owned.length) {
        box.replaceChildren();
        box.hidden = true;
        return;
      }
      box.replaceChildren();
      box.append(node('strong', 'panel-info-title', '只读世界状态路径（由世界规则托管，手动修改将被拒绝）'));
      const chips = node('div', 'owned-path-chips');
      for (const p of owned) {
        chips.append(node('code', 'owned-path-chip', p));
      }
      box.append(chips);
      box.hidden = false;
    }
    function diff() {
      const frag = document.createDocumentFragment();
      const visit = (a, b, path) => {
        for (const k of new Set([...Object.keys(a), ...Object.keys(b)])) {
          const key = path ? `${path}.${k}` : k;
          const before = Object.hasOwn(a, k), after = Object.hasOwn(b, k);
          const x = before ? a[k] : undefined, y = after ? b[k] : undefined;
          if (JSON.stringify(x) === JSON.stringify(y)) continue;
          if (x && y && [x, y].every(v => typeof v === 'object' && !Array.isArray(v))) visit(x, y, key);
          else {
            if (before) frag.append(node('div', 'diff-line diff-del', `- ${key}: ${JSON.stringify(x)}`));
            if (after) frag.append(node('div', 'diff-line diff-add', `+ ${key}: ${JSON.stringify(y)}`));
          }
        }
      };
      visit(prevVars, currVars, '');
      if (!frag.childNodes.length) frag.append(node('div', 'diff-line diff-mod', '无变更'));
      $('varsDiffView').replaceChildren(frag);
      $('varsEditor').value = JSON.stringify(currVars, null, 2);
      renderVarsOwnedPaths();
      syncCanvasVars();
      publish('variables.changed');
    }
    // Persist in input order. The writer needs the committed snapshot too, not
    // just sibling frames. Identical echoes must not restart the update loop.
    let variableWrites = Promise.resolve();
    function persistVariables(next, source, frame = null) {
      const sessionId = active.id, token = generation;
      const current = () => active?.id === sessionId && generation === token;
      const varsJson = JSON.stringify(next);
      const write = variableWrites.then(async () => {
        if (!current() || (frame && !frameIsCurrent(frame))) return false;
        if (JSON.stringify(currVars) === varsJson) return true;
        try {
          await api('sessions/vars', { sessionId, varsJson, source });
        } catch (err) {
          if (current()) syncCanvasVars();
          throw err;
        }
        if (!current()) return false;
        active.varsJson = varsJson;
        prevVars = currVars;
        currVars = next;
        diff();
        if (source === 'manual') loadVarsLedger();
        return true;
      });
      variableWrites = write.catch(() => {});
      return write;
    }
    async function saveVars() {
      if (!active || varsBusy) return;
      const errBanner = $('varsErrorBanner');
      clearInlineAlert(errBanner);
      let next;
      try {
        next = objectJSON($('varsEditor').value);
      } catch (err) {
        reportError(err, { bannerEl: errBanner, title: '变量 JSON 格式错误' });
        return;
      }
      varsBusy = $('btnApplyVars').disabled = true;
      try {
        await persistVariables(next, 'manual');
        clearInlineAlert(errBanner);
        showToast('已应用会话变量');
      } catch (err) {
        if (err instanceof ApiError && err.status === 403) {
          const ownedPath = extractWorldOwnedPath(err.message);
          if (ownedPath && active?.id) {
            if (!detectedOwnedPathsBySession.has(active.id)) detectedOwnedPathsBySession.set(active.id, new Set());
            detectedOwnedPathsBySession.get(active.id).add(ownedPath);
            renderVarsOwnedPaths();
          }
          reportError(err, {
            bannerEl: errBanner,
            title: ownedPath ? `受保护的世界状态路径（403）：${ownedPath}` : '拒绝修改受保护的世界状态路径（403）',
            note: '你的草稿已保留，请移除对该只读路径的修改后再应用。'
          });
        } else {
          reportError(err, { bannerEl: errBanner, title: '应用变量失败' });
        }
      } finally {
        varsBusy = $('btnApplyVars').disabled = false;
      }
    }
    function loreEntryKey(idx, e) {
      const u = e?.uid;
      return `${idx}:${u === undefined || u === null ? '' : u}`;
    }
    function baseLoreMode(e) {
      if (e?.enabled === false) return 'off';
      return e?.constant ? 'const' : 'key';
    }
    function getEffectiveLoreEntries() {
      const cardBase = (worldbookEntries && worldbookEntries.length) ? worldbookEntries : (detail?.loreEntries || []);
      const baseList = [...cardBase, ...(externalEntries || [])];
      return baseList.map((e, idx) => {
        const key = loreEntryKey(idx, e);
        const ov = loreOverrides?.[key];
        const origMode = baseLoreMode(e);
        const mode = (ov?.mode === 'const' || ov?.mode === 'key' || ov?.mode === 'off') ? ov.mode : origMode;
        const enabled = mode !== 'off';
        const constant = mode === 'const';
        const comment = typeof ov?.comment === 'string' ? ov.comment : (e.comment || '');
        const keys = Array.isArray(ov?.keys) ? ov.keys : (e.keys || []);
        const baseContent = typeof e.content === 'string' && e.content ? e.content : (e.preview || '');
        const content = typeof ov?.content === 'string' ? ov.content : baseContent;
        const charLength = Array.from(content).length;
        const preview = charLength > 140 ? Array.from(content).slice(0, 140).join('') + '…' : content;
        const modified = !!ov && (
          (ov.mode && ov.mode !== origMode) ||
          (typeof ov.comment === 'string' && ov.comment !== (e.comment || '')) ||
          (Array.isArray(ov.keys) && ov.keys.join('\x00') !== (e.keys || []).join('\x00')) ||
          (typeof ov.content === 'string' && ov.content !== baseContent)
        );
        return {
          ...e,
          enabled,
          constant,
          comment,
          keys,
          content,
          charLength,
          preview,
          _key: key,
          _idx: idx,
          _mode: mode,
          _origMode: origMode,
          _baseComment: e.comment || '',
          _baseKeys: e.keys || [],
          _baseContent: baseContent,
          _modified: modified
        };
      });
    }
    async function persistLoreOverrides(nextMap, toastMsg) {
      if (!active) return;
      const cardBase = (worldbookEntries && worldbookEntries.length) ? worldbookEntries : (detail?.loreEntries || []);
      const baseList = [...cardBase, ...(externalEntries || [])];
      const cleaned = {};
      baseList.forEach((base, idx) => {
        const key = loreEntryKey(idx, base);
        const ov = nextMap?.[key];
        if (!ov || typeof ov !== 'object') return;
        const entry = {};
        const origMode = baseLoreMode(base);
        if (ov.mode && ov.mode !== origMode) entry.mode = ov.mode;
        if (typeof ov.comment === 'string' && ov.comment.trim() !== (base.comment || '').trim()) entry.comment = ov.comment.trim();
        if (Array.isArray(ov.keys)) {
          const ks = ov.keys.map(s => String(s || '').trim()).filter(Boolean);
          if (ks.join('\x00') !== (base.keys || []).join('\x00')) entry.keys = ks;
        }
        const baseContent = typeof base.content === 'string' && base.content ? base.content : (base.preview || '');
        if (typeof ov.content === 'string' && ov.content !== baseContent) entry.content = ov.content;
        if (Object.keys(entry).length) cleaned[key] = entry;
      });
      loreOverrides = cleaned;
      const loreOverridesJson = Object.keys(cleaned).length ? JSON.stringify(cleaned) : '{}';
      const sid = active.id;
      active.loreOverridesJson = loreOverridesJson === '{}' ? '' : loreOverridesJson;
      lore();
      const res = await api('sessions/lore-overrides', { sessionId: sid, loreOverridesJson });
      if (active?.id === sid && res?.session) {
        active.loreOverridesJson = res.session.loreOverridesJson || '';
        upsert(active);
      }
      if (toastMsg) showToast(toastMsg);
    }
    function setInspectorSubTab(sub) {
      inspectorSubTab = sub || 'lore';
      document.querySelectorAll('#panelInspector .subtab-btn').forEach(btn => {
        const onSub = btn.dataset.subtab === inspectorSubTab;
        btn.classList.toggle('is-active', onSub);
        btn.setAttribute('aria-selected', String(onSub));
      });
      if ($('inspSubLore')) $('inspSubLore').hidden = inspectorSubTab !== 'lore';
      if ($('inspSubPrompts')) $('inspSubPrompts').hidden = inspectorSubTab !== 'prompts';
      if ($('inspSubMeta')) $('inspSubMeta').hidden = inspectorSubTab !== 'meta';
      inspectorSubtabs?.sync();
      if (inspectorSubTab === 'meta' && active?.cardId && active.cardId !== '__scratch__') {
        ensureWorkspaceLoaded(active.cardId);
      }
    }
    function formatPosChip(e) {
      if (e.position === 0) return '前文';
      if (e.position === 1) return '后文';
      if (e.position === 4) return `D${e.depth ?? 4}`;
      if (e.depth !== undefined && e.depth !== null && e.depth > 0) return `D${e.depth}`;
      return '常驻位';
    }
    function lore() {
      const list = $('inspectorLoreList');
      if (!list) return;
      const all = getEffectiveLoreEntries();
      const total = all.length;
      let constCnt = 0, keyCnt = 0, offCnt = 0, modCnt = 0, activeChars = 0;
      for (const e of all) {
        if (e._mode === 'const') { constCnt++; activeChars += e.charLength || 0; }
        else if (e._mode === 'key') { keyCnt++; activeChars += e.charLength || 0; }
        else offCnt++;
        if (e._modified) modCnt++;
      }
      if ($('subtabLoreCount')) $('subtabLoreCount').textContent = String(total);
      if ($('loreStatsText')) {
        $('loreStatsText').textContent = total
          ? `共 ${total} 条 · 常驻 ${constCnt} · 关键词 ${keyCnt} · 禁用 ${offCnt} · 启用 ${activeChars.toLocaleString()} 字`
          : (active?.cardId === '__scratch__' ? '灵感无卡模式（可使用顶栏临时设定）' : '当前卡片未包含世界书词条');
      }
      const resetAllBtn = $('btnResetAllLore');
      if (resetAllBtn) {
        resetAllBtn.hidden = modCnt === 0;
        resetAllBtn.textContent = `↺ 恢复默认 (${modCnt})`;
      }
      document.querySelectorAll('#loreModeFilters .lore-pill').forEach(btn => {
        btn.classList.toggle('is-active', btn.dataset.loreFilter === loreModeFilter);
      });

      const q = lower(($('loreFilterInput')?.value || '').trim());
      list.replaceChildren();
      const visible = all.filter(e => {
        if (loreModeFilter === 'const' && e._mode !== 'const') return false;
        if (loreModeFilter === 'key' && e._mode !== 'key') return false;
        if (loreModeFilter === 'off' && e._mode !== 'off') return false;
        if (loreModeFilter === 'modified' && !e._modified) return false;
        if (q && !matches([e.comment, e.content, e.preview, ...(e.keys || []), ...(e.secondaryKeys || [])], q)) return false;
        return true;
      });

      if (!visible.length) {
        list.append(node('div', 'empty-hint', total ? '没有匹配筛选条件的世界书词条' : '暂无世界书词条'));
        return;
      }

      const modeCycle = { const: 'key', key: 'off', off: 'const' };
      const modeLabel = { const: '常驻', key: '关键词', off: '禁用' };
      const dotClass = { const: 'dot-const', key: 'dot-key', off: 'dot-off' };

      for (const e of visible) {
        const isOpen = expandedLoreKeys.has(e._key);
        const cardEl = node('article', `lore-card${e._mode === 'off' ? ' is-off' : ''}${e._modified ? ' is-modified' : ''}${isOpen ? ' is-open' : ''}`);
        cardEl.dataset.loreKey = e._key;

        const head = node('div', 'lore-card-head');
        const lampBtn = node('button', `lore-lamp-btn mode-${e._mode}`);
        lampBtn.type = 'button';
        lampBtn.title = '点击切换状态灯：常驻蓝灯 → 关键词绿灯 → 禁用';
        lampBtn.append(node('span', `dot ${dotClass[e._mode]}`), node('span', '', modeLabel[e._mode]));
        lampBtn.addEventListener('click', ev => {
          ev.stopPropagation();
          const nextMode = modeCycle[e._mode] || 'const';
          const nextMap = { ...loreOverrides, [e._key]: { ...(loreOverrides[e._key] || {}), mode: nextMode } };
          run(() => persistLoreOverrides(nextMap, `「${e.comment || '#' + e._idx}」已切换为 ${modeLabel[nextMode]}`));
        });

        const bodyId = `lore-body-${e._idx ?? e.uid ?? ++fieldSeq}`;
        const titleEl = node('span', 'lore-card-title', e.comment || `未命名词条 #${e.uid ?? e._idx}`);
        const badges = node('span', 'lore-card-badges');
        badges.append(node('span', 'lore-meta-chip', formatPosChip(e)));
        if (e.order) badges.append(node('span', 'lore-meta-chip', `#${e.order}`));
        badges.append(node('span', '', `${e.charLength ?? 0}字`), node('span', 'lore-chevron', '▾'));
        const toggleChildren = [titleEl];
        if (e._modified) toggleChildren.push(node('span', 'lore-mod-tag', '已改'));
        toggleChildren.push(badges);
        const toggleBtn = disclosureButton('lore-card-toggle', isOpen, isOpen ? bodyId : '', () => {
          if (expandedLoreKeys.has(e._key)) expandedLoreKeys.delete(e._key);
          else expandedLoreKeys.add(e._key);
          lore();
          restoreFocusByKey(list, 'data-lore-toggle', e._key);
        }, toggleChildren);
        toggleBtn.dataset.loreToggle = e._key;
        head.append(lampBtn, toggleBtn);
        cardEl.append(head);

        if (!isOpen) {
          if (e.keys?.length) {
            const kr = node('div', 'lore-keys-row');
            e.keys.slice(0, 5).forEach(k => kr.append(node('span', 'lore-key-chip', k)));
            if (e.keys.length > 5) kr.append(node('span', 'lore-key-chip', `+${e.keys.length - 5}`));
            cardEl.append(kr);
          }
          if (e.preview) cardEl.append(node('p', 'lore-preview-line', e.preview));
        } else {
          const body = node('div', 'lore-card-body');
          body.id = bodyId;
          const topbar = node('div', 'lore-body-topbar');
          const seg = node('div', 'lore-mode-seg');
          for (const [m, txt] of [['const', '🔵 常驻'], ['key', '🟢 关键词'], ['off', '⚫ 禁用']]) {
            const sb = node('button', `lore-seg-btn${e._mode === m ? ' is-selected' : ''}`, txt);
            sb.type = 'button';
            sb.addEventListener('click', () => {
              const nextMap = { ...loreOverrides, [e._key]: { ...(loreOverrides[e._key] || {}), mode: m } };
              run(() => persistLoreOverrides(nextMap, `已设为 ${txt}`));
            });
            seg.append(sb);
          }
          const rightTools = node('div', 'lore-mode-seg');
          const copyBtn = node('button', 'lore-seg-btn', '📋 复制');
          copyBtn.type = 'button';
          copyBtn.addEventListener('click', () => {
            navigator.clipboard?.writeText(e.content || '').then(() => showToast('已复制词条全文'));
          });
          rightTools.append(copyBtn);
          if (e._modified) {
            const revertBtn = node('button', 'lore-seg-btn', '↺ 还原此条');
            revertBtn.type = 'button';
            revertBtn.addEventListener('click', () => {
              const nextMap = { ...loreOverrides };
              delete nextMap[e._key];
              run(() => persistLoreOverrides(nextMap, `已还原「${e._baseComment || '#' + e._idx}」为原卡默认`));
            });
            rightTools.append(revertBtn);
          }
          topbar.append(seg, rightTools);

          const titleField = node('label', 'lore-field-label', '词条标题');
          const titleInp = node('input');
          titleInp.type = 'text';
          titleInp.value = e.comment || '';
          titleField.append(titleInp);

          const keysField = node('label', 'lore-field-label', '触发关键词（多个用英文或中文逗号分隔）');
          const keysInp = node('input');
          keysInp.type = 'text';
          keysInp.placeholder = '例如：星港, 商业街, 千叶';
          keysInp.value = (e.keys || []).join(', ');
          keysField.append(keysInp);

          const contentField = node('label', 'lore-field-label', '词条正文（仅在当前会话生效，不修改磁盘原卡片文件）');
          const contentTa = node('textarea', 'lore-content-editor');
          contentTa.value = e.content || '';
          contentField.append(contentTa);

          const footer = node('div', 'lore-body-footer');
          const hint = node('small', '', `位置 ${formatPosChip(e)} · 权重 Order ${e.order ?? 0} · UID ${e.uid ?? e._idx}`);
          const saveBtn = node('button', 'lore-save-btn', '💾 保存本条修改');
          saveBtn.type = 'button';
          const markDirty = () => saveBtn.classList.add('is-dirty');
          titleInp.addEventListener('input', markDirty);
          keysInp.addEventListener('input', markDirty);
          contentTa.addEventListener('input', markDirty);

          const commitEntryEdit = () => {
            const parsedKeys = keysInp.value.split(/[,，]/).map(s => s.trim()).filter(Boolean);
            const nextMap = {
              ...loreOverrides,
              [e._key]: {
                ...(loreOverrides[e._key] || {}),
                mode: e._mode,
                comment: titleInp.value.trim(),
                keys: parsedKeys,
                content: contentTa.value
              }
            };
            run(() => persistLoreOverrides(nextMap, `已保存「${titleInp.value.trim() || e.comment || '#' + e._idx}」本局覆盖`));
          };
          saveBtn.addEventListener('click', commitEntryEdit);
          contentTa.addEventListener('keydown', ev => {
            if ((ev.ctrlKey || ev.metaKey) && ev.key === 'Enter') {
              ev.preventDefault();
              commitEntryEdit();
            }
          });
          footer.append(hint, saveBtn);
          body.append(topbar, titleField, keysField, contentField, footer);
          cardEl.append(body);
        }
        list.append(cardEl);
      }
    }
    async function ensureWorkspaceLoaded(cardId, force = false) {
      if (!cardId || cardId === '__scratch__') return null;
      const existing = workspaceCache.get(cardId);
      if (existing?.loaded && !force) return existing;
      if (existing?.loading) return existing.loading;
      const promise = api(`cards/workspace${query(cardId)}`).then(res => {
        const entry = {
          loaded: true,
          mode: res.mode || 'legacy',
          available: !!res.available,
          files: Array.isArray(res.files) ? res.files : []
        };
        workspaceCache.set(cardId, entry);
        if (loadedCardDetail?.cardId === cardId && loadedCardDetail.result) {
          loadedCardDetail.result.workspaceMode = entry.mode;
          loadedCardDetail.result.workspaceAvailable = entry.available;
        }
        if (active?.cardId === cardId) renderCompatWorkspace();
        return entry;
      }).catch(() => {
        const entry = { loaded: true, mode: loadedCardDetail?.result?.workspaceMode || 'legacy', available: !!loadedCardDetail?.result?.workspaceAvailable, files: [] };
        workspaceCache.set(cardId, entry);
        return entry;
      });
      workspaceCache.set(cardId, { ...(existing || {}), loading: promise });
      return promise;
    }

    async function ensureSidecarLoaded(cardId, force = false) {
      if (!cardId || cardId === '__scratch__') return null;
      const existing = sidecarCache.get(cardId);
      if (existing?.loaded && !force) return existing;
      if (existing?.loading && !force) return existing.loading;
      const loadSeq = sidecarEditorStore.beginLoad(cardId);
      const promise = api(`cards/sidecar${query(cardId)}`).then(res => {
        const entry = {
          loaded: true,
          exists: !!res.exists,
          manifest: res.manifest || null
        };
        sidecarCache.set(cardId, entry);
        const applied = sidecarEditorStore.applyLoaded(cardId, entry, loadSeq);
        if (active?.cardId === cardId) {
          renderVarsOwnedPaths();
          if (sidecarEditorStore.get(cardId).open && !applied.stale) {
            renderCompatWorkspace();
          }
        }
        return entry;
      }).catch(() => {
        const entry = { loaded: true, exists: false, manifest: null };
        sidecarCache.set(cardId, entry);
        const applied = sidecarEditorStore.applyLoaded(cardId, entry, loadSeq);
        if (active?.cardId === cardId && sidecarEditorStore.get(cardId).open && !applied.stale) {
          renderCompatWorkspace();
        }
        return entry;
      });
      sidecarCache.set(cardId, { ...(existing || {}), loading: promise });
      return promise;
    }

    function formatBytes(n) {
      const v = Number(n) || 0;
      if (v >= 1024) return `${(v / 1024).toFixed(1)} KiB`;
      return `${v} B`;
    }

    function renderCompatWorkspace() {
      const host = $('inspectorCompatWorkspace');
      if (!host) return;
      const cardId = active?.cardId || '';
      const res = loadedCardDetail?.cardId === cardId ? loadedCardDetail.result : null;
      if (!active || !cardId || cardId === '__scratch__' || res?.isScratch) {
        host.replaceChildren();
        host.hidden = true;
        return;
      }

      const compat = res?.compatibility || detail?.compatibility || null;
      const wsEntry = workspaceCache.get(cardId);
      const wsMode = wsEntry?.loaded ? wsEntry.mode : (res?.workspaceMode || 'legacy');
      const wsAvail = wsEntry?.loaded ? wsEntry.available : !!res?.workspaceAvailable;
      const wsFiles = Array.isArray(wsEntry?.files) ? wsEntry.files : [];
      const scEntry = sidecarCache.get(cardId);
      const prevEditor = document.activeElement?.id === 'sidecarRulesEditor' ? document.activeElement : null;
      const prevEditorFocus = prevEditor && host.contains(prevEditor)
        ? { start: prevEditor.selectionStart, end: prevEditor.selectionEnd, scrollTop: prevEditor.scrollTop }
        : null;

      host.replaceChildren();
      host.hidden = false;

      const head = node('div', 'compat-ws-head');
      head.append(node('h3', 'compat-ws-title', '兼容与工作区'));
      host.append(head);

      // 1. Compatibility diagnostics
      const diagSec = node('div', 'compat-ws-section');
      diagSec.append(node('div', 'compat-ws-label', '兼容性诊断'));

      const warnings = Array.isArray(compat?.warnings) ? compat.warnings : [];
      const droppedAssets = Array.isArray(compat?.droppedAssets) ? compat.droppedAssets : [];
      const unknownExts = Array.isArray(compat?.unknownExtensions) ? compat.unknownExtensions : [];
      const migrationHints = Array.isArray(compat?.migrationHints) ? compat.migrationHints : [];
      const scriptDiags = Array.isArray(compat?.scriptDiagnostics) ? compat.scriptDiagnostics : [];

      const badgeRow = node('div', 'compat-badge-row');
      const fmt = String(compat?.format || 'unknown').toUpperCase();
      badgeRow.append(node('span', 'compat-chip', `格式 ${fmt}`));
      badgeRow.append(node('span', 'compat-chip', compat?.hasEmbeddedAvatar ? '内嵌头像' : '无内嵌头像'));
      badgeRow.append(node('span', `compat-chip ${warnings.length ? 'is-warn' : 'is-ok'}`, warnings.length ? `${warnings.length} 条警告` : '无警告'));
      if (scriptDiags.length) {
        badgeRow.append(node('span', 'compat-chip', `${scriptDiags.length} 个脚本`));
      }
      diagSec.append(badgeRow);

      if (warnings.length) {
        const callout = node('div', 'compat-warn-callout', warnings[0]);
        if (warnings.length > 1) {
          callout.append(node('span', 'compat-warn-more', `（另有 ${warnings.length - 1} 条警告）`));
        }
        diagSec.append(callout);
      }

      const hasExtraDiag = warnings.length > 0 || droppedAssets.length > 0 || unknownExts.length > 0 || migrationHints.length > 0 || scriptDiags.length > 0;
      if (hasExtraDiag) {
        const det = node('details', 'compat-details');
        const sum = node('summary', '', '脚本与扩展详情');
        const body = node('div', 'compat-details-body');

        if (warnings.length) {
          body.append(node('div', 'compat-detail-heading', `警告 (${warnings.length})`));
          const ul = node('ul', 'compat-detail-list');
          for (const w of warnings) ul.append(node('li', '', w));
          body.append(ul);
        }
        if (droppedAssets.length) {
          body.append(node('div', 'compat-detail-heading', `已跳过/丢弃资源 (${droppedAssets.length})`));
          const ul = node('ul', 'compat-detail-list');
          for (const a of droppedAssets) {
            const parts = [a.path || '未知路径', a.mediaCategory, a.disposition, a.reason].filter(Boolean);
            ul.append(node('li', 'compat-mono-item', parts.join(' · ')));
          }
          body.append(ul);
        }
        if (unknownExts.length) {
          body.append(node('div', 'compat-detail-heading', `未识别扩展 (${unknownExts.length})`));
          const chips = node('div', 'compat-badge-row');
          for (const ext of unknownExts) chips.append(node('code', 'compat-chip', ext));
          body.append(chips);
        }
        if (migrationHints.length) {
          body.append(node('div', 'compat-detail-heading', `迁移提示 (${migrationHints.length})`));
          const ul = node('ul', 'compat-detail-list');
          for (const h of migrationHints) ul.append(node('li', '', h));
          body.append(ul);
        }
        if (scriptDiags.length) {
          body.append(node('div', 'compat-detail-heading', `脚本运行时诊断 (${scriptDiags.length})`));
          const stack = node('div', 'compat-script-list');
          for (const sd of scriptDiags) {
            const item = node('div', 'compat-script-item');
            const titleLine = node('div', 'compat-script-title');
            titleLine.append(
              node('strong', '', sd.name || sd.source || '脚本'),
              node('span', 'compat-chip', sd.enabled === false ? '禁用' : '启用')
            );
            item.append(titleLine);
            const metaLine = node('div', 'compat-script-meta', `直连: ${sd.directStatus || '—'} · Pi RPC: ${sd.piRpcStatus || '—'}`);
            item.append(metaLine);
            if (Array.isArray(sd.stubbedApis) && sd.stubbedApis.length) {
              const apiRow = node('div', 'compat-badge-row');
              for (const apiName of sd.stubbedApis) apiRow.append(node('code', 'compat-chip is-warn', apiName));
              item.append(apiRow);
            }
            stack.append(item);
          }
          body.append(stack);
        }
        det.append(sum, body);
        diagSec.append(det);
      }
      host.append(diagSec);

      // 2. Workspace mode switcher + read-only file list
      const modeSec = node('div', 'compat-ws-section');
      modeSec.append(node('div', 'compat-ws-label', '工作区模式'));
      const seg = node('div', 'compat-mode-seg');
      seg.setAttribute('role', 'group');
      seg.setAttribute('aria-label', '工作区模式切换');
      const modes = [
        ['legacy', '传统'],
        ['hybrid', '混合'],
        ['workspace_first', '工作区优先']
      ];
      for (const [val, label] of modes) {
        const btn = node('button', `compat-mode-btn${wsMode === val ? ' is-active' : ''}`, label);
        btn.type = 'button';
        btn.dataset.workspaceMode = val;
        btn.setAttribute('aria-pressed', String(wsMode === val));
        btn.addEventListener('click', () => run(async () => {
          if (wsMode === val) return;
          btn.disabled = true;
          try {
            const out = await api('cards/workspace/mode', { cardId, mode: val }, 'PUT');
            const prev = workspaceCache.get(cardId) || {};
            workspaceCache.set(cardId, { ...prev, loaded: true, mode: out.mode || val, available: !!out.available, files: prev.files || [] });
            if (loadedCardDetail?.cardId === cardId && loadedCardDetail.result) {
              loadedCardDetail.result.workspaceMode = out.mode || val;
              loadedCardDetail.result.workspaceAvailable = !!out.available;
            }
            renderCompatWorkspace();
            showToast(`工作区模式已切换为「${label}」`);
          } finally {
            btn.disabled = false;
          }
        }));
        seg.append(btn);
      }
      modeSec.append(seg);

      const wsStatusText = wsAvail
        ? `只读工作区已就绪 · ${wsEntry?.loaded ? `${wsFiles.length} 个文件` : '加载文件列表中…'}`
        : '尚未导出只读工作区';
      modeSec.append(node('div', 'compat-ws-sub', wsStatusText));

      if (wsAvail) {
        const filesDet = node('details', 'compat-details');
        filesDet.append(node('summary', '', `查看只读工作区文件 (${wsFiles.length})`));
        const filesBody = node('div', 'compat-details-body');
        if (!wsEntry?.loaded) {
          filesBody.append(node('div', 'compat-ws-sub', '正在加载文件列表…'));
          filesDet.addEventListener('toggle', () => {
            if (filesDet.open) ensureWorkspaceLoaded(cardId, true);
          });
        } else if (!wsFiles.length) {
          filesBody.append(node('div', 'compat-ws-sub', '工作区目录为空'));
        } else {
          const ul = node('ul', 'compat-file-list');
          for (const f of wsFiles) {
            const li = node('li', 'compat-file-item');
            li.append(
              node('code', 'compat-file-path', f.path || f.name || ''),
              node('span', 'compat-file-size', f.isDir ? '目录' : formatBytes(f.size))
            );
            ul.append(li);
          }
          filesBody.append(ul);
        }
        filesDet.append(filesBody);
        modeSec.append(filesDet);
      }
      host.append(modeSec);

      // 3. Guarded workspace export
      const exportSec = node('div', 'compat-ws-section');
      exportSec.append(node('div', 'compat-ws-label', '工作区导出'));
      const exportRow = node('div', 'compat-export-row');
      const exportBtn = node('button', 'compat-export-btn', '导出到工作区');
      exportBtn.type = 'button';
      exportBtn.id = 'btnExportCardWorkspace';
      exportRow.append(exportBtn, node('span', 'compat-ws-sub', '仅导出静态世界书与规则'));
      exportSec.append(exportRow);

      const exportAlert = node('div', 'inline-alert is-error');
      exportAlert.setAttribute('role', 'alert');
      exportAlert.hidden = true;
      const exportOkBox = node('div', 'compat-export-ok');
      exportOkBox.hidden = true;

      if (compatExportState && compatExportState.cardId === cardId) {
        if (compatExportState.ok) {
          exportOkBox.textContent = compatExportState.summary;
          exportOkBox.hidden = false;
        } else if (compatExportState.error) {
          renderInlineAlert(exportAlert, compatExportState.error, {
            title: '导出冲突（HTTP 409）',
            note: '以下文件已被手动修改，本次导出已中止，未覆盖任何文件。'
          });
        }
      }

      exportBtn.addEventListener('click', () => run(async () => {
        exportBtn.disabled = true;
        clearInlineAlert(exportAlert);
        exportOkBox.hidden = true;
        try {
          const out = await api('cards/workspace/export', { cardId, includeMemories: false }, 'POST');
          const exp = out.export || {};
          const writtenCount = Array.isArray(exp.filesWritten) ? exp.filesWritten.length : 0;
          const loreCount = Number(exp.loreExported) || 0;
          const sidecarPart = exp.sidecarExported ? '，含 world_rules.json' : '';
          const summary = `已导出 ${writtenCount} 个文件（${loreCount} 条世界书${sidecarPart}）`;
          compatExportState = { cardId, ok: true, summary, error: null };
          await ensureWorkspaceLoaded(cardId, true);
          showToast(summary);
          renderCompatWorkspace();
        } catch (err) {
          if (err instanceof ApiError && err.status === 409) {
            compatExportState = { cardId, ok: false, summary: '', error: err };
            reportError(err, {
              bannerEl: exportAlert,
              title: '导出冲突（HTTP 409）',
              note: '以下文件已被手动修改，本次导出已中止，未覆盖任何文件。'
            });
          } else {
            reportError(err, { bannerEl: exportAlert, title: '工作区导出失败' });
          }
        } finally {
          exportBtn.disabled = false;
        }
      }));
      exportSec.append(exportOkBox, exportAlert);
      host.append(exportSec);

      // 4. Collapsible world_rules.json sidecar editor (per-card isolated state)
      const scState = sidecarEditorStore.get(cardId);
      const sidecarSec = node('div', 'compat-ws-section');
      const scDet = node('details', 'compat-sidecar-details');
      scDet.open = scState.open;
      const scSum = node('summary', 'compat-sidecar-summary');
      const scMeta = node('div', 'compat-sidecar-meta');
      const scTitleRow = node('div', 'compat-sidecar-title');
      scTitleRow.append(document.createTextNode('世界规则 (world_rules.json)'));
      const dirtyBadge = node('span', 'compat-sidecar-dirty-badge', '未保存');
      dirtyBadge.hidden = !scState.dirty;
      scTitleRow.append(dirtyBadge);
      scMeta.append(scTitleRow);
      const ruleCount = scEntry?.manifest?.rules?.length || 0;
      const mirrorCount = scEntry?.manifest?.mirrors?.length || 0;
      const scSubText = scEntry?.loaded
        ? (scEntry.exists ? `${ruleCount} 条规则 · ${mirrorCount} 条镜像` : '尚未创建侧车规则')
        : '点击展开并加载侧车规则';
      scMeta.append(node('div', 'compat-ws-sub', scSubText));
      const scEditTag = node('span', 'compat-sidecar-pill', scState.open ? '收起' : '编辑');
      scSum.append(scMeta, scEditTag);
      scDet.append(scSum);

      const scBody = node('div', 'compat-sidecar-body');
      const scTa = node('textarea', 'compat-sidecar-editor');
      scTa.id = 'sidecarRulesEditor';
      scTa.rows = 10;
      scTa.spellcheck = false;
      scTa.setAttribute('aria-label', '世界规则 world_rules.json');
      scTa.value = sidecarEditorStore.getDisplayText(cardId, scEntry);

      const sizeLine = node('div', 'compat-sidecar-size');
      const sizeWarn = node('div', 'inline-alert is-warn');
      sizeWarn.setAttribute('role', 'alert');
      sizeWarn.hidden = true;
      const fieldErrBox = node('div', 'inline-alert is-error');
      fieldErrBox.id = 'sidecarFieldErrors';
      fieldErrBox.setAttribute('role', 'alert');
      fieldErrBox.hidden = true;
      if (scState.error) {
        renderInlineAlert(fieldErrBox, scState.error, { title: scState.errorTitle || 'world_rules.json 校验失败' });
      }

      const saveBar = node('div', 'compat-sidecar-actions');
      const btnGroup = node('div', 'compat-sidecar-btn-group');
      const discardBtn = node('button', 'compat-sidecar-discard', '放弃更改');
      discardBtn.type = 'button';
      discardBtn.id = 'btnDiscardSidecarDraft';
      discardBtn.hidden = !scState.dirty;
      const saveBtn = node('button', 'compat-sidecar-save', '保存 world_rules.json');
      saveBtn.type = 'button';
      saveBtn.id = 'btnSaveSidecarRules';

      const updateSizeIndicator = () => {
        const bytes = new TextEncoder().encode(scTa.value).length;
        sizeLine.textContent = `大小：${bytes} / ${MAX_DECLARATIVE_MANIFEST_BYTES} 字节 (64 KiB)`;
        const over = bytes > MAX_DECLARATIVE_MANIFEST_BYTES;
        sizeLine.classList.toggle('is-over', over);
        if (over) {
          renderInlineAlert(sizeWarn, `当前 JSON 大小（${bytes} 字节）超过 64 KiB (${MAX_DECLARATIVE_MANIFEST_BYTES} 字节) 上限，无法保存。`, { title: '超出大小限制' });
        } else {
          clearInlineAlert(sizeWarn);
        }
        saveBtn.disabled = over;
      };
      scTa.addEventListener('input', () => {
        sidecarEditorStore.updateDraft(cardId, scTa.value, sidecarCache.get(cardId));
        dirtyBadge.hidden = !scState.dirty;
        discardBtn.hidden = !scState.dirty;
        updateSizeIndicator();
      });
      updateSizeIndicator();

      discardBtn.addEventListener('click', () => run(async () => {
        if (!scState.dirty) return;
        const ans = await promptDialog.confirm({
          title: '放弃未保存的世界规则更改？',
          message: '当前 world_rules.json 存在未保存的编辑内容，确认放弃并恢复为已保存内容吗？',
          confirmLabel: '放弃更改',
          cancelLabel: '继续编辑',
          danger: true
        });
        if (!ans.confirmed) return;
        sidecarEditorStore.discardDraft(cardId, sidecarCache.get(cardId));
        renderCompatWorkspace();
        showToast('已恢复为已保存的 world_rules.json');
      }));

      saveBtn.addEventListener('click', () => run(async () => {
        clearInlineAlert(fieldErrBox);
        sidecarEditorStore.clearError(cardId);
        const bytes = new TextEncoder().encode(scTa.value).length;
        if (bytes > MAX_DECLARATIVE_MANIFEST_BYTES) {
          updateSizeIndicator();
          return;
        }
        let parsedManifest;
        try {
          parsedManifest = JSON.parse(scTa.value);
        } catch (err) {
          const parseErr = new Error(`JSON 语法错误：${err.message}`);
          sidecarEditorStore.recordSaveError(cardId, parseErr, 'world_rules.json 解析失败');
          reportError(parseErr, { bannerEl: fieldErrBox, title: 'world_rules.json 解析失败' });
          return;
        }
        saveBtn.disabled = true;
        try {
          const out = await api('cards/sidecar', { cardId, manifest: parsedManifest }, 'PUT');
          const savedManifest = out.manifest || parsedManifest;
          sidecarCache.set(cardId, { loaded: true, exists: true, manifest: savedManifest });
          sidecarEditorStore.applySaved(cardId, savedManifest);
          renderVarsOwnedPaths();
          showToast('已保存 world_rules.json');
          renderCompatWorkspace();
        } catch (err) {
          sidecarEditorStore.recordSaveError(cardId, err, 'world_rules.json 校验失败');
          reportError(err, { bannerEl: fieldErrBox, title: 'world_rules.json 校验失败' });
        } finally {
          saveBtn.disabled = false;
          updateSizeIndicator();
        }
      }));

      btnGroup.append(discardBtn, saveBtn);
      saveBar.append(sizeLine, btnGroup);
      scBody.append(scTa, sizeWarn, fieldErrBox, saveBar);
      scDet.append(scBody);

      scDet.addEventListener('toggle', () => {
        sidecarEditorStore.setOpen(cardId, scDet.open);
        scEditTag.textContent = scDet.open ? '收起' : '编辑';
        if (scDet.open && !sidecarCache.get(cardId)?.loaded) {
          scTa.placeholder = '正在加载 world_rules.json…';
          ensureSidecarLoaded(cardId, true);
        }
      });

      sidecarSec.append(scDet);
      host.append(sidecarSec);

      if (prevEditorFocus && scDet.open) {
        scTa.focus();
        try { scTa.setSelectionRange(prevEditorFocus.start, prevEditorFocus.end); } catch {}
        scTa.scrollTop = prevEditorFocus.scrollTop;
      }
    }

    function inspector() {
      const metaBox = $('inspectorMeta');
      const prompts = $('inspectorPrompts');
      const regex = $('inspectorRegexList');
      if (metaBox) metaBox.replaceChildren();
      if (prompts) prompts.replaceChildren();
      if (regex) regex.replaceChildren();

      if (detail?.summary) {
        const s = detail.summary;
        const cells = [
          ['角色名称', s.name || '—'],
          ['卡片规格', s.spec || (active?.cardId === '__scratch__' ? 'Scratchpad' : 'CCv2/v3')],
          ['创作者', s.creator || '未知'],
          ['卡片版本', s.characterVersion || '—'],
          ['开场白数', `${greetings.length || s.greetingCount || 0} 段`],
          ['世界书词条', `${(worldbookEntries?.length || detail.loreEntries?.length || 0)} 条`]
        ];
        for (const [k, v] of cells) {
          const cell = node('div', 'insp-meta-cell');
          cell.append(node('small', '', k), node('strong', '', String(v)));
          metaBox?.append(cell);
        }
        if (s.tags?.length) {
          const tagCell = node('div', 'insp-meta-cell');
          tagCell.style.gridColumn = '1 / -1';
          tagCell.append(node('small', '', '角色标签'), node('strong', '', s.tags.join(' · ')));
          metaBox?.append(tagCell);
        }
      }

      if (detail && prompts) {
        const promptDefs = [
          ['description', '角色描述 · Description'],
          ['personality', '性格特征 · Personality'],
          ['scenario', '场景背景 · Scenario'],
          ['systemPrompt', '系统指令 · System Prompt'],
          ['firstMessage', '首段开场白 · First Message'],
          ['mesExample', '对话范例 · Example'],
          ['creatorNotes', '作者备注 · Creator Notes']
        ];
        let renderedCount = 0;
        for (const [key, label] of promptDefs) {
          const val = String(detail[key] || '').trim();
          if (!val) continue;
          const det = node('details', 'insp-section-card');
          if (renderedCount === 0) det.open = true;
          renderedCount++;
          const sum = node('summary');
          sum.append(node('span', '', label), node('span', 'subtab-count', `${Array.from(val).length} 字`));
          const body = node('div', 'insp-section-body', val);
          det.append(sum, body);
          prompts.append(det);
        }
        if (!renderedCount) {
          prompts.append(node('div', 'empty-hint', '当前会话未绑定角色卡固定设定'));
        }
      }

      const rxList = detail?.regexScripts || [];
      if ($('inspRegexCount')) $('inspRegexCount').textContent = String(rxList.length);
      if (regex) {
        if (!rxList.length) {
          regex.append(node('div', 'empty-hint', '当前卡片未包含正则脚本'));
        } else {
          const scopeLabels = { 1: '用户输入', 2: 'AI回复', 3: '快捷命令', 5: '世界书', 6: '推理思考' };
          for (const r of rxList) {
            const det = node('details', 'insp-section-card');
            if (r.disabled) det.style.opacity = '0.6';
            const sum = node('summary');
            const scopes = (r.placement || []).map(p => scopeLabels[p] || `#${p}`).join('/');
            const flags = [
              r.disabled ? '⚫ 禁用' : '🟢 启用',
              r.markdownOnly ? '仅渲染' : '',
              r.promptOnly ? '仅提示词' : '',
              scopes
            ].filter(Boolean).join(' · ');
            sum.append(node('span', '', r.scriptName || '未命名正则'), node('small', '', flags));
            const body = node('div', 'insp-section-body');
            body.append(
              node('small', '', '查找正则 (findRegex)'),
              node('pre', 'insp-code-box', r.findRegex || ''),
              node('small', '', '替换模板 (replaceString)'),
              node('pre', 'insp-code-box', r.replaceString || '（空替换 / 剥离）')
            );
            det.append(sum, body);
            regex.append(det);
          }
        }
      }
      renderCompatWorkspace();
      setInspectorSubTab(inspectorSubTab);
      lore();
    }
    function renderStoryIdentity() {
      const isScratch = active?.cardId === '__scratch__';
      const card = cards.find(c => c.id === active?.cardId);
      const character = detail?.summary?.name || card?.name || (active ? '灵感模式' : '准备一段故事');
      const portrait = $('storyCharacterPortrait');
      $('storyCharacterName').textContent = character;
      $('storySessionName').textContent = active?.title || '从左侧选择角色与会话，或挑一张卡片开始。';
      $('storyProgress').textContent = active
        ? `${isScratch ? '灵感会话' : '故事记录'} · ${turns.length} 楼${active.ephemeral ? ' · 临时' : ''}`
        : '故事流 · 等待开始';
      $('storyMasthead').classList.toggle('is-empty', !active);

      const ribbons = ['#d9822b', '#9b6048', '#698d7e', '#687f9b', '#a38750', '#876d83', '#8b8d5d'];
      let hash = 0;
      for (const ch of String(active?.cardId || 'pi-tavern')) hash = (hash * 31 + ch.charCodeAt(0)) | 0;
      shell.style.setProperty('--role-ribbon', ribbons[Math.abs(hash) % ribbons.length]);

      const marker = card?.id || (isScratch ? '__scratch__' : '');
      if (portrait.dataset.cardId !== marker) {
        portrait.replaceChildren();
        portrait.dataset.cardId = marker;
        const fallback = document.createElement('span');
        fallback.textContent = [...character][0] || 'P';
        portrait.append(fallback);
        if (hasCardAvatar(card)) {
          const img = document.createElement('img');
          img.alt = '';
          img.onload = () => { if (portrait.dataset.cardId === marker) portrait.replaceChildren(img); };
          img.src = `/api/cards/avatar${query(card.id)}`;
        }
      }
    }
    function chrome() {
      const isEph = !!active?.ephemeral;
      const isScratch = active?.cardId === '__scratch__';
      renderStoryIdentity();
      $('breadcrumbCard').textContent = isScratch
        ? (isEph ? '⚡ 灵感模式' : '📌 灵感归档')
        : (detail?.summary.name || 'Pi-Tavern');
      $('breadcrumbThread').textContent = active?.title || '工作台';
      $('btnToggleRight').setAttribute('aria-expanded', String(!shell.classList.contains('right-collapsed')));
      $('startupStatus').hidden = !starting || !!active;
      $('emptyWorkspace').hidden = starting || !!active;
      $('greetingSwitcher').hidden = !greetings.length;
      $('greetingLabel').textContent = `开场白 ${greetings.length ? greeting + 1 : 0} / ${greetings.length}`;
      $('btnPrevGreeting').disabled = $('btnNextGreeting').disabled = greetings.length < 2;
      const ephBar = $('ephemeralToolbar');
      if (ephBar) {
        ephBar.hidden = !(isEph || isScratch);
        $('ephemeralBadge').hidden = !isEph;
        $('btnPromoteSession').hidden = !isEph;
        $('btnResetEphemeral').hidden = !isEph;
        const hasPrompt = !!String(active?.scratchPrompt || '').trim();
        $('btnToggleScratchPrompt').textContent = hasPrompt ? '临时设定 · 已应用' : '临时设定';
      }
      if (!(isEph || isScratch) && $('scratchPromptDrawer')) {
        $('scratchPromptDrawer').hidden = true;
        $('btnToggleScratchPrompt')?.setAttribute('aria-expanded', 'false');
      }
      const btnSend = $('btnSend');
      $('composerInput').disabled = starting && !active;
      const checking = awaitingReceipt(active?.id);
      btnSend.disabled = !active || checking;
      btnSend.textContent = checking ? '核对中…' : sending ? '■ 停止' : '↑ 发送';
      uiHost.sync(active?.id, sending);
    }
    function cancelSendForNavigation() {
      clearTimeout(autoTriggerTimer);
      abortCtrl?.abort();
      abortCtrl = null;
      sending = false;
      if (activeStreamRow) {
        messageVirtual.observer?.unobserve(activeStreamRow);
        activeStreamRow.remove();
        activeStreamRow = null;
      }
      if (turns.some(t => t.__pending)) {
        turns = turns.filter(t => !t.__pending);
        resetMessageWindow({ stickToBottom: messageVirtual.stickToBottom });
      }
      chrome();
    }
    function clear() {
      messageAccess.drop();
      generation++;
      cancelSendForNavigation();
      activeGeneration = -1;
      active = detail = artifact = null;
      loadedCardDetail = null;
      indexedTurns = [];
      panelDirty.memory = panelDirty.usage = panelDirty.diff = false;
      worldPanel.reset();
      worldKnowledgePanel.reset();
      strictView.unbind();
      renderComposerContextStatus();
      worldbookEntries = [];
      loreOverrides = {};
      expandedLoreKeys.clear();
      canvasItems = [];
      canvasItemByKey.clear();
      activeCanvasIdx = 0;
      inlineLiveFrames.clear();
      greetings = turns = [];
      prevVars = currVars = {};
      greeting = 0;
      clearStreamErrorNotice();
      clearInlineAlert($('varsErrorBanner'));
      clearInlineAlert($('memoryErrorBanner'));
      compatExportState = null;
      resetMessageWindow();
      $('composerInput').value = '';
      if ($('scratchPromptInput')) $('scratchPromptInput').value = '';
      if ($('scratchPromptDrawer')) $('scratchPromptDrawer').hidden = true;
      mountScriptHost();
      chrome(); canvas(); inspector(); diff(); tree();
    }
    function scrollToFloor(floorNum) {
      const idx = floorNum - 1;
      if (!Number.isInteger(idx) || idx < 0 || idx >= turns.length) {
        showToast(`未找到第 #${floorNum} 楼`);
        return;
      }
      uiHost.jump(idx);
      requestAnimationFrame(() => {
        const row = messageRows.get(idx);
        if (!row) return;
        row.classList.add('is-flash-target');
        setTimeout(() => row.classList.remove('is-flash-target'), 1800);
      });
    }

    async function persistMagicSettings(patch, toastMsg) {
      if (!settings) settings = (await api('settings')).settings || {};
      const payload = {
        ...settings,
        ...patch
      };
      const res = await api('settings', payload);
      settings = res.settings || payload;
      await catchup.refresh();
      renderMemoryPanel();
      if (toastMsg) showToast(toastMsg);
    }

    async function toggleMagicContext() {
      const curOn = settings?.magicContextEnabled !== false;
      await persistMagicSettings(
        { magicContextEnabled: !curOn },
        !curOn ? '已开启酒馆版 Magic Context（章节冰封 + 原文闪回）' : '已暂停 Magic Context（全量发送所有楼层）'
      );
    }

    const CONTEXT_WINDOW_MAX = 10000000;
    function parseContextWindow(raw) {
      const text = String(raw ?? '').trim();
      if (!text) return { ok: true, value: 0 };
      if (!/^\d+$/.test(text)) return { ok: false, value: 0 };
      const value = Number(text);
      if (!Number.isSafeInteger(value) || value > CONTEXT_WINDOW_MAX || (value !== 0 && value < 1024)) {
        return { ok: false, value: 0 };
      }
      return { ok: true, value };
    }

    async function saveMagicContextCfg() {
      const hotWindowTurns = Math.max(6, Number($('memHotTurnsInput')?.value) || 30);
      const rollupChunkTurns = Math.max(4, Number($('memChunkTurnsInput')?.value) || 20);
      const summaryModel = ($('memSummaryModelInput')?.value || '').trim();
      const contextWindow = parseContextWindow($('memContextWindowInput')?.value);
      if (!contextWindow.ok) {
        showToast('上下文窗口需为 0（未知）或 1024–10000000 的整数');
        return;
      }
      const contextRetry = !!$('memContextRetryInput')?.checked;
      const idleRollupEnabled = !!$('memIdleRollupInput')?.checked;
      await persistMagicSettings(
        { idleRollupEnabled, hotWindowTurns, rollupChunkTurns, summaryModel, contextWindow: contextWindow.value, contextRetry },
        `已保存策略：热窗口参考 ${hotWindowTurns} 楼，每满 ${rollupChunkTurns} 楼冰封；空闲后台归档${idleRollupEnabled ? '已开启' : '关闭'}；窗口 ${contextWindow.value === 0 ? '未知' : contextWindow.value + ' tokens'}，超窗重试${contextRetry ? '已授权一次' : '关闭'}`
      );
    }

    async function rollupNow() {
      if (!active || rollupBusy) return;
      rollupBusy = true;
      const btn = $('btnRollupNow');
      if (btn) { btn.disabled = true; btn.textContent = '⏳ 正在提炼新章…'; }
      try {
        const res = await api('sessions/chapters/rollup', { sessionId: active.id });
        if (Array.isArray(res?.chapters)) sessionChapters = res.chapters;
        else if (res?.chapter) sessionChapters.push(res.chapter);
        if (res?.chapter?.id) expandedChapterIds.add(res.chapter.id);
        renderMemoryPanel();
        loadUsage();
        showToast(`📖 已归档第 ${res?.chapter?.chapterIndex || sessionChapters.length} 章：「${res?.chapter?.title || ''}」`);
      } finally {
        rollupBusy = false;
        if (btn) { btn.disabled = false; btn.textContent = '✨ 立即归档新章'; }
      }
    }

    async function runFlashbackPreview() {
      if (!active) return;
      const q = ($('memFlashQuery')?.value || '').trim();
      const box = $('memFlashResults');
      if (!box) return;
      if (!q) {
        box.hidden = true;
        box.replaceChildren();
        return;
      }
      const res = await api('sessions/chapters/flashback', { sessionId: active.id, query: q });
      const hits = res?.hits || [];
      box.hidden = false;
      box.replaceChildren();
      if (!hits.length) {
        box.append(node('div', 'lore-stats-text', `未在旧楼层匹配到「${q}」相关原话`));
        return;
      }
      for (const h of hits) {
        const speaker = h.role === 'user' ? (settings?.userName || '玩家') : (detail?.summary?.name || '角色');
        const head = node('span', 'mem-flash-hit-head');
        head.append(
          node('span', '', `⚡ 第 #${h.floor} 楼 · ${speaker}`),
          node('span', '', `BM25 ${h.score} · 点击跳转`)
        );
        const body = node('span', 'mem-flash-hit-body', h.content);
        const card = actionCardButton('mem-flash-hit', () => scrollToFloor(h.floor), `跳转到第 ${h.floor} 楼（${speaker}）`, [head, body]);
        box.append(card);
      }
    }

    function isEphemeralSession(session) {
      return !!session && (!!session.ephemeral || session.cardId === 'scratch');
    }

    async function loadLongTermMemories() {
      panelDirty.memory = false;
      const session = active;
      if (!session) {
        longTermMemories = [];
        longTermEphemeral = false;
        memoryEditId = null;
        renderLongTermMemories();
        return;
      }
      const seq = ++memoryRefreshSeq;
      if (isEphemeralSession(session)) {
        longTermMemories = [];
        longTermEphemeral = true;
        memoryEditId = null;
        renderLongTermMemories(true);
        return;
      }
      const q = ($('memLongTermQuery')?.value || '').trim();
      const suffix = q ? `&query=${encodeURIComponent(q)}` : '';
      try {
        const res = await api(`memories?sessionId=${encodeURIComponent(session.id)}&includeHidden=1${suffix}`);
        if (seq !== memoryRefreshSeq || active !== session) return;
        longTermEphemeral = !!(res?.ephemeral || isEphemeralSession(session));
        longTermMemories = longTermEphemeral ? [] : (Array.isArray(res?.memories) ? res.memories : []);
        renderLongTermMemories(longTermEphemeral);
        publish('memory.changed');
      } catch {
        if (seq === memoryRefreshSeq && active === session) renderLongTermMemories(longTermEphemeral);
      }
    }

    function memoryActionButton(label, action, busy, title = '') {
      const btn = button('mem-action-btn', label, action, title || label);
      if (busy) {
        btn.disabled = true;
        btn.classList.add('is-busy');
      }
      if (title) btn.title = title;
      return btn;
    }

    function renderLongTermMemories(ephemeralHint = false) {
      const listEl = $('memLongTermList');
      if (!listEl) return;
      listEl.replaceChildren();
      if (!active) {
        listEl.append(node('div', 'empty-hint', '选择会话后加载长期记忆'));
        return;
      }
      if (isEphemeralSession(active) || ephemeralHint || longTermEphemeral) {
        listEl.append(node('div', 'empty-hint', '当前为临时无痕/草稿会话：长期记忆写入与召回账本已隔离，不会落库'));
        return;
      }
      const session = active;
      const visible = longTermMemories.filter(m => m && typeof m === 'object');
      if (!visible.length) {
        listEl.append(node('div', 'empty-hint', '尚无长期记忆。Agent 可调用 memory_store 主动记录。'));
        return;
      }
      if (memoryEditId !== null && !visible.some(m => Number(m.id) === memoryEditId)) memoryEditId = null;
      const turnLabel = turnId => {
        const id = Number(turnId);
        if (!Number.isInteger(id) || id <= 0) return '';
        const idx = turns.findIndex(t => !t.__pending && Number(t.id) === id);
        return idx >= 0 ? `第 #${idx + 1} 楼` : `回合 #${id}`;
      };
      const frag = document.createDocumentFragment();
      for (const m of visible) {
        const memoryId = Number(m.id);
        const revision = memoryRevision(m);
        const locked = isMemoryLocked(m);
        const hidden = isMemoryHidden(m);
        const history = memoryHistory(m);
        const busy = memoryActionBusy.has(`${session.id}:${memoryId}`);
        const item = node('div', `mem-longterm-item${locked ? ' is-locked' : ''}${hidden ? ' is-hidden' : ''}`);
        const meta = node('div', 'mem-longterm-meta');
        meta.append(node('span', '', `#${m.id} · ${m.category || 'story'} · 修订 ${revision}`));
        if (locked) meta.append(node('span', 'mem-badge is-locked', '已锁定'));
        if (hidden) meta.append(node('span', 'mem-badge is-hidden', '本局已隐藏 · 不参与召回'));
        if (m.matchReason) meta.append(node('span', 'mem-badge is-match', `匹配依据：${matchReasonLabel(m.matchReason)}`));
        if (m.needsReview) meta.append(node('span', 'mem-badge is-review', '旧记忆 · 来源待复核'));
        if (m.sourceChapterId) {
          const ch = sessionChapters.find(c => Number(c.id) === Number(m.sourceChapterId));
          if (ch) {
            const chLabel = `归档来源 · 第 ${ch.chapterIndex} 章 #${ch.startFloor}-${ch.endFloor} 楼`;
            meta.append(button('mem-floor-jump', chLabel, () => scrollToFloor(Number(ch.startFloor)), `跳到第 ${ch.startFloor} 楼`));
          } else {
            meta.append(node('span', 'mem-badge', `归档来源 · 章节 ID ${m.sourceChapterId}`));
          }
        }
        const sourceTurnId = Number(m.sourceTurnId);
        if (Number.isInteger(sourceTurnId) && sourceTurnId > 0) {
          const sameSession = !m.sourceSessionId || String(m.sourceSessionId) === String(session.id);
          const turnIdx = sameSession ? turns.findIndex(t => !t.__pending && Number(t.id) === sourceTurnId) : -1;
          if (turnIdx >= 0) {
            const floor = turnIdx + 1;
            meta.append(button('mem-floor-jump', `来源 #${floor} 楼`, () => scrollToFloor(floor), `跳到来源第 ${floor} 楼`));
          } else if (m.sourceSessionId && !sameSession) {
            meta.append(node('span', 'mem-badge', `来源会话 ${String(m.sourceSessionId).slice(0, 14)} · 回合 #${sourceTurnId}`));
          } else {
            meta.append(node('span', 'mem-badge', `来源回合 #${sourceTurnId}`));
          }
        } else if (m.sourceSessionId) {
          meta.append(node('span', 'mem-badge', `来源会话 ${String(m.sourceSessionId).slice(0, 14)}`));
        }
        if (m.importance || m.confidence) meta.append(node('span', '', `重要度 ${m.importance ?? 50} · 置信 ${Math.round((m.confidence ?? 0.8) * 100)}%`));
        if (m.updatedAt) meta.append(node('span', '', new Date(m.updatedAt).toLocaleString()));
        const content = node('div', 'mem-longterm-content', m.content || '');
        item.append(meta, content);
        if (history.length) {
          const det = document.createElement('details');
          det.className = 'mem-history-details';
          const summary = document.createElement('summary');
          summary.textContent = `变化历史（${history.length} 条修订记录）`;
          det.append(summary);
          const histList = node('div', 'mem-history-list');
          for (const h of history) {
            const row = node('div', 'mem-history-row');
            const fromLabel = turnLabel(h.fromTurnId);
            const toLabel = turnLabel(h.toTurnId);
            const range = fromLabel || toLabel
              ? `${fromLabel || '起始未知'} → ${toLabel || '当前未知'}`
              : '适用区间未知';
            const when = h.createdAt ? new Date(h.createdAt).toLocaleString() : '时间未知';
            const head = node('div', 'mem-history-head');
            head.append(node('span', '', range), node('span', '', when));
            row.append(head, node('div', 'mem-history-reason', `变更原因：${h.reason || '未注明'}`), node('div', 'mem-history-content', h.content || '（无历史内容记录）'));
            histList.append(row);
          }
          det.append(histList);
          item.append(det);
        }
        if (!locked && !hidden && memoryEditId === memoryId) {
          const form = node('div', 'mem-edit-form');
          const contentInput = document.createElement('textarea');
          contentInput.className = 'mem-edit-content';
          contentInput.rows = 3;
          contentInput.maxLength = 4096;
          contentInput.value = m.content || '';
          contentInput.placeholder = '更正后的记忆内容';
          contentInput.setAttribute('aria-label', `记忆 #${memoryId} 更正后的内容`);
          const reasonInput = document.createElement('input');
          reasonInput.type = 'text';
          reasonInput.className = 'mem-edit-reason';
          reasonInput.value = '';
          reasonInput.maxLength = 500;
          reasonInput.placeholder = '变化依据（必填，例如：第 24 楼已归还钥匙）';
          reasonInput.setAttribute('aria-label', `记忆 #${memoryId} 变化依据`);
          const formActions = node('div', 'mem-edit-actions');
          formActions.append(
            memoryActionButton('保存更正', () => contentInput.value.trim() === m.content.trim() ? showToast('内容没有变化') : performMemoryAction(session, m, 'replace', { content: contentInput.value, reason: reasonInput.value }), busy, '提交更正并记录变化依据'),
            memoryActionButton('取消', () => { memoryEditId = null; if (active === session) renderLongTermMemories(); }, busy, '收起更正表单')
          );
          form.append(contentInput, reasonInput, formActions);
          item.append(form);
        }
        const actions = node('div', 'mem-longterm-actions');
        if (locked) {
          actions.append(
            memoryActionButton('解锁', () => performMemoryAction(session, m, 'unlock'), busy, '解锁后可再次更正或隐藏'),
            node('span', 'mem-lock-note', '本局防改写；来源失效时随之失效')
          );
        } else if (hidden) {
          actions.append(memoryActionButton('恢复召回', () => performMemoryAction(session, m, 'undo'), busy));
        } else {
          actions.append(
            memoryActionButton(memoryEditId === memoryId ? '收起更正' : '确认更正', () => {
              if (active !== session) return;
              memoryEditId = memoryEditId === memoryId ? null : memoryId;
              renderLongTermMemories();
            }, busy, '编辑内容并填写变化依据'),
            memoryActionButton('锁定', () => performMemoryAction(session, m, 'lock'), busy, '锁定后只允许解锁'),
            memoryActionButton(hidden ? '已隐藏' : '本局隐藏', () => performMemoryAction(session, m, 'hide'), busy || hidden, hidden ? '本局已隐藏，不再参与召回' : '本局不再召回该记忆，不影响其它会话'),
            memoryActionButton('撤销', () => performMemoryAction(session, m, 'undo'), busy || !m.canUndo, m.canUndo ? '撤销上次修订或恢复召回' : '没有可撤销的修订')
          );
        }
        item.append(actions);
        frag.append(item);
      }
      listEl.append(frag);
    }

    async function performMemoryAction(session, memory, action, extra = {}) {
      if (!session || active !== session) return;
      if (isEphemeralSession(session)) {
        showToast('临时无痕/草稿会话不写入记忆账本');
        return;
      }
      const key = `${session.id}:${memory.id}`;
      if (memoryActionBusy.has(key)) return;
      let payload;
      try {
        payload = buildMemoryActionPayload({
          sessionId: session.id, id: memory.id, revision: memoryRevision(memory), action, ...extra
        });
      } catch (err) {
        showToast(err.message);
        return;
      }
      memoryActionBusy.add(key);
      let reload = false;
      try {
        const res = await fetch('/api/memories', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload)
        });
        let body = null;
        try { body = await res.json(); } catch { /* non-JSON error body */ }
        if (!res.ok) {
          const err = new Error(body?.error || `记忆操作失败：HTTP ${res.status}`);
          err.status = res.status;
          throw err;
        }
        if (active !== session) return;
        memoryEditId = null;
        const labels = { replace: '已确认更正', lock: '已锁定', unlock: '已解锁', hide: '已在本局隐藏，本局不再召回', undo: '已撤销上次修订' };
        showToast(`记忆 #${memory.id}：${labels[action] || '已更新'}`);
        reload = true;
      } catch (err) {
        if (active !== session) return;
        if (err.status === 409) {
          memoryEditId = null;
          reload = true;
          showToast('记忆已被其它操作更新（409 冲突），已刷新列表，请重新确认');
        } else {
          showToast(`记忆操作失败：${err.message}`);
        }
      } finally {
        memoryActionBusy.delete(key);
      }
      if (reload && active === session) await loadLongTermMemories();
    }

    async function loadUsage() {
      panelDirty.usage = false;
      const session = active;
      if (!session) {
        usageAttempts = [];
        usageActivity = [];
        usageEphemeral = false;
        usageError = '';
        usageMeta = null;
        renderUsage();
        return;
      }
      const seq = ++usageRefreshSeq;
      if (isEphemeralSession(session) || session.cardId === '__scratch__') {
        usageAttempts = [];
        usageActivity = [];
        usageEphemeral = true;
        usageError = '';
        usageMeta = null;
        renderUsage();
        return;
      }
      try {
        const res = await api(`usage?sessionId=${encodeURIComponent(session.id)}`);
        if (isStaleUsageResponse(seq, usageRefreshSeq, active?.id, session.id) || active !== session) return;
        usageEphemeral = !!res?.ephemeral;
        usageAttempts = usageEphemeral ? [] : (Array.isArray(res?.attempts) ? res.attempts.map((a, i) => normalizeAttempt(a, i)) : []);
        usageActivity = usageEphemeral ? [] : normalizeActivityList(res?.activity);
        usageError = '';
        usageMeta = { window: res?.window, estimate: res?.estimate, reserve: res?.reserve };
        const groups = mergeUsageAndActivity(usageAttempts, usageActivity);
        if (groups.length) {
          const firstRun = groups[0].runId;
          if (!seenUsageRuns.has(firstRun)) {
            seenUsageRuns.add(firstRun);
            expandedUsageRuns.add(firstRun);
          }
        }
        renderUsage();
      } catch (err) {
        if (isStaleUsageResponse(seq, usageRefreshSeq, active?.id, session.id) || active !== session) return;
        usageAttempts = [];
        usageActivity = [];
        usageEphemeral = false;
        usageError = err.message || '读取失败';
        usageMeta = null;
        renderUsage();
      }
    }

    function renderUsage() {
      const budgetEl = $('memUsageBudget');
      const listEl = $('memUsageList');
      if (!budgetEl || !listEl) return;
      $('btnActivityReport').disabled = !active || isEphemeralSession(active) || active.cardId === '__scratch__' || usageEphemeral || !!usageError || !(usageAttempts.length || usageActivity.length);
      listEl.replaceChildren();
      budgetEl.classList.remove('is-unknown', 'is-over', 'is-ok', 'is-tight');
      if (!active) {
        budgetEl.textContent = '选择会话后加载请求账本与剩余预算估算';
        listEl.append(node('div', 'empty-hint', '选择会话后查看最近请求'));
        return;
      }
      if (isEphemeralSession(active) || active.cardId === '__scratch__' || usageEphemeral) {
        budgetEl.textContent = '当前为临时无痕/草稿会话：不记录请求账本';
        listEl.append(node('div', 'empty-hint', '当前为临时无痕/草稿会话：用量与召回账本已隔离，不会落库'));
        return;
      }
      if (usageError) {
        budgetEl.textContent = '剩余预算估算：暂不可用';
        listEl.append(node('div', 'empty-hint', `请求账本读取失败：${usageError}`));
        return;
      }
      const newest = usageAttempts[0] || {};
      const budgetSource = {
        window: usageMeta?.window ?? newest.window,
        estimate: usageMeta?.estimate ?? newest.estimate,
        reserve: usageMeta?.reserve ?? newest.reserve
      };
      const budget = budgetSummary(budgetSource);
      budgetEl.dataset.tone = budget.tone;
      budgetEl.classList.add(`is-${budget.tone}`);
      budgetEl.textContent = `最近请求：${budget.text}（预估用量非账单；分词与图片可能带来误差）`;
      const groups = mergeUsageAndActivity(usageAttempts, usageActivity);
      if (!groups.length) {
        listEl.append(node('div', 'empty-hint', '尚无请求账本记录。发起一次生成后，这里按运行分组显示主请求、工具续轮、重试与归档用量与本地工具活动。'));
        return;
      }
      const frag = document.createDocumentFragment();
      for (const group of groups) {
        const act = group.activity;
        const sum = summarizeAttempts(group.attempts);
        const firstAt = act?.startedAt || group.attempts[0]?.createdAt || null;
        const det = document.createElement('details');
        det.className = 'mem-usage-group';
        det.open = expandedUsageRuns.has(group.runId);
        det.addEventListener('toggle', () => {
          if (det.open) expandedUsageRuns.add(group.runId);
          else expandedUsageRuns.delete(group.runId);
        });
        const summary = document.createElement('summary');
        summary.className = 'mem-usage-summary';
        summary.title = group.runId ? `运行 ${group.runId}` : '未知运行';
        const statusParts = [];
        for (const [key, label] of [['success', '成功'], ['error', '失败'], ['cancelled', '已取消'], ['pending', '进行中']]) {
          if (sum.statuses[key]) statusParts.push(`${label} ${sum.statuses[key]}`);
        }
        if (sum.statuses.other) statusParts.push(`其它 ${sum.statuses.other}`);
        const stamp = firstAt ? new Date(firstAt).toLocaleString() : '时间未知';
        if (group.attempts.length) {
          summary.append(
            node('span', 'mem-usage-run', stamp),
            node('span', 'mem-usage-count', `${sum.count} 次尝试`),
            node('span', `mem-usage-state${sum.statuses.error ? ' is-error' : ''}`, statusParts.join(' · ') || '状态未知'),
            node('span', 'mem-usage-totals', `输入 ${formatCount(sum.input)} · 输出 ${formatCount(sum.output)} · 费用 ${formatCost(sum.costUsd, sum.priceVersions)}`),
            node('span', 'mem-usage-recall-count', `召回 ${sum.recallCount}`)
          );
        } else {
          summary.append(
            node('span', 'mem-usage-run', stamp),
            node('span', 'mem-usage-count', '未关联用量'),
            node('span', 'mem-usage-state', '无请求账本'),
            node('span', 'mem-usage-totals', '用量未记录（不推算费用）')
          );
        }
        if (act) {
          summary.append(
            node('span', `mem-activity-story is-${act.story || 'unknown'}`, `剧情：${activityStoryLabel(act.story)}`),
            node('span', 'mem-activity-duration', `耗时 ${formatActivityDuration(act.startedAt, act.endedAt)}`)
          );
        }
        det.append(summary);
        for (const attempt of group.attempts) {
          const row = node('div', `mem-usage-attempt is-${attempt.status || 'unknown'}`);
          const head = node('div', 'mem-usage-attempt-head');
          head.append(
            node('span', 'mem-usage-title', `#${attempt.attempt} · ${purposeLabel(attempt.purpose)} · ${protocolLabel(attempt.protocol)}`),
            node('span', `mem-usage-badge is-${attempt.status || 'unknown'}`, statusLabel(attempt.status))
          );
          if (attempt.createdAt) head.append(node('span', 'mem-usage-time', new Date(attempt.createdAt).toLocaleString()));
          row.append(head);
          const metrics = node('div', 'mem-usage-metrics');
          const metric = (label, value) => {
            const unknown = value === null || value === undefined;
            metrics.append(node('span', `mem-usage-metric${unknown ? ' is-unknown' : ''}`, `${label} ${formatCount(value)}`));
          };
          metric('输入', attempt.input);
          metric('读缓存', attempt.read);
          metric('写缓存', attempt.write);
          metric('输出', attempt.output);
          const unknownCost = attempt.costUsd === null || attempt.costUsd === undefined;
          metrics.append(node('span', `mem-usage-metric${unknownCost ? ' is-unknown' : ''}`, `费用 ${formatCost(attempt.costUsd, attempt.priceVersion)}`));
          row.append(metrics);
          if (attempt.window !== null || attempt.estimate !== null || attempt.reserve !== null) {
            const attemptBudget = budgetSummary(attempt);
            row.append(node('div', `mem-usage-budget is-${attemptBudget.tone}`, `预算：${attemptBudget.text}`));
          }
          const recallLine = node('div', 'mem-usage-recalls');
          if (!attempt.recalls.length) {
            recallLine.append(node('span', 'is-empty', '召回：无'));
          } else {
            recallLine.append(node('span', 'mem-usage-recalls-label', `召回 ${attempt.recalls.length} 条：`));
            for (const recall of attempt.recalls) {
              recallLine.append(node('span', 'mem-usage-recall', `#${recall.id === null ? '未知ID' : recall.id} · ${recallReasonLabel(recall.reason)}`));
            }
          }
          row.append(recallLine);
          det.append(row);
        }
        if (act) det.append(buildActivityBlock(act));
        frag.append(det);
      }
      listEl.append(frag);
    }

    function buildActivityBlock(act) {
      const box = node('div', 'mem-activity');
      const head = node('div', 'mem-activity-head');
      head.append(
        node('span', `mem-activity-story is-${act.story || 'unknown'}`, `剧情：${activityStoryLabel(act.story)}`),
        node('span', 'mem-activity-candidate', act.candidateId ? `候选 ${formatActivityCandidate(act.candidateId)}` : '未绑定候选'),
        node('span', 'mem-activity-turn', formatActivityTurn(act.turnId, turns)),
        node('span', 'mem-activity-duration', `耗时 ${formatActivityDuration(act.startedAt, act.endedAt)}`)
      );
      if (act.startedAt) head.append(node('span', 'mem-activity-time', new Date(act.startedAt).toLocaleString()));
      box.append(head);
      if (act.varEventId) {
        const session = active;
        const change = node('details', 'mem-activity-change');
        const content = node('pre', 'vars-ledger-patch');
        change.append(node('summary', '', '查看本次提交的变量变化'), content);
        change.addEventListener('toggle', async () => {
          if (!change.open || active !== session || !change.isConnected) return;
          content.textContent = '正在读取变量账本…';
          try {
            const result = await api(`sessions/vars/events?sessionId=${encodeURIComponent(session.id)}&runId=${encodeURIComponent(act.runId)}`);
            if (active !== session || !change.isConnected) return;
            const event = result.events?.find(e => e.id === act.varEventId && e.turnId === act.turnId);
            content.textContent = event ? event.changes.map(c =>
              `${c.path || '变量根值'}：${c.before ?? '未设置'} → ${c.after ?? '已删除'}`).join('\n') || '变量值未变化' : '找不到对应的变量记录';
          } catch { content.textContent = '读取失败，请收起后重试'; }
        });
        box.append(change);
      }
      if (act.externalPending || act.externalReturned || act.externalUnknown) {
        const counts = [`已返回 ${act.externalReturned || 0}`, `等待回执 ${act.externalPending || 0}`, `结果未知 ${act.externalUnknown || 0}`];
        box.append(node('div', 'mem-activity-truncated', `外部操作：${counts.join(' · ')}。剧情回滚不会撤销外部操作，结果未知时不会自动重试。`));
      }
      if (act.truncated) box.append(node('div', 'mem-activity-truncated', '工具记录已截断：每次运行最多显示前 100 条'));
      const tools = node('div', 'mem-activity-tools');
      if (!act.tools.length) {
        tools.append(node('span', 'mem-activity-empty', '本运行未记录本地工具动作'));
      } else {
        for (const tool of act.tools) {
          const statusKey = tool.status || 'unknown';
          const row = node('div', `mem-activity-tool is-${statusKey}`);
          row.append(
            node('span', 'mem-activity-tool-seq', `#${tool.seq || '?'}`),
            node('span', 'mem-activity-tool-kind', activityKindLabel(tool.kind)),
            node('span', 'mem-activity-tool-perm', activityPermissionLabel(tool.permission)),
            node('span', `mem-activity-tool-status is-${statusKey}`, activityToolStatusLabel(tool.status)),
            node('span', 'mem-activity-tool-duration', formatActivityDuration(tool.startedAt, tool.endedAt))
          );
          tools.append(row);
        }
      }
      box.append(tools);
      return box;
    }

    async function loadVarsLedger() {
      panelDirty.diff = false;
      const session = active;
      if (!session) { varsLedger = []; renderVarsLedger(); return; }
      const seq = ++ledgerRefreshSeq;
      try {
        const res = await api(`sessions/vars/events?sessionId=${encodeURIComponent(session.id)}&limit=30`);
        if (seq !== ledgerRefreshSeq || active !== session) return;
        varsLedger = Array.isArray(res?.events) ? res.events : [];
        renderVarsLedger();
      } catch {
        if (seq === ledgerRefreshSeq && active === session) renderVarsLedger();
      }
    }

    function renderVarsLedger() {
      const box = $('varsLedgerView');
      if (!box) return;
      box.replaceChildren();
      if (!active || !varsLedger.length) { box.textContent = '暂无账本记录'; return; }
      const sourceLabels = { agent_tool: 'Agent 工具', mvu: 'MVU 结算', agent_tool_mvu: 'Agent + MVU', manual: '手动编辑', bridge: '桥接脚本', command: '聊天指令', swipe_switch: 'Swipe 切换', swipe_replace: 'Swipe 改写', ledger_rollback: '账本回滚', runtime: '运行时' };
      const frag = document.createDocumentFragment();
      for (const ev of varsLedger) {
        const item = node('div', 'vars-ledger-item');
        const head = node('div', 'vars-ledger-head');
        const when = ev.createdAt ? new Date(ev.createdAt).toLocaleString() : '';
        head.append(node('span', '', `#${ev.id} · ${sourceLabels[ev.source] || ev.source || 'unknown'}${ev.turnId ? ` · 楼 ${ev.turnId}` : ''}`), node('span', '', when));
        if (ev.reason) item.append(node('div', 'vars-ledger-reason', ev.reason));
        let patchText = ev.patchJson || '';
        try { patchText = JSON.stringify(JSON.parse(patchText), null, 2); } catch {}
        const rollback = button('vars-ledger-rollback', '撤销此步（回到变更前）', async () => {
          if (!active) return;
          const session = active;
          try {
            const res = await api('sessions/vars/rollback', { sessionId: session.id, eventId: ev.id, useAfter: false });
            if (active !== session) return;
            if (res?.varsJson) {
              active.varsJson = res.varsJson;
              prevVars = currVars;
              try { currVars = objectJSON(res.varsJson); } catch {}
              diff();
            }
            loadVarsLedger();
            showToast(`已撤销变量账本 #${ev.id}，并记录回滚审计`);
          } catch (err) { showToast(`回滚失败：${err.message}`); }
        });
        item.append(head, node('pre', 'vars-ledger-patch', patchText || '{}'), rollback);
        frag.append(item);
      }
      box.append(frag);
    }

    function renderMemoryPanel() {
      const listEl = $('memoryChapterList');
      if (!listEl) return;
      const isOn = settings?.magicContextEnabled !== false;
      const hotWin = settings?.hotWindowTurns || 30;
      const chunkWin = settings?.rollupChunkTurns || 20;

      const toggleBtn = $('btnMagicToggle');
      if (toggleBtn) {
        toggleBtn.classList.toggle('is-on', isOn);
        toggleBtn.classList.toggle('is-off', !isOn);
        toggleBtn.setAttribute('aria-pressed', String(isOn));
        const dot = toggleBtn.querySelector('.dot');
        if (dot) dot.className = `dot ${isOn ? 'dot-const' : 'dot-off'}`;
      }
      if ($('magicToggleLabel')) $('magicToggleLabel').textContent = isOn ? 'Magic Context 已开启' : 'Magic Context 已暂停';
      const contextWindow = Number.isInteger(settings?.contextWindow) && (settings.contextWindow === 0 || settings.contextWindow >= 1024) && settings.contextWindow <= CONTEXT_WINDOW_MAX
        ? settings.contextWindow
        : 0;
      if ($('memHotTurnsInput') && document.activeElement !== $('memHotTurnsInput')) $('memHotTurnsInput').value = hotWin;
      if ($('memChunkTurnsInput') && document.activeElement !== $('memChunkTurnsInput')) $('memChunkTurnsInput').value = chunkWin;
      if ($('memContextWindowInput') && document.activeElement !== $('memContextWindowInput')) $('memContextWindowInput').value = contextWindow;
      if ($('memContextRetryInput')) $('memContextRetryInput').checked = settings?.contextRetry === true;
      if ($('memIdleRollupInput')) $('memIdleRollupInput').checked = settings?.idleRollupEnabled === true;
      if ($('memSummaryModelInput') && document.activeElement !== $('memSummaryModelInput')) $('memSummaryModelInput').value = settings?.summaryModel || '';
      const sumNotice = $('memSummaryRouteNotice');
      if (sumNotice) {
        const sel = routesState?.activeSelection || {};
        sumNotice.replaceChildren();
        if (sel.summaryStatus === 'unresolved') {
          sumNotice.hidden = false;
          sumNotice.className = 'mem-cfg-wide mem-summary-route-notice is-warn';
          const copy = node('span', '', `摘要线路未解析（原目标：${sel.summaryUnresolvedRaw || '未知'}），已阻断自动/手动摘要以防误发主线路。`);
          const fixBtn = button('btn-mini', '前往设置处理', () => openSettings());
          sumNotice.append(copy, fixBtn);
        } else if (sel.summaryStatus === 'explicit' && sel.summaryRouteId) {
          const sr = (routesState?.routes || []).find(r => r.routeId === sel.summaryRouteId);
          sumNotice.hidden = false;
          sumNotice.className = 'mem-cfg-wide mem-summary-route-notice';
          sumNotice.textContent = `当前摘要线路：${sr ? sr.displayName : sel.summaryRouteId} · ${sel.summaryModelId || ''}`;
        } else {
          sumNotice.hidden = true;
        }
      }
      renderComposerContextStatus();

      const countBadge = $('tabMemoryCount');
      if (countBadge) {
        countBadge.hidden = !sessionChapters.length;
        countBadge.textContent = String(sessionChapters.length);
      }

      const total = turns.length;
      let maxPinnedFloor = 0;
      let pinnedCount = 0;
      for (const ch of sessionChapters) {
        if (ch.pinned) {
          pinnedCount++;
          if (ch.endFloor > maxPinnedFloor) maxPinnedFloor = ch.endFloor;
        }
      }
      let coldCut = isOn ? Math.min(total, maxPinnedFloor) : 0;
      if (isOn && coldCut >= total && total > 0) coldCut = Math.max(0, total - 2);
      const liveHot = Math.max(0, total - coldCut);

      if ($('memStatsLine')) {
        $('memStatsLine').textContent = !active
          ? '尚未加载会话'
          : isOn
            ? `总 ${total} 楼 · 已冰封 ${pinnedCount}/${sessionChapters.length} 章（覆盖前 ${coldCut} 楼） · 热窗口直发 ${liveHot} 楼`
            : `总 ${total} 楼 · 当前已暂停章节折叠，全量直发全部楼层`;
      }

      listEl.replaceChildren();
      if (!active) {
        listEl.append(node('div', 'empty-hint', '选择会话后在此管理长程章节记忆'));
        return;
      }
      if (!sessionChapters.length) {
        listEl.append(node('div', 'empty-hint', `当前尚无冰封章节（约超过 ${hotWin + chunkWin} 楼会按步长自动归档；热窗口只是归档触发参考，不是上下文预算硬上限，单条超长仍可能超窗；也可随时点击上方「✨ 立即归档新章」手动提炼前段剧情）`));
        return;
      }

      const frag = document.createDocumentFragment();
      for (const ch of sessionChapters) {
        const isOpen = expandedChapterIds.has(ch.id);
        const cardEl = node('article', `mem-chapter-card${ch.pinned ? '' : ' is-muted'}`);
        const bodyId = `mem-chap-body-${ch.id}`;
        const head = node('div', 'mem-chapter-head');
        const toggleBtn = disclosureButton('mem-chap-toggle', isOpen, isOpen ? bodyId : '', () => {
          if (expandedChapterIds.has(ch.id)) expandedChapterIds.delete(ch.id);
          else expandedChapterIds.add(ch.id);
          renderMemoryPanel();
          restoreFocusByKey(listEl, 'data-chap-toggle', ch.id);
        }, [
          node('span', 'mem-chap-idx', `第 ${ch.chapterIndex} 章`),
          node('span', 'mem-chap-title', ch.title || `第 ${ch.chapterIndex} 章`)
        ]);
        toggleBtn.dataset.chapToggle = String(ch.id);
        head.append(
          toggleBtn,
          button('mem-floor-jump', `#${ch.startFloor}~#${ch.endFloor}楼`, () => scrollToFloor(ch.startFloor), `定位到第 ${ch.startFloor} 楼`),
          button(`lore-status-btn ${ch.pinned ? 'mode-const' : 'mode-off'}`, ch.pinned ? '注入中' : '已停用', async () => {
            const res = await api('sessions/chapters/update', {
              sessionId: active.id,
              chapterId: ch.id,
              title: ch.title,
              summary: ch.summary,
              stateNote: ch.stateNote || '',
              hooks: ch.hooks || '',
              pinned: !ch.pinned
            });
            if (Array.isArray(res?.chapters)) sessionChapters = res.chapters;
            renderMemoryPanel();
            showToast(!ch.pinned ? `已启用第 ${ch.chapterIndex} 章注入前缀` : `已暂停第 ${ch.chapterIndex} 章注入`);
          })
        );
        cardEl.append(head);

        if (!isOpen) {
          cardEl.append(node('div', 'mem-chap-preview', ch.summary || '（无摘要）'));
        } else {
          const body = node('div', 'mem-chap-body');
          body.id = bodyId;
          const inpTitle = node('input', 'lore-edit-input');
          inpTitle.type = 'text';
          inpTitle.value = ch.title || '';
          const fTitle = labeledField('章节标题', inpTitle, { idPrefix: 'chap-title' });

          const areaSum = node('textarea', 'lore-edit-textarea');
          areaSum.rows = 4;
          areaSum.value = ch.summary || '';
          const fSum = labeledField('核心剧情脉络', areaSum, { idPrefix: 'chap-sum' });

          const inpState = node('input', 'lore-edit-input');
          inpState.type = 'text';
          inpState.placeholder = '时空位置 / 关系进展 / 关键状态定格';
          inpState.value = ch.stateNote || '';
          const fState = labeledField('状态与关系定格', inpState, { idPrefix: 'chap-state' });

          const inpHooks = node('input', 'lore-edit-input');
          inpHooks.type = 'text';
          inpHooks.placeholder = '关键承诺 / 秘密 / 待回收伏笔';
          inpHooks.value = ch.hooks || '';
          const fHooks = labeledField('关键约定与伏笔', inpHooks, { idPrefix: 'chap-hooks' });

          const foot = node('div', 'lore-body-footer');
          const delBtn = button('lore-revert-btn', '删除此章', async () => {
            const res = await api('sessions/chapters/delete', { sessionId: active.id, chapterId: ch.id });
            expandedChapterIds.delete(ch.id);
            sessionChapters = Array.isArray(res?.chapters) ? res.chapters : sessionChapters.filter(x => x.id !== ch.id);
            renderMemoryPanel();
            showToast(`已删除第 ${ch.chapterIndex} 章（原楼层自动回归热窗口）`);
          });
          const saveBtn = button('lore-save-btn is-dirty', '保存章节修订', async () => {
            const res = await api('sessions/chapters/update', {
              sessionId: active.id,
              chapterId: ch.id,
              title: inpTitle.value.trim(),
              summary: areaSum.value.trim(),
              stateNote: inpState.value.trim(),
              hooks: inpHooks.value.trim(),
              pinned: ch.pinned
            });
            if (Array.isArray(res?.chapters)) sessionChapters = res.chapters;
            renderMemoryPanel();
            showToast(`已保存第 ${ch.chapterIndex} 章修订`);
          });
          foot.append(delBtn, saveBtn);
          body.append(fTitle, fSum, fState, fHooks, foot);
          cardEl.append(body);
        }
        frag.append(cardEl);
      }
      listEl.append(frag);
    }

    async function select(id, loaded, index, token = ++generation, opts = {}) {
      if (token !== generation) return;
      worldPanel.reset();
      worldKnowledgePanel.reset();
      if (id !== active?.id) {
        strictView.unbind();
        renderComposerContextStatus();
      }
      if (!opts.keepScriptHost || id !== active?.id) messageAccess.drop();
      cancelSendForNavigation();
      const knownCardId = loaded?.session?.cardId || sessions.find(s => s.id === id)?.cardId || (active?.id === id ? active.cardId : '');
      const canReuseCard = !!(knownCardId && loadedCardDetail?.cardId === knownCardId && detail === loadedCardDetail.result?.card);
      let data;
      let result;
      if (loaded) {
        data = loaded;
        result = canReuseCard ? loadedCardDetail.result : await api(`cards/detail${query(data.session.cardId)}`);
        if (token !== generation) return;
      } else if (knownCardId && !canReuseCard) {
        [data, result] = await Promise.all([
          api(`sessions/detail${query(id)}`),
          api(`cards/detail${query(knownCardId)}`)
        ]);
        if (token !== generation) return;
        if (data.session.cardId !== knownCardId) {
          result = (loadedCardDetail?.cardId === data.session.cardId && detail === loadedCardDetail.result?.card)
            ? loadedCardDetail.result
            : await api(`cards/detail${query(data.session.cardId)}`);
          if (token !== generation) return;
        }
      } else {
        data = await api(`sessions/detail${query(id)}`);
        if (token !== generation) return;
        const matchesLoaded = loadedCardDetail?.cardId === data.session.cardId && detail === loadedCardDetail.result?.card;
        result = matchesLoaded ? loadedCardDetail.result : await api(`cards/detail${query(data.session.cardId)}`);
        if (token !== generation) return;
      }
      loadedCardDetail = { cardId: data.session.cardId, result };
      cancelSendForNavigation();
      active = data.session;
      strictView.bindSession(active.id);
      renderComposerContextStatus();
      upsert(active);
      const nextSource = result.scriptSourceVersion || '';
      const sourceChanged = nextSource !== scriptSourceVersion;
      if (sourceChanged) messageAccess.drop();
      scriptSourceVersion = nextSource;
      detail = result.card;
      worldbookEntries = result.worldbookEntries || [];
      externalEntries = Array.isArray(data.externalEntries) ? data.externalEntries : [];
      if (data.effectivePersona) {
        effectivePersona = data.effectivePersona;
      } else {
        const boundP = personas.find(p => p.id === active.personaId) || personas.find(p => p.isDefault);
        effectivePersona = boundP
          ? { name: boundP.name, description: boundP.description, avatar: boundP.avatar, persona: boundP.description }
          : { name: settings?.userName || 'Player', description: settings?.userPersona || '', avatar: '', persona: settings?.userPersona || '' };
      }
      turns = data.turns || [];
      if (Array.isArray(data.chapters)) {
        sessionChapters = data.chapters;
      } else {
        const chRes = await api(`sessions/chapters${query(id)}`).catch(() => ({ chapters: [] }));
        if (token !== generation) return;
        sessionChapters = chRes.chapters || [];
      }
      activeGeneration = token;
      expandedChapterIds.clear();
      if ($('memFlashResults')) { $('memFlashResults').hidden = true; $('memFlashResults').replaceChildren(); }
      if ($('memFlashQuery')) $('memFlashQuery').value = '';
      greetings = result.greetings || [detail.firstMessage, ...(detail.altGreetings || [])].filter(Boolean);
      let turnGreeting = null;
      if (turns[0]?.role === 'assistant' && turns[0].stateJson) {
        const st = turnStateCache.get(turns[0]);
        if (st && Number.isFinite(Number(st.swipeIndex)) && Number(st.swipeIndex) >= 0) turnGreeting = Number(st.swipeIndex);
      }
      const foundGreeting = greetings.indexOf(turns.find(t => t.role === 'assistant')?.content);
      greeting = index ?? turnGreeting ?? greetingIndices.get(id) ?? active.greetingIndex ?? foundGreeting;
      if (!Number.isFinite(greeting) || greeting < 0) greeting = 0;
      greeting = Math.max(0, Math.min(greeting, Math.max(0, greetings.length - 1)));
      greetingIndices.set(id, greeting);
      rules = compile(mergedDisplayRegexScripts());
      try { currVars = objectJSON(active.varsJson); } catch { currVars = {}; }
      try { loreOverrides = objectJSON(active.loreOverridesJson); } catch { loreOverrides = {}; }
      expandedLoreKeys.clear();
      clearStreamErrorNotice();
      clearInlineAlert($('varsErrorBanner'));
      clearInlineAlert($('memoryErrorBanner'));
      compatExportState = null;
      prevVars = {};
      artifact = null;
      canvasItems = [];
      canvasItemByKey.clear();
      activeCanvasIdx = 0;
      inlineLiveFrames.clear();
      $('composerInput').value = '';
      if ($('scratchPromptInput')) $('scratchPromptInput').value = active.scratchPrompt || '';
      if ($('scratchPromptDrawer')) {
        $('scratchPromptDrawer').hidden = true;
        $('btnToggleScratchPrompt')?.setAttribute('aria-expanded', 'false');
      }
      resetMessageWindow({ stickToBottom: true });
      catchup.refresh();
      messageAccess.render();
      if (messageAccess.enabled()) await messageAccess.bind();
      else if (!(opts.keepScriptHost && !sourceChanged && scriptHostSession === id && $('scriptHostFrame')?.isConnected)) mountScriptHost();
      if (token !== generation) return;
      renderTopbarPersona();
      renderPersonaChips();
      renderExternalWorldbooks();
      chrome(); inspector(); renderMemoryPanel(); diff(); tree();
      memoryEditId = null;
      longTermMemories = [];
      longTermEphemeral = false;
      usageAttempts = [];
      usageActivity = [];
      usageEphemeral = false;
      usageError = '';
      usageMeta = null;
      expandedUsageRuns.clear();
      seenUsageRuns.clear();
      renderLongTermMemories();
      renderUsage();
      syncWorld();
      publish('session.changed');
      if (mobileSidebarQuery.matches && !uiHost.isClassic()) syncSidebarForViewport();
      if (artifact) canvas(true);
      else {
        canvas();
        shell.classList.add('right-collapsed');
        $('btnToggleRight')?.setAttribute('aria-expanded', 'false');
      }
      markPanelsDirty();
      refreshVisibleDirtyPanels();
      bottom();
      $('cacheStatusBadge').textContent = active.ephemeral ? '临时无痕 · 已就绪' : '已就绪';
      // Navigation stops the old reader, not the send's unresolved receipt.
      const pending = pendingReceipts.get(id);
      if (awaitingReceipt(id)) run(async () => {
        const current = () => generation === token && active?.id === id && pendingReceipts.get(id) === pending;
        if (!current()) return;
        reportStatus('正在核对上次发送…');
        const row = await readInterruptedRun(id, pending.runId, current);
        if (!current() || !row) return;
        await refreshReceiptHistory(id, current);
        if (!current()) return;
        pendingReceipts.delete(id);
        reportStatus(receiptStatus(row));
        chrome();
        markPanelsDirty({ memory: false, usage: true, diff: false });
        refreshVisibleDirtyPanels();
      });
    }
    async function create(cardId, index = 0, ephemeral = false) {
      const token = ++generation;
      cancelSendForNavigation();
      const name = cards.find(c => c.id === cardId)?.name || detail?.summary.name || cardId;
      const title = ephemeral ? `${name} · 无痕试玩 ${index + 1}` : `${name} · 开场白 ${index + 1}`;
      const data = await api('sessions', { cardId, title, greetingIndex: index, ephemeral });
      if (!data.session?.ephemeral) {
        upsert(data.session);
        collapsed.delete(cardId);
      }
      greetingIndices.set(data.session.id, index);
      tree();
      if (token === generation) {
        closeModal({ enteringStory: true });
        await select(data.session.id, data, index, token);
        if (ephemeral) showToast(`已进入「${name}」无痕试玩模式（不留存档，满意可点顶栏保存转正）`);
      }
    }
    async function createScratch() {
      const token = ++generation;
      cancelSendForNavigation();
      const data = await api('sessions', { cardId: '__scratch__', title: '灵感随手聊', ephemeral: true });
      closeModal({ enteringStory: true });
      if (token === generation) {
        await select(data.session.id, data, 0, token);
        $('composerInput')?.focus();
      }
    }
    async function promoteActiveSession() {
      if (!active?.ephemeral) return;
      const oldId = active.id, token = generation;
      const data = await api('sessions/promote', { sessionId: oldId });
      if (!data?.session) return;
      upsert(data.session);
      collapsed.delete(data.session.cardId);
      if (token !== generation || active?.id !== oldId) return;
      await select(data.session.id, data, greeting);
      showToast(`已转正保存为正式会话：「${data.session.title}」`);
    }
    async function resetActiveEphemeral() {
      if (!active?.ephemeral) return;
      const oldId = active.id, token = generation;
      const data = await api('sessions/reset', { sessionId: oldId, greetingIndex: greeting });
      if (!data?.session) return;
      strictView.resetSession(oldId);
      strictView.resetSession(data.session.id);
      if (token !== generation || active?.id !== oldId) return;
      await select(data.session.id, data, greeting);
      showToast('已清空当前临时对话');
    }
    function toggleScratchDrawer(force) {
      const drawer = $('scratchPromptDrawer');
      if (!drawer || !active) return;
      const nextOpen = typeof force === 'boolean' ? force : drawer.hidden;
      if (nextOpen && mobileSidebarQuery?.matches) {
        closeAllMobileOverlays({ except: 'scratch' });
      }
      drawer.hidden = !nextOpen;
      $('btnToggleScratchPrompt')?.setAttribute('aria-expanded', String(nextOpen));
      if (nextOpen) {
        const inp = $('scratchPromptInput');
        if (inp && !inp.value.trim()) inp.value = active.scratchPrompt || '';
        inp?.focus();
      }
      syncMobileScrim();
    }
    async function saveScratchPrompt(silent = false) {
      if (!active) return;
      const val = ($('scratchPromptInput')?.value || '').trim();
      if (val === String(active.scratchPrompt || '').trim()) {
        if (!silent) toggleScratchDrawer(false);
        return;
      }
      const session = active;
      const res = await api('sessions/scratch-prompt', { sessionId: session.id, scratchPrompt: val });
      if (active !== session) return;
      if (res?.session) {
        active.scratchPrompt = res.session.scratchPrompt || '';
        upsert(active);
        chrome();
      }
      if (!silent) {
        toggleScratchDrawer(false);
        showToast(val ? '本局临时设定已生效' : '已清除本局临时设定');
      }
    }
    async function switchGreeting(delta) {
      if (!active || greetings.length < 2) return;
      const i = (greeting + delta + greetings.length) % greetings.length;
      if (active.ephemeral) {
        greetingIndices.set(active.id, i);
        const data = await api('sessions/reset', { sessionId: active.id, greetingIndex: i });
        return select(data.session.id, data, i);
      }
      const s = recent().find(s => !s.ephemeral && s.cardId === active.cardId && (greetingIndices.get(s.id) ?? s.greetingIndex) === i);
      return s ? select(s.id, null, i) : create(active.cardId, i);
    }
    function setRoutesActionStatus(text, isError = false) {
      const el = $('routesActionStatus');
      if (!el) return;
      if (!text) {
        el.hidden = true;
        el.textContent = '';
        el.classList.remove('is-error');
        return;
      }
      el.hidden = false;
      el.textContent = text;
      el.classList.toggle('is-error', Boolean(isError));
    }

    function activeRouteObj() {
      const rid = routesState?.activeSelection?.routeId || '';
      if (!rid) return null;
      return (routesState?.routes || []).find(r => r.routeId === rid) || null;
    }

    function renderComposerRouteControls() {
      const routeSel = $('routeSelect');
      const modelSel = $('modelSelect');
      const routes = Array.isArray(routesState?.routes) ? routesState.routes : [];
      const activeSel = routesState?.activeSelection || {};

      if (!routes.length) {
        if (routeSel) {
          routeSel.hidden = true;
          routeSel.replaceChildren();
        }
        renderComposerRouteMeta();
        return;
      }

      if (routeSel) {
        routeSel.hidden = false;
        const opts = [];
        if (!activeSel.routeId) {
          const blank = node('option', '', '未选择线路');
          blank.value = '';
          opts.push(blank);
        }
        for (const rt of routes) {
          const cred = credentialStatusInfo(rt, effectiveRuntimeMode);
          const protoOk = effectiveRuntimeMode === 'pi_rpc' || isDirectSupportedProtocol(rt.api);
          const suffix = !protoOk ? ' · 需 Pi' : (!cred.ready ? ` · ${cred.text}` : '');
          const opt = node('option', '', `${rt.displayName} (${protocolShortLabel(rt.api)}${suffix})`);
          opt.value = rt.routeId;
          opts.push(opt);
        }
        routeSel.replaceChildren(...opts);
        routeSel.value = activeSel.routeId || '';
      }

      if (modelSel) {
        const rid = activeSel.routeId || '';
        const list = rid ? modelsForRoute(rid, routeCatalog, routesState) : [];
        if (list.length) {
          const opts = list.map(m => {
            const label = m.name && m.name !== m.modelId ? `${m.modelId} · ${m.name}` : m.modelId;
            const suffix = m.selectable === false && m.unselectableReason ? ` [${unselectableReasonLabel(m.unselectableReason)}]` : '';
            const opt = node('option', '', label + suffix);
            opt.value = m.modelId;
            return opt;
          });
          modelSel.replaceChildren(...opts);
          const wanted = activeSel.modelId || list[0].modelId;
          if (!list.some(m => m.modelId === wanted) && wanted) {
            const extra = node('option', '', wanted);
            extra.value = wanted;
            modelSel.append(extra);
          }
          modelSel.value = wanted;
        } else if (activeSel.modelId) {
          const opt = node('option', '', activeSel.modelId);
          opt.value = activeSel.modelId;
          modelSel.replaceChildren(opt);
          modelSel.value = activeSel.modelId;
        } else if (!rid) {
          const opt = node('option', '', '请先选择线路');
          opt.value = '';
          modelSel.replaceChildren(opt);
          modelSel.value = '';
        }
      }
      renderComposerRouteMeta();
    }

    function renderComposerRouteMeta() {
      const bar = $('composerRouteMeta');
      if (!bar) return;
      const rt = activeRouteObj();
      const activeSel = routesState?.activeSelection || {};
      const piInfo = piModelsConfigStatusInfo(routesState?.piModelsConfig || piModelsConfig, routesState?.piModelsNotice || '');
      const chips = [];

      if (rt) {
        const cred = credentialStatusInfo(rt, effectiveRuntimeMode);
        const protoOk = effectiveRuntimeMode === 'pi_rpc' || isDirectSupportedProtocol(rt.api);
        const modelId = activeSel.modelId || $('modelSelect')?.value || rt.defaultModel || '';
        const modelEntry = findCatalogModel(rt.routeId, modelId, routeCatalog, routesState);

        chips.push(node('span', 'route-meta-chip route-meta-primary', `${rt.displayName} · ${modelId || '未选模型'}`));
        const apiPill = node('span', `route-meta-chip ${protoOk ? 'route-meta-proto' : 'route-meta-error'}`,
          protoOk ? protocolShortLabel(rt.api) : `${protocolShortLabel(rt.api)}（需 Pi）`);
        chips.push(apiPill);

        if (!cred.ready) {
          const credBtn = button(`route-meta-chip route-meta-action ${cred.tone === 'error' ? 'route-meta-error' : 'route-meta-warn'}`,
            `${cred.text} · 去配置`, () => { openSettings(); openRouteCredPanel(rt); });
          chips.push(credBtn);
        }

        for (const cap of summarizeModelCapabilities(modelEntry)) {
          const cls = cap.tone === 'warn' ? 'route-meta-warn' : cap.tone === 'ok' ? 'route-meta-ok' : 'route-meta-muted';
          chips.push(node('span', `route-meta-chip ${cls}`, cap.text));
        }

        if (pendingImages.length > 0 && modelEntry && !modelSupportsVision(modelEntry)) {
          chips.push(node('span', 'route-meta-chip route-meta-error', '当前模型仅支持文本，附带图片将被拒绝'));
        }
      } else if ((routesState?.routes || []).length > 0) {
        const pickBtn = button('route-meta-chip route-meta-action route-meta-warn', '未选择主线路 · 前往设置', () => openSettings());
        chips.push(pickBtn);
      }

      if (lastTurnRoute && (!rt || lastTurnRoute.routeId === rt.routeId)) {
        const actualText = formatTurnRouteSummary(lastTurnRoute);
        if (actualText) {
          chips.push(node('span', `route-meta-chip ${lastTurnRoute.fallbackUsed ? 'route-meta-warn' : 'route-meta-muted'}`, `本轮实发：${actualText}`));
        }
      }

      if (lastTurnCompatNote) {
        const notePill = node('span', 'route-meta-chip route-meta-warn', `未生效预设项：${lastTurnCompatNote}`);
        notePill.title = lastTurnCompatNote;
        chips.push(notePill);
      }

      if (activeSel.summaryStatus === 'unresolved') {
        const sumBtn = button('route-meta-chip route-meta-action route-meta-warn',
          `摘要线路未解析 (${activeSel.summaryUnresolvedRaw || '需处理'})`, () => openSettings());
        chips.push(sumBtn);
      }

      if (effectiveRuntimeMode === 'pi_rpc' && piInfo.needsRecovery) {
        const syncBtn = button('route-meta-chip route-meta-action route-meta-error',
          'Pi 投影待恢复 · 点击同步', () => run(() => syncPiModelsNow(false, 'both')));
        chips.push(syncBtn);
      }

      bar.replaceChildren(...chips);
      bar.hidden = chips.length === 0;
    }

    function populateRouteEditorStaticOptions() {
      const apiSel = $('routeEdApi');
      if (apiSel && !apiSel.options.length) {
        apiSel.replaceChildren(...PROTOCOL_OPTIONS.map(p => {
          const opt = node('option', '', p.label);
          opt.value = p.value;
          return opt;
        }));
      }
      const dl = $('nativeProviderSuggestions');
      if (dl && !dl.children.length) {
        dl.replaceChildren(...NATIVE_PROVIDER_SUGGESTIONS.map(p => {
          const opt = document.createElement('option');
          opt.value = p.id;
          opt.label = `${p.label} (${p.defaultApi})`;
          return opt;
        }));
      }
      const compatGrid = $('routeEdCompatGrid');
      if (compatGrid && !compatGrid.children.length) {
        for (const item of COMPAT_BOOLEAN_KEYS) {
          const lbl = document.createElement('label');
          lbl.className = 'route-compat-select';
          lbl.append(node('span', '', item.label));
          const sel = document.createElement('select');
          sel.dataset.compatKey = item.key;
          sel.replaceChildren(...COMPAT_TRISTATE_OPTIONS.map(o => {
            const opt = node('option', '', o.label);
            opt.value = o.value;
            return opt;
          }));
          lbl.append(sel);
          compatGrid.append(lbl);
        }
        const mtfWrap = document.createElement('label');
        mtfWrap.className = 'route-compat-select';
        mtfWrap.append(node('span', '', 'maxTokensField'));
        const sel = document.createElement('select');
        sel.id = 'routeEdCompatMaxTokens';
        sel.replaceChildren(...COMPAT_MAX_TOKENS_OPTIONS.map(o => {
          const opt = node('option', '', o.label);
          opt.value = o.value;
          return opt;
        }));
        mtfWrap.append(sel);
        compatGrid.append(mtfWrap);
      }
    }

    function renderCustomModelRows(models) {
      const list = $('routeEdModelsList');
      if (!list) return;
      const items = Array.isArray(models) && models.length ? models : [];
      list.replaceChildren();
      if (!items.length) {
        list.append(node('div', 'drop-hint', '暂无自定义模型，可点击「草稿探活拉取模型」或「+ 添加模型」手动添加。'));
        return;
      }
      for (const spec of items) {
        appendCustomModelRow(spec);
      }
    }

    function appendCustomModelRow(spec = {}) {
      const list = $('routeEdModelsList');
      if (!list) return;
      const emptyHint = list.querySelector('.drop-hint');
      if (emptyHint) emptyHint.remove();
      const row = node('div', 'route-model-row');

      const idIn = document.createElement('input');
      idIn.type = 'text';
      idIn.className = 'rm-id';
      idIn.placeholder = '模型 ID (必填，如 org/model)';
      idIn.spellcheck = false;
      idIn.value = spec.id || '';
      idIn.setAttribute('aria-label', '模型 ID');

      const nameIn = document.createElement('input');
      nameIn.type = 'text';
      nameIn.className = 'rm-name';
      nameIn.placeholder = '展示名 (可选)';
      nameIn.value = spec.name || '';
      nameIn.setAttribute('aria-label', '模型展示名');

      const winIn = document.createElement('input');
      winIn.type = 'number';
      winIn.className = 'rm-window';
      winIn.min = '0';
      winIn.max = '10000000';
      winIn.placeholder = '窗口 (0=未知)';
      winIn.value = spec.contextWindow ? String(spec.contextWindow) : '';
      winIn.setAttribute('aria-label', '上下文窗口');

      const outIn = document.createElement('input');
      outIn.type = 'number';
      outIn.className = 'rm-maxout';
      outIn.min = '0';
      outIn.max = '1000000';
      outIn.placeholder = '最大输出';
      outIn.value = spec.maxOutput ? String(spec.maxOutput) : '';
      outIn.setAttribute('aria-label', '最大输出');

      const visLbl = document.createElement('label');
      visLbl.className = 'rm-flag';
      const visCb = document.createElement('input');
      visCb.type = 'checkbox';
      visCb.className = 'rm-vision';
      visCb.checked = Boolean(spec.vision);
      visLbl.append(visCb, node('span', '', '图片'));

      const thkLbl = document.createElement('label');
      thkLbl.className = 'rm-flag';
      const thkCb = document.createElement('input');
      thkCb.type = 'checkbox';
      thkCb.className = 'rm-thinking';
      thkCb.checked = Boolean(spec.thinking);
      thkLbl.append(thkCb, node('span', '', '思考'));

      const defBtn = button('btn-mini rm-def-btn', '默认', () => {
        const mid = idIn.value.trim();
        if (mid && $('routeEdDefaultModel')) $('routeEdDefaultModel').value = mid;
      }, '设为本线路默认模型');

      const rmBtn = button('btn-mini rm-del-btn', '×', () => {
        row.remove();
        if (!list.querySelector('.route-model-row')) {
          list.append(node('div', 'drop-hint', '暂无自定义模型，可点击「草稿探活拉取模型」或「+ 添加模型」手动添加。'));
        }
      }, '移除此模型');

      row.append(idIn, nameIn, winIn, outIn, visLbl, thkLbl, defBtn, rmBtn);
      list.append(row);
    }

    function readRouteEditorDraft() {
      const kind = routeEditorState?.kind === 'native' ? 'native' : 'custom';
      const models = [];
      for (const row of ($('routeEdModelsList')?.querySelectorAll('.route-model-row') || [])) {
        const id = row.querySelector('.rm-id')?.value.trim() || '';
        if (!id) continue;
        const name = row.querySelector('.rm-name')?.value.trim() || '';
        const cwRaw = row.querySelector('.rm-window')?.value.trim() || '';
        const moRaw = row.querySelector('.rm-maxout')?.value.trim() || '';
        models.push({
          id,
          name,
          contextWindow: cwRaw === '' ? 0 : Number(cwRaw),
          maxOutput: moRaw === '' ? 0 : Number(moRaw),
          vision: Boolean(row.querySelector('.rm-vision')?.checked),
          thinking: Boolean(row.querySelector('.rm-thinking')?.checked)
        });
      }
      const compat = {};
      for (const sel of ($('routeEdCompatGrid')?.querySelectorAll('select[data-compat-key]') || [])) {
        if (sel.value === 'true') compat[sel.dataset.compatKey] = true;
        else if (sel.value === 'false') compat[sel.dataset.compatKey] = false;
      }
      const mtf = $('routeEdCompatMaxTokens')?.value || '';
      if (mtf) compat.maxTokensField = mtf;
      return {
        kind,
        displayName: $('routeEdDisplayName')?.value.trim() || '',
        nativeProvider: $('routeEdNativeProvider')?.value.trim() || '',
        providerBrand: $('routeEdBrand')?.value.trim() || '',
        api: $('routeEdApi')?.value || '',
        authMode: kind === 'native' ? 'required' : ($('routeEdAuthMode')?.value === 'none' ? 'none' : 'required'),
        baseUrl: $('routeEdBaseUrl')?.value.trim() || '',
        apiKey: $('routeEdApiKey')?.value.trim() || '',
        defaultModel: $('routeEdDefaultModel')?.value.trim() || '',
        models,
        compat
      };
    }

    function setRouteDraftApiKeyHint(msg = '') {
      const hintEl = $('routeEdApiKeyHint');
      if (!hintEl) return;
      hintEl.textContent = msg;
      hintEl.hidden = !msg;
    }

    function syncRouteDraftScope() {
      if (!routeEditorState) return;
      const draft = readRouteEditorDraft();
      const keyIn = $('routeEdApiKey');
      const isNone = routeEditorState.mode === 'create' && draft.authMode === 'none';
      if (keyIn) keyIn.disabled = isNone;
      const nextScope = routeDraftScopeKey(draft, routeEditorState);
      if (shouldClearDraftCredential(routeEditorState.scopeKey, nextScope)) {
        const hadKey = Boolean(keyIn && keyIn.value);
        routeEditorState.scopeKey = nextScope;
        routeDraftScopeSeq++;
        if (keyIn) keyIn.value = '';
        if (routeEditorState.mode === 'create') {
          if (isNone) {
            setRouteDraftApiKeyHint('');
          } else if (hadKey || draft.baseUrl || draft.nativeProvider) {
            setRouteDraftApiKeyHint('目标地址、协议或供应商已变更，已自动清空草稿密钥，请重新输入。');
          }
        }
      } else if (isNone && keyIn) {
        keyIn.value = '';
        setRouteDraftApiKeyHint('');
      }
    }

    function openRouteEditor(mode, route = null) {
      populateRouteEditorStaticOptions();
      closeRouteCredPanel();
      routeDraftScopeSeq++;
      const isEdit = mode === 'edit' && route;
      const kind = isEdit ? (route.kind === 'native' ? 'native' : 'custom') : (mode === 'native' ? 'native' : 'custom');
      routeEditorState = {
        mode: isEdit ? 'edit' : 'create',
        kind,
        routeId: isEdit ? route.routeId : '',
        version: isEdit ? route.version : 0,
        scopeKey: ''
      };
      const panel = $('routeEditorPanel');
      if (!panel) return;
      panel.hidden = false;
      $('routeEditorTitle').textContent = isEdit
        ? `编辑${kind === 'native' ? '原生供应商' : '自定义中转'}线路：${route.displayName}`
        : (kind === 'native' ? '添加原生供应商线路' : '添加自定义中转线路');

      $('routeEdNativeProviderWrap').hidden = kind !== 'native';
      $('routeEdBrandWrap').hidden = kind === 'native';
      $('routeEdAuthModeWrap').hidden = kind === 'native';
      $('routeEdModelsWrap').hidden = kind === 'native';
      $('btnRouteDraftProbe').hidden = kind === 'native';
      $('routeEdApiKeyWrap').hidden = isEdit;
      $('routeEdEditCredNote').hidden = !isEdit;
      $('routeEdBaseUrlLabel').textContent = kind === 'native' ? '自定义覆盖地址（可选，留空用 Pi 原生默认端点）' : '接口地址 (Base URL，必填)';

      $('routeEdDisplayName').value = isEdit ? (route.displayName || '') : '';
      const npIn = $('routeEdNativeProvider');
      npIn.value = isEdit ? (route.nativeProvider || '') : '';
      npIn.readOnly = isEdit;
      $('routeEdBrand').value = isEdit ? (route.providerBrand || '') : '';
      $('routeEdApi').value = isEdit ? (route.api || 'openai-completions') : (kind === 'native' ? 'anthropic-messages' : 'openai-completions');
      $('routeEdAuthMode').value = isEdit && route.authMode === 'none' ? 'none' : 'required';
      $('routeEdBaseUrl').value = isEdit ? (route.baseUrl || '') : '';
      $('routeEdApiKey').value = '';
      $('routeEdApiKey').disabled = !isEdit && $('routeEdAuthMode').value === 'none';
      setRouteDraftApiKeyHint('');
      $('routeEdDefaultModel').value = isEdit ? (route.defaultModel || '') : '';

      const initModels = isEdit && Array.isArray(route.modelOverrides?.models)
        ? route.modelOverrides.models
        : (kind === 'custom' ? [] : []);
      renderCustomModelRows(initModels);

      const compat = (isEdit && route.compat && typeof route.compat === 'object') ? route.compat : {};
      for (const sel of ($('routeEdCompatGrid')?.querySelectorAll('select[data-compat-key]') || [])) {
        const val = compat[sel.dataset.compatKey];
        sel.value = val === true ? 'true' : (val === false ? 'false' : '');
      }
      if ($('routeEdCompatMaxTokens')) $('routeEdCompatMaxTokens').value = compat.maxTokensField || '';
      if ($('routeEdCompatDetails')) $('routeEdCompatDetails').open = Object.keys(compat).length > 0;
      if ($('routeEdError')) { $('routeEdError').hidden = true; $('routeEdError').textContent = ''; }
      routeEditorState.scopeKey = routeDraftScopeKey(readRouteEditorDraft(), routeEditorState);
      $('routeEdDisplayName').focus();
    }

    function closeRouteEditor() {
      routeDraftScopeSeq++;
      routeEditorState = null;
      if ($('routeEdApiKey')) $('routeEdApiKey').value = '';
      setRouteDraftApiKeyHint('');
      if ($('routeEditorPanel')) $('routeEditorPanel').hidden = true;
      if ($('routeEdError')) { $('routeEdError').hidden = true; $('routeEdError').textContent = ''; }
    }

    function openRouteCredPanel(route) {
      if (!route) return;
      closeRouteEditor();
      routeCredScopeSeq++;
      routeCredTargetId = route.routeId;
      const panel = $('routeCredentialPanel');
      if (!panel) return;
      panel.hidden = false;
      const cred = credentialStatusInfo(route, effectiveRuntimeMode);
      $('routeCredTitle').textContent = `管理凭证：${route.displayName}`;
      $('routeCredMeta').textContent = `线路 ID：${route.routeId} · 协议：${protocolShortLabel(route.api)} · 当前状态：${cred.text}`;
      $('routeCredApiKey').value = '';
      $('btnRevokeRouteCred').disabled = route.credentialStatus !== 'configured';
      if ($('routeCredError')) { $('routeCredError').hidden = true; $('routeCredError').textContent = ''; }
      $('routeCredApiKey').focus();
    }

    function closeRouteCredPanel() {
      routeCredScopeSeq++;
      routeCredTargetId = '';
      if ($('routeCredApiKey')) $('routeCredApiKey').value = '';
      if ($('routeCredentialPanel')) $('routeCredentialPanel').hidden = true;
      if ($('routeCredError')) { $('routeCredError').hidden = true; $('routeCredError').textContent = ''; }
    }

    function populateSummaryModelOptions(routeId, preferredModel = '') {
      const sel = $('cfgSummaryModel');
      if (!sel) return;
      const list = modelsForRoute(routeId, routeCatalog, routesState);
      const opts = list.map(m => {
        const opt = node('option', '', m.modelId);
        opt.value = m.modelId;
        return opt;
      });
      if (preferredModel && !list.some(m => m.modelId === preferredModel)) {
        const opt = node('option', '', preferredModel);
        opt.value = preferredModel;
        opts.push(opt);
      }
      if (!opts.length) {
        const opt = node('option', '', '无可用模型');
        opt.value = '';
        opts.push(opt);
      }
      sel.replaceChildren(...opts);
      if (preferredModel && [...sel.options].some(o => o.value === preferredModel)) {
        sel.value = preferredModel;
      } else if (sel.options.length) {
        sel.value = sel.options[0].value;
      }
    }

    function renderSummaryRouteSection() {
      const sec = $('summaryRouteSection');
      if (!sec) return;
      const routes = Array.isArray(routesState?.routes) ? routesState.routes : [];
      if (!routes.length) {
        sec.hidden = true;
        return;
      }
      sec.hidden = false;
      const activeSel = routesState?.activeSelection || {};
      const badge = $('summaryRouteBadge');
      const modeSel = $('cfgSummaryMode');
      const routeSel = $('cfgSummaryRoute');
      const modelSel = $('cfgSummaryModel');

      if (badge) {
        if (activeSel.summaryStatus === 'unresolved') {
          badge.textContent = `未解析 (${activeSel.summaryUnresolvedRaw || '需处理'})`;
          badge.className = 'route-pill route-pill-warn';
        } else if (activeSel.summaryStatus === 'explicit') {
          const sr = routes.find(r => r.routeId === activeSel.summaryRouteId);
          badge.textContent = `独立：${sr ? sr.displayName : activeSel.summaryRouteId} · ${activeSel.summaryModelId}`;
          badge.className = 'route-pill route-pill-ok';
        } else {
          badge.textContent = '跟随主线路';
          badge.className = 'route-pill route-pill-muted';
        }
      }

      if (routeSel) {
        routeSel.replaceChildren(...routes.map(r => {
          const opt = node('option', '', `${r.displayName} (${protocolShortLabel(r.api)})`);
          opt.value = r.routeId;
          return opt;
        }));
      }

      const mode = activeSel.summaryStatus === 'explicit' ? 'explicit' : 'follow_active';
      if (modeSel && document.activeElement !== modeSel) modeSel.value = mode;
      const showExplicit = (modeSel?.value || mode) === 'explicit';
      if (routeSel) {
        routeSel.hidden = !showExplicit;
        if (showExplicit) {
          const targetRid = activeSel.summaryRouteId && routes.some(r => r.routeId === activeSel.summaryRouteId)
            ? activeSel.summaryRouteId : (routes[0]?.routeId || '');
          if (document.activeElement !== routeSel) routeSel.value = targetRid;
          populateSummaryModelOptions(routeSel.value, activeSel.summaryModelId || '');
        }
      }
      if (modelSel) modelSel.hidden = !showExplicit;
    }

    function renderRoutesWorkbench() {
      const wb = $('routesWorkbench');
      if (!wb) return;
      const routes = Array.isArray(routesState?.routes) ? routesState.routes : [];
      const activeSel = routesState?.activeSelection || {};
      const verBadge = $('routesConfigVerBadge');
      if (verBadge) verBadge.textContent = `v${routesState?.configVersion || 1}`;

      // Toggle legacy single-endpoint section cleanly when multi-route is active.
      const legacySec = $('directEndpointSection');
      if (legacySec) {
        legacySec.hidden = isMultiRouteMode(routesState);
      }

      // Render recovery / status banners.
      const banner = $('routesRecoveryBanner');
      if (banner) {
        banner.replaceChildren();
        const alerts = [];
        const piInfo = piModelsConfigStatusInfo(routesState?.piModelsConfig || piModelsConfig, routesState?.piModelsNotice || '');
        if (routesReadOnlyNotice) {
          alerts.push({ tone: 'warn', text: routesReadOnlyNotice });
        }
        if (piInfo.manual) {
          alerts.push({ tone: 'warn', text: piInfo.text });
        } else if (piInfo.needsRecovery) {
          alerts.push({
            tone: 'error',
            text: piInfo.text,
            actions: [button('btn-mini', '重试同步 Pi 投影', () => run(() => syncPiModelsNow(false, 'both')))]
          });
        }
        if (activeSel.summaryStatus === 'unresolved') {
          alerts.push({
            tone: 'warn',
            text: `摘要线路未解析（原目标：${activeSel.summaryUnresolvedRaw || '未知'}）。主对话不受影响，但手动摘要与后台自动归档已 Fail-Closed 阻断。`,
            actions: [
              button('btn-mini', '显式跟随主线路', () => run(async () => {
                await applySummaryModeDirect('follow_active');
              })),
              button('btn-mini', '指定新摘要线路', () => {
                if ($('cfgSummaryMode')) {
                  $('cfgSummaryMode').value = 'explicit';
                  $('cfgSummaryMode').dispatchEvent(new Event('change', { bubbles: true }));
                  $('cfgSummaryRoute')?.focus();
                }
              })
            ]
          });
        }
        if (alerts.length) {
          banner.hidden = false;
          for (const a of alerts) {
            const item = node('div', `routes-banner-item is-${a.tone}`);
            item.append(node('span', 'routes-banner-text', a.text));
            if (a.actions?.length) {
              const actWrap = node('div', 'routes-banner-actions');
              actWrap.append(...a.actions);
              item.append(actWrap);
            }
            banner.append(item);
          }
        } else {
          banner.hidden = true;
        }
      }

      // Render route cards.
      const list = $('routesList');
      if (list) {
        list.replaceChildren();
        if (!routes.length) {
          list.append(node('div', 'routes-empty-hint', '尚未保存多线路配置。点击上方「+ 原生供应商」或「+ 自定义中转」添加线路，或直接使用下方快速单配置。'));
        } else {
          for (const rt of routes) {
            const isActive = activeSel.routeId === rt.routeId;
            const isSummary = activeSel.summaryStatus === 'explicit' && activeSel.summaryRouteId === rt.routeId;
            const cred = credentialStatusInfo(rt, effectiveRuntimeMode);
            const protoOk = effectiveRuntimeMode === 'pi_rpc' || isDirectSupportedProtocol(rt.api);
            const rtModels = modelsForRoute(rt.routeId, routeCatalog, routesState);

            const card = node('article', `route-card${isActive ? ' is-active' : ''}`);
            card.setAttribute('role', 'listitem');
            card.dataset.routeId = rt.routeId;

            const top = node('div', 'route-card-top');
            const titleGroup = node('div', 'route-card-title-group');
            titleGroup.append(
              node('strong', 'route-card-name', rt.displayName),
              node('span', 'route-pill route-pill-muted', rt.kind === 'native' ? `原生 · ${rt.nativeProvider}` : '自定义'),
              node('span', `route-pill ${protoOk ? 'route-pill-proto' : 'route-pill-error'}`, protoOk ? protocolShortLabel(rt.api) : `${protocolShortLabel(rt.api)} · 需 Pi`),
              node('span', `route-pill route-pill-${cred.tone}`, cred.text)
            );
            if (isActive) titleGroup.append(node('span', 'route-pill route-pill-active', '当前主线路'));
            if (isSummary) titleGroup.append(node('span', 'route-pill route-pill-ok', '摘要线路'));
            top.append(titleGroup);

            const actions = node('div', 'route-card-actions');
            const actBtn = button('btn-mini', isActive ? '已激活' : '设为当前', () => run(async () => {
              const targetModel = preferredModelForRoute(rt, routeCatalog, routesState);
              if (!targetModel) {
                setRoutesActionStatus(`线路「${rt.displayName}」尚未声明可用模型，请先编辑添加模型。`, true);
                openRouteEditor('edit', rt);
                return;
              }
              await selectActiveRouteModel(rt.routeId, targetModel);
            }));
            actBtn.disabled = isActive;
            actBtn.dataset.routeAction = 'select';

            const editBtn = button('btn-mini', '编辑', () => openRouteEditor('edit', rt));
            editBtn.dataset.routeAction = 'edit';

            const credBtn = button('btn-mini', '凭证', () => openRouteCredPanel(rt));
            credBtn.dataset.routeAction = 'cred';

            const probeBtn = button('btn-mini', '探活', () => run(() => storedProbeRoute(rt)));
            probeBtn.dataset.routeAction = 'probe';

            const delBtn = button('btn-mini btn-danger', '删除', () => run(() => deleteRouteById(rt)));
            delBtn.dataset.routeAction = 'delete';

            actions.append(actBtn, editBtn, credBtn, probeBtn, delBtn);
            top.append(actions);

            const meta = node('div', 'route-card-meta');
            const endpointLabel = rt.baseUrl || (rt.kind === 'native' ? `Pi 原生默认 (${rt.nativeProvider})` : '未设地址');
            const activeModelText = isActive && activeSel.modelId ? `当前模型：${activeSel.modelId}` : (rt.defaultModel ? `默认模型：${rt.defaultModel}` : '未设默认模型');
            const endpointEl = node('span', 'route-meta-endpoint', endpointLabel);
            endpointEl.title = endpointLabel;
            const modelsText = `${activeModelText} · 目录 ${rtModels.length} 个`;
            const modelsEl = node('span', 'route-meta-models', modelsText);
            modelsEl.title = modelsText;
            meta.append(endpointEl, modelsEl);

            card.append(top, meta);
            list.append(card);
          }
        }
      }
      renderSummaryRouteSection();
    }

    async function loadRoutesState(inheritedSeq = null, { fetchCatalog = true } = {}) {
      const reqSeq = inheritedSeq !== null ? inheritedSeq : ++settingsFetchSeq;
      try {
        const rRes = await api('routes');
        if (reqSeq !== settingsFetchSeq) return;
        const nextRoutes = Array.isArray(rRes?.routes) ? rRes.routes : [];
        routesState = {
          configVersion: Number(rRes?.configVersion) || 1,
          schemaVersion: Number(rRes?.schemaVersion) || 1,
          activeSelection: rRes?.activeSelection || { routeId: '', modelId: '', summaryStatus: 'follow_active', summaryRouteId: '', summaryModelId: '', summaryUnresolvedRaw: '' },
          routes: nextRoutes,
          piModelsConfig: rRes?.piModelsConfig || piModelsConfig,
          piModelsNotice: rRes?.piModelsNotice || ''
        };
        if (rRes?.piModelsConfig) piModelsConfig = rRes.piModelsConfig;

        const shouldFetchCatalog = fetchCatalog && (effectiveRuntimeMode === 'pi_rpc' || nextRoutes.length > 0);
        if (shouldFetchCatalog) {
          const catRes = await api('pi/models').catch(() => null);
          if (reqSeq !== settingsFetchSeq) return;
          if (catRes) {
            routeCatalog = Array.isArray(catRes.piModels) ? catRes.piModels : [];
            if (effectiveRuntimeMode === 'pi_rpc') piModels = routeCatalog;
            if (catRes.pi) piStatus = catRes.pi;
            if (catRes.piModelsConfig) {
              piModelsConfig = catRes.piModelsConfig;
              routesState.piModelsConfig = catRes.piModelsConfig;
            }
          }
        } else if (nextRoutes.length === 0 && effectiveRuntimeMode !== 'pi_rpc') {
          routeCatalog = [];
        }
        renderComposerRouteControls();
        renderRoutesWorkbench();
        syncPiRuntimeUI();
        renderMemoryPanel();
      } catch (err) {
        if (reqSeq !== settingsFetchSeq) return;
        if (err?.status === 403 || err?.code === 'denied') {
          routesReadOnlyNotice = formatRouteApiError(err);
          renderRoutesWorkbench();
        }
      }
    }

    async function selectActiveRouteModel(routeId, modelId) {
      try {
        const res = await trustedRouteApi('routes/select', {
          configVersion: routesState.configVersion,
          routeId: String(routeId || ''),
          modelId: String(modelId || '')
        }, 'POST');
        routesReadOnlyNotice = '';
        routesState.configVersion = Number(res.configVersion) || routesState.configVersion;
        if (res.activeSelection) routesState.activeSelection = res.activeSelection;
        lastTurnRoute = null;
        lastTurnCompatNote = '';
        await loadRoutesState();
        const rt = activeRouteObj();
        const label = rt ? `${rt.displayName} · ${routesState.activeSelection.modelId}` : '已清空主线路';
        setRoutesActionStatus(`已切换当前线路：${label}`);
        showToast(`已切换线路：${label}`);
        return true;
      } catch (err) {
        if (err?.status === 403 || err?.code === 'denied') routesReadOnlyNotice = formatRouteApiError(err);
        const msg = formatRouteApiError(err, '切换线路失败');
        setRoutesActionStatus(msg, true);
        showToast(msg, { tone: 'error' });
        if (err?.status === 409 || err?.code === 'revision_conflict') {
          await loadRoutesState();
        } else {
          renderComposerRouteControls();
        }
        return false;
      }
    }

    async function applySummaryModeDirect(summaryMode, summaryRouteId = '', summaryModelId = '') {
      const activeSel = routesState?.activeSelection || {};
      const payload = {
        configVersion: routesState.configVersion,
        routeId: activeSel.routeId || '',
        modelId: activeSel.modelId || '',
        summaryMode
      };
      if (summaryMode === 'explicit') {
        payload.summaryRouteId = summaryRouteId;
        payload.summaryModelId = summaryModelId;
      }
      try {
        const res = await trustedRouteApi('routes/select', payload, 'POST');
        routesState.configVersion = Number(res.configVersion) || routesState.configVersion;
        if (res.activeSelection) routesState.activeSelection = res.activeSelection;
        await loadRoutesState();
        setRoutesActionStatus(summaryMode === 'follow_active' ? '已设置摘要线路跟随当前主线路' : `已设置独立摘要线路：${summaryModelId}`);
      } catch (err) {
        const msg = formatRouteApiError(err, '更新摘要线路失败');
        setRoutesActionStatus(msg, true);
        if (err?.status === 409 || err?.code === 'revision_conflict') await loadRoutesState();
      }
    }

    async function submitRouteEditor() {
      if (!routeEditorState) return;
      syncRouteDraftScope();
      const errEl = $('routeEdError');
      if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
      const submitSeq = routeDraftScopeSeq;
      const submitScope = routeEditorState.scopeKey;
      const draft = readRouteEditorDraft();
      if (!draft.displayName) {
        if (errEl) { errEl.textContent = '请填写线路显示名（1–64 字符）。'; errEl.hidden = false; }
        return;
      }
      if (draft.kind === 'native' && !draft.nativeProvider) {
        if (errEl) { errEl.textContent = '请填写原生供应商 ID（如 anthropic、openai、deepseek）。'; errEl.hidden = false; }
        return;
      }
      if (draft.kind === 'custom' && !draft.baseUrl) {
        if (errEl) { errEl.textContent = '自定义中转线路必须填写接口地址 (Base URL)。'; errEl.hidden = false; }
        return;
      }
      try {
        let res;
        if (routeEditorState.mode === 'create') {
          const payload = buildCreateRoutePayload(draft, routesState.configVersion);
          res = await trustedRouteApi('routes', payload, 'POST');
          setRoutesActionStatus(`已添加线路：${res.route?.displayName || draft.displayName}${res.piModelsNotice ? ' · ' + res.piModelsNotice : ''}`);
        } else {
          const payload = buildUpdateRoutePayload(draft, routeEditorState.routeId, routeEditorState.version);
          res = await trustedRouteApi('routes', payload, 'PUT');
          const extra = res.credentialDetached ? '（端点或协议已变更，旧凭证已自动解绑，请重新配置密钥）' : '';
          setRoutesActionStatus(`已更新线路：${res.route?.displayName || draft.displayName}${extra}`);
        }
        if (routeEditorState && submitSeq === routeDraftScopeSeq && submitScope === routeEditorState.scopeKey) {
          closeRouteEditor();
        }
        await loadRoutesState();
      } catch (err) {
        if (err?.status === 403 || err?.code === 'denied') routesReadOnlyNotice = formatRouteApiError(err);
        if (!routeEditorState || submitSeq !== routeDraftScopeSeq || submitScope !== routeEditorState.scopeKey) return;
        const msg = formatRouteApiError(err, '保存线路失败');
        if (errEl) { errEl.textContent = msg; errEl.hidden = false; }
        setRoutesActionStatus(msg, true);
        if (err?.status === 409 || err?.code === 'revision_conflict') {
          await loadRoutesState();
        }
      }
    }

    async function probeDraftRoute() {
      if (!routeEditorState) return;
      syncRouteDraftScope();
      const errEl = $('routeEdError');
      if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
      const probeSeq = routeDraftScopeSeq;
      const probeScope = routeEditorState.scopeKey;
      const draft = readRouteEditorDraft();
      if (!draft.baseUrl) {
        if (errEl) { errEl.textContent = '草稿探活前请先填写接口地址 (Base URL)。'; errEl.hidden = false; }
        return;
      }
      setRoutesActionStatus('正在执行草稿探活（不借用已存凭证）…');
      try {
        const payload = buildDraftProbePayload(draft);
        const res = await trustedRouteApi('routes/probe', payload, 'POST');
        if (!routeEditorState || probeSeq !== routeDraftScopeSeq || probeScope !== routeEditorState.scopeKey) return;
        const models = Array.isArray(res?.models) ? res.models.filter(Boolean) : [];
        if (!models.length) {
          if (errEl) { errEl.textContent = '探活成功，但上游未返回任何模型。'; errEl.hidden = false; }
          setRoutesActionStatus('草稿探活未返回模型', true);
          return;
        }
        const existing = draft.models || [];
        const existingMap = new Map(existing.map(m => [m.id, m]));
        const merged = models.map(id => existingMap.get(id) || { id, name: '', contextWindow: 0, maxOutput: 0, vision: false, thinking: false });
        for (const m of existing) {
          if (!models.includes(m.id)) merged.push(m);
        }
        renderCustomModelRows(merged);
        if ($('routeEdDefaultModel') && !$('routeEdDefaultModel').value.trim()) {
          $('routeEdDefaultModel').value = models[0];
        }
        setRoutesActionStatus(`草稿探活成功：已拉取 ${models.length} 个模型`);
      } catch (err) {
        if (!routeEditorState || probeSeq !== routeDraftScopeSeq || probeScope !== routeEditorState.scopeKey) return;
        const msg = formatRouteApiError(err, '草稿探活失败');
        if (errEl) { errEl.textContent = msg; errEl.hidden = false; }
        setRoutesActionStatus(msg, true);
      }
    }

    async function storedProbeRoute(route) {
      if (!route) return;
      setRoutesActionStatus(`正在用已存凭证探活「${route.displayName}」…`);
      try {
        const res = await trustedRouteApi('routes/probe', buildStoredProbePayload(route.routeId), 'POST');
        const models = Array.isArray(res?.models) ? res.models.filter(Boolean) : [];
        setRoutesActionStatus(`已存线路「${route.displayName}」探活成功：返回 ${models.length} 个模型${models.length ? `（${models.slice(0, 3).join('、')}${models.length > 3 ? ' 等' : ''}）` : ''}`);
      } catch (err) {
        const msg = formatRouteApiError(err, '已存线路探活失败');
        setRoutesActionStatus(`「${route.displayName}」${msg}`, true);
      }
    }

    async function saveRouteCredential() {
      const rt = (routesState?.routes || []).find(r => r.routeId === routeCredTargetId);
      if (!rt) return;
      const credSeq = routeCredScopeSeq;
      const errEl = $('routeCredError');
      if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
      const apiKey = $('routeCredApiKey')?.value.trim() || '';
      if (!apiKey) {
        if (errEl) { errEl.textContent = '请输入新的 API 密钥。'; errEl.hidden = false; }
        return;
      }
      try {
        const res = await trustedRouteApi('routes/credentials', {
          routeId: rt.routeId,
          version: rt.version,
          action: 'set',
          apiKey
        }, 'POST');
        if (credSeq === routeCredScopeSeq && routeCredTargetId === rt.routeId) {
          if ($('routeCredApiKey')) $('routeCredApiKey').value = '';
          closeRouteCredPanel();
        }
        await loadRoutesState();
        setRoutesActionStatus(`已更新「${rt.displayName}」凭证（v${res.credentialVersion || 1}）${res.piModelsNotice ? ' · ' + res.piModelsNotice : ''}`);
      } catch (err) {
        if (credSeq !== routeCredScopeSeq || routeCredTargetId !== rt.routeId) return;
        const msg = formatRouteApiError(err, '保存凭证失败');
        if (errEl) { errEl.textContent = msg; errEl.hidden = false; }
        setRoutesActionStatus(msg, true);
        if (err?.status === 409 || err?.code === 'revision_conflict') await loadRoutesState();
      }
    }

    async function revokeRouteCredential() {
      const rt = (routesState?.routes || []).find(r => r.routeId === routeCredTargetId);
      if (!rt) return;
      const ans = await promptDialog.confirm({
        title: '撤销线路凭证',
        message: `确认撤销「${rt.displayName}」的密钥？撤权后将立即阻断该线路后续出站请求，不会自动降级匿名。`
      });
      if (!ans?.confirmed) return;
      const errEl = $('routeCredError');
      if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
      try {
        await trustedRouteApi('routes/credentials', {
          routeId: rt.routeId,
          version: rt.version,
          action: 'revoke'
        }, 'POST');
        closeRouteCredPanel();
        await loadRoutesState();
        setRoutesActionStatus(`已撤销「${rt.displayName}」密钥（保持需认证态，不再发包）`);
      } catch (err) {
        const msg = formatRouteApiError(err, '撤销凭证失败');
        if (errEl) { errEl.textContent = msg; errEl.hidden = false; }
        setRoutesActionStatus(msg, true);
        if (err?.status === 409 || err?.code === 'revision_conflict') await loadRoutesState();
      }
    }

    async function deleteRouteById(route) {
      if (!route) return;
      const ans = await promptDialog.confirm({
        title: '删除模型线路',
        message: `确认删除线路「${route.displayName}」？该线路的凭证将被物理清除；若正在作为当前主线路将置空，若作为独立摘要线路将转为未解析阻断态。`
      });
      if (!ans?.confirmed) return;
      try {
        await trustedRouteApi('routes', { routeId: route.routeId, version: route.version }, 'DELETE');
        if (routeEditorState?.routeId === route.routeId) closeRouteEditor();
        if (routeCredTargetId === route.routeId) closeRouteCredPanel();
        lastTurnRoute = null;
        lastTurnCompatNote = '';
        await loadRoutesState();
        setRoutesActionStatus(`已删除线路：${route.displayName}`);
      } catch (err) {
        const msg = formatRouteApiError(err, '删除线路失败');
        setRoutesActionStatus(msg, true);
        if (err?.status === 409 || err?.code === 'revision_conflict') await loadRoutesState();
      }
    }

    function populateModelSelects(models, preferred, groupedOverride = null, exact = false, target = 'both') {
      const selectTargets = target === 'draft'
        ? [$('cfgDefaultModel')]
        : target === 'chat' ? [$('modelSelect')] : [$('modelSelect'), $('cfgDefaultModel')];
      if (exact) {
        const list = [...new Set((models || []).filter(Boolean))];
        for (const sel of selectTargets) {
          if (!sel) continue;
          sel.replaceChildren(...list.map(m => {
            const opt = node('option', '', m);
            opt.value = m;
            return opt;
          }));
          const cur = preferred && list.includes(preferred) ? preferred : (list[0] || '');
          if (cur) sel.value = cur;
        }
        return;
      }
      const useGrouped = (selectedRuntimeMode || effectiveRuntimeMode) === 'pi_rpc' && Array.isArray(groupedOverride || piModels) && (groupedOverride || piModels).length > 0;
      const gList = groupedOverride || piModels;
      if (useGrouped) {
        const groups = new Map();
        // Match Pi's short-name resolver. An asynchronously loaded model list
        // must not change the saved default's identity (and lose its window).
        const saved = settings?.defaultModel;
        const shortDefault = saved && !saved.includes('/') && settings?.modelsSource !== 'upstream' &&
          gList.filter(m => m?.modelId === saved).length === 1 ? saved : '';
        const allIds = [];
        for (const m of gList) {
          const fullKey = m?.fullId || m?.id;
          if (!fullKey) continue;
          const p = m.provider || 'default';
          // Live-fetched upstream IDs are opaque strings saved under the managed
          // tavern provider; expose the original id as the option value so both
          // chat and re-save never persist Pi's internal `tavern/<id>` key.
          const opaqueTavern = settings?.modelsSource === 'upstream' && p === 'tavern';
          const optionKey = shortDefault && m.modelId === shortDefault ? shortDefault
            : opaqueTavern ? (m.modelId || fullKey) : fullKey;
          allIds.push(optionKey);
          if (!groups.has(p)) groups.set(p, []);
          groups.get(p).push({ ...m, _key: optionKey, _short: m.modelId || m.id });
        }
        const fallback = piStatus?.activeModel && allIds.includes(piStatus.activeModel) ? piStatus.activeModel : allIds[0];
        for (const sel of selectTargets) {
          if (!sel) continue;
          const prevVal = sel.value;
          const target = [preferred, prevVal, fallback].find(v => v && allIds.includes(v)) || fallback || '';
          const frag = [];
          for (const [prov, items] of groups.entries()) {
            const og = document.createElement('optgroup');
            og.label = `📦 ${prov} (${items.length})`;
            for (const m of items) {
              const label = m.name && m.name !== m._short ? `${m._short} · ${m.name}` : m._short;
              const opt = node('option', '', label);
              opt.value = m._key;
              og.append(opt);
            }
            frag.push(og);
          }
          sel.replaceChildren(...frag);
          if (target) sel.value = target;
        }
        return;
      }
      const list = [...new Set([...(models || []), preferred].filter(Boolean))];
      if (!list.length) list.push('gemini-4-carbon');
      for (const sel of selectTargets) {
        if (!sel) continue;
        const cur = preferred || sel.value || list[0];
        sel.replaceChildren(...list.map(m => {
          const opt = node('option', '', m);
          opt.value = m;
          return opt;
        }));
        sel.value = list.includes(cur) ? cur : list[0];
      }
    }
    function syncPiRuntimeUI() {
      const mode = selectedRuntimeMode || effectiveRuntimeMode || 'direct';
      const badge = $('piRuntimeBadge');
      const sourceKind = piStatus?.source || '';
      const sourceLabel = sourceKind === 'bundled' ? '随包 Pi' : sourceKind === 'external' ? '外部 Pi' : 'Pi';
      if (badge) {
        if (effectiveRuntimeMode === 'pi_rpc') {
          badge.textContent = `${sourceLabel}${piStatus?.running ? ' · 在线' : ''}`;
          badge.classList.remove('is-direct');
        } else {
          badge.textContent = '内置直连';
          badge.classList.add('is-direct');
        }
      }
      const isPiRpc = mode === 'pi_rpc';
      $('btnModePiRpc')?.classList.toggle('is-active', isPiRpc);
      $('btnModeDirect')?.classList.toggle('is-active', !isPiRpc);
      if ($('radioModePiRpc')) $('radioModePiRpc').checked = isPiRpc;
      if ($('radioModeDirect')) $('radioModeDirect').checked = !isPiRpc;
      if ($('piRpcPanel')) $('piRpcPanel').hidden = mode !== 'pi_rpc';
      // Keep legacy endpoint fields visible only when no multi-route routes are configured.
      if ($('directEndpointSection')) $('directEndpointSection').hidden = isMultiRouteMode(routesState);
      const modelsBadge = $('piModelsConfigBadge');
      if (modelsBadge) {
        const pInfo = piModelsConfigStatusInfo(piModelsConfig, routesState?.piModelsNotice || '');
        modelsBadge.textContent = pInfo.text;
      }

      const dot = $('piHealthDot');
      const detailEl = $('piRpcDetailText');
      if (dot) {
        if (piStatus?.available) {
          dot.textContent = piStatus.running ? '已在线常驻' : '可用';
          dot.classList.remove('is-off');
        } else {
          dot.textContent = '不可用';
          dot.classList.add('is-off');
        }
      }
      if (detailEl) {
        if (!piStatus?.available) {
          detailEl.textContent = `Pi 运行时不可用：${piStatus?.error || '请检查随包运行时或切换为内置直连'}`;
        } else {
          const parts = [sourceLabel + (piStatus.version ? ' ' + piStatus.version : '') + (piStatus.nodeVersion ? ' · Node ' + piStatus.nodeVersion : '')];
          const caps = piStatus.capabilities;
          if (caps) {
            parts.push(`扩展 ${caps.extensions || 0} · Skills ${caps.skills || 0} · 模板 ${caps.promptTemplates || 0} · MCP ${caps.mcpConfigured ? '已配置' : '未配置'}`);
            if (caps.error) parts.push('资源清单错误：' + caps.error);
          }
          if (piStatus.activeModel) parts.push('当前默认：' + piStatus.activeModel);
          if (piModels.length) parts.push(`共 ${piModels.length} 个模型`);
          parts.push('宿主工具：' + ((caps?.bridgeTools || ['card_lore','update_vars','recall_history','memory_store','preset_tool']).join(' / ')));
          detailEl.textContent = parts.join(' · ');
          detailEl.title = detailEl.textContent;
        }
      }
    }
    async function syncPiModelsNow(silent = false, target = 'both', inheritedSeq = null) {
      const reqSeq = inheritedSeq !== null ? inheritedSeq : ++settingsFetchSeq;
      if (!silent && $('settingsStatusText')) $('settingsStatusText').textContent = '正在唤醒本机 Pi 并同步分组模型…';
      try {
        const res = await api('pi/models');
        if (reqSeq !== settingsFetchSeq) return;
        piModels = Array.isArray(res.piModels) ? res.piModels : [];
        routeCatalog = piModels;
        if (res.pi) piStatus = res.pi;
        if (res.piModelsConfig) piModelsConfig = res.piModelsConfig;
        if (routesState) {
          if (res.activeSelection) routesState.activeSelection = res.activeSelection;
          if (res.configVersion) routesState.configVersion = res.configVersion;
          if (res.piModelsConfig) routesState.piModelsConfig = res.piModelsConfig;
        }
        const savedModel = settings?.defaultModel || '';
        const pref = savedModel || res.activeModel || '';
        populateModelSelects(res.models, pref, piModels, false, target);
        renderComposerRouteControls();
        renderRoutesWorkbench();
        syncPiRuntimeUI();
        if (!silent && $('settingsStatusText')) {
          $('settingsStatusText').textContent = `已从本机 Pi 同步 ${piModels.length} 个分组模型`;
        }
      } catch (err) {
        if (reqSeq !== settingsFetchSeq) return;
        if (!silent && $('settingsStatusText')) {
          $('settingsStatusText').textContent = `同步本机 Pi 模型失败：${err.message || err}`;
        }
      }
    }
    let expandedPresetEntryIds = new Set();
    function mergedDisplayRegexScripts() {
      const cardRx = Array.isArray(detail?.regexScripts) ? detail.regexScripts : [];
      const activeName = settings?.activePresetName || '';
      const activePreset = presets.find(p => p.name === activeName);
      const presetRx = Array.isArray(activePreset?.regexScripts) ? activePreset.regexScripts : [];
      return [...cardRx, ...presetRx];
    }
    function refreshActiveTurnRegexRendering() {
      rules = compile(mergedDisplayRegexScripts());
      if (!active || !turns.length) return;
      canvasItems = [];
      canvasItemByKey.clear();
      artifact = null;
      activeCanvasIdx = 0;
      resetMessageWindow({ stickToBottom: messageVirtual.stickToBottom });
      canvas(true);
    }
    function renderPresetSelect(activeName) {
      const sel = $('cfgPresetSelect');
      if (!sel) return;
      const blank = node('option', '', '-- 自定义 / 未选预设 --');
      blank.value = '';
      const builtins = presets.filter(p => p.builtin);
      const customs = presets.filter(p => !p.builtin);
      const children = [blank];
      if (builtins.length) {
        const g1 = document.createElement('optgroup');
        g1.label = '✨ 内置纯血 Agent 预设';
        for (const p of builtins) {
          const opt = node('option', '', p.name);
          opt.value = p.name;
          g1.append(opt);
        }
        children.push(g1);
      }
      if (customs.length) {
        const g2 = document.createElement('optgroup');
        g2.label = '📥 已导入酒馆预设 (.json)';
        for (const p of customs) {
          const opt = node('option', '', p.name);
          opt.value = p.name;
          g2.append(opt);
        }
        children.push(g2);
      }
      sel.replaceChildren(...children);
      sel.value = presets.some(p => p.name === activeName) ? activeName : '';
      renderPresetWorkbench(sel.value);
    }
    function renderPresetWorkbench(presetName) {
      const bar = $('presetSummaryBar');
      const drawer = $('presetEntriesDrawer');
      const btnEntries = $('btnTogglePresetEntries');
      const btnDel = $('btnDeletePreset');
      const found = presets.find(p => p.name === presetName);
      if (!found) {
        if (bar) bar.hidden = true;
        if (drawer) drawer.hidden = true;
        if (btnEntries) btnEntries.hidden = true;
        if (btnDel) btnDel.hidden = true;
        return;
      }
      const entries = Array.isArray(found.entries) ? found.entries : [];
      const enabledPre = entries.filter(e => e.enabled && e.position === 'pre').length;
      const enabledPost = entries.filter(e => e.enabled && e.position === 'post').length;
      const rxCount = Array.isArray(found.regexScripts) ? found.regexScripts.length : 0;

      if (btnEntries) {
        btnEntries.hidden = entries.length === 0;
        btnEntries.textContent = `🎛️ 条目开关 (${enabledPre + enabledPost}/${entries.length})`;
      }
      if (btnDel) {
        btnDel.hidden = false;
        btnDel.textContent = found.builtin ? '↺ 恢复默认' : '🗑️ 删除';
      }
      if (bar) {
        bar.hidden = false;
        bar.replaceChildren();
        const statText = `前置文风 ${enabledPre} 条 · 后置破冰 ${enabledPost} 条` + (rxCount ? ` · 挂载清洗正则 ${rxCount} 条` : '');
        bar.append(node('span', '', found.description ? `${found.description}（${statText}）` : statText));
        const compat = found.compatibility || {};
        const warnings = [...(compat.samplingWarnings || []), ...(compat.scriptWarnings || [])];
        if (found.hasRequestScript && found.scriptHint) {
          const badge = node('span', 'preset-script-badge', warnings.length ? '⚠ 含未执行脚本层' : '⚡ 含脚本层');
          badge.title = found.scriptHint;
          bar.append(badge);
        }
        if (warnings.length) {
          const report = node('div', 'preset-compat-report');
          report.append(node('div', 'preset-compat-title', '兼容报告（以下能力尚未映射，未静默启用）'));
          for (const warning of warnings) report.append(node('div', 'preset-compat-line', `• ${warning}`));
          bar.append(report);
        }
        if (compat.samplingMapped?.length) {
          bar.append(node('div', 'preset-compat-mapped', `已映射采样参数：${compat.samplingMapped.join(' / ')}`));
        }
      }
      if (drawer && !drawer.hidden) {
        renderPresetEntriesList(found);
      }
    }
    function renderPresetEntriesList(presetObj) {
      const drawer = $('presetEntriesDrawer');
      if (!drawer || !presetObj) return;
      const entries = Array.isArray(presetObj.entries) ? presetObj.entries : [];
      if (!entries.length) {
        drawer.hidden = true;
        return;
      }
      drawer.replaceChildren(...entries.map((entry, idx) => {
        const key = `${presetObj.name}::${entry.identifier || idx}`;
        const row = node('div', `preset-entry-row${entry.enabled ? '' : ' is-disabled'}`);
        const top = node('div', 'preset-entry-top');
        const left = node('div', 'preset-entry-left');

        const chk = document.createElement('input');
        chk.type = 'checkbox';
        chk.checked = !!entry.enabled;
        chk.addEventListener('click', ev => ev.stopPropagation());
        chk.addEventListener('change', () => {
          run(async () => {
            const nextEntries = entries.map((it, i) => i === idx ? { ...it, enabled: chk.checked } : it);
            const res = await api('presets/entries', { name: presetObj.name, entries: nextEntries });
            presets = res.presets || presets;
            if (res.settings) settings = res.settings;
            const updated = presets.find(p => p.name === presetObj.name);
            if (updated && $('cfgPresetSelect').value === updated.name) {
              $('cfgStylePrompt').value = updated.stylePrompt || '';
            }
            renderPresetWorkbench(presetObj.name);
            $('settingsStatusText').textContent = `已${chk.checked ? '启用' : '停用'}条目：${entry.name}`;
          });
        });

        const isOpen = expandedPresetEntryIds.has(key);
        const previewId = `preset-preview-${idx}`;
        const titleId = `preset-entry-title-${idx}`;
        const posTag = node('span', `preset-pos-tag ${entry.position === 'post' ? 'is-post' : 'is-pre'}`, entry.position === 'post' ? '后置破冰' : '前置');
        const roleTag = node('span', 'preset-role-tag', entry.role || 'system');
        const titleEl = node('span', 'preset-entry-name', entry.name || entry.identifier || `条目 #${idx + 1}`);
        titleEl.id = titleId;
        titleEl.title = entry.content || '';
        chk.setAttribute('aria-labelledby', titleId);
        const toggleBtn = disclosureButton('preset-entry-toggle', isOpen, isOpen ? previewId : '', () => {
          if (expandedPresetEntryIds.has(key)) expandedPresetEntryIds.delete(key);
          else expandedPresetEntryIds.add(key);
          renderPresetEntriesList(presetObj);
          restoreFocusByKey(drawer, 'data-preset-toggle', key);
        }, [posTag, roleTag, titleEl]);
        toggleBtn.dataset.presetToggle = key;
        left.append(chk, toggleBtn);

        const right = node('small', '', `${entry.charCount || (entry.content || '').length} 字`);
        top.append(left, right);
        row.append(top);
        if (isOpen) {
          const previewEl = node('div', 'preset-entry-preview', entry.content || '');
          previewEl.id = previewId;
          row.append(previewEl);
        }
        return row;
      }));
    }
    async function loadSettings(startup = false) {
      const reqSeq = ++settingsFetchSeq;
      const [res, pres, pRes, wbRes, routesRes] = await Promise.all([
        api(startup ? 'settings?startup=1' : 'settings'),
        api('presets').catch(() => ({ presets: [] })),
        api('personas').catch(() => ({ personas: [] })),
        api('worldbooks').catch(() => ({ worldbooks: [] })),
        api('routes').catch(() => null)
      ]);
      if (reqSeq !== settingsFetchSeq) return;
      settings = res.settings || {};
      if (routesRes) {
        routesState = {
          configVersion: Number(routesRes.configVersion) || 1,
          schemaVersion: Number(routesRes.schemaVersion) || 1,
          activeSelection: routesRes.activeSelection || routesState.activeSelection,
          routes: Array.isArray(routesRes.routes) ? routesRes.routes : [],
          piModelsConfig: routesRes.piModelsConfig || res.piModelsConfig || piModelsConfig,
          piModelsNotice: routesRes.piModelsNotice || ''
        };
      }
      personas = pRes.personas || [];
      worldbooks = wbRes.worldbooks || [];
      if (!active) {
        const defP = personas.find(p => p.isDefault);
        effectivePersona = defP
          ? { name: defP.name, description: defP.description, avatar: defP.avatar, persona: defP.description }
          : { name: settings.userName || 'Player', description: settings.userPersona || '', avatar: '', persona: settings.userPersona || '' };
      }
      renderTopbarPersona();
      renderPersonaChips();
      renderExternalWorldbooks();
      effectiveRuntimeMode = res.effectiveRuntimeMode || settings.runtimeMode || 'direct';
      selectedRuntimeMode = effectiveRuntimeMode;
      settingsDraftModelsSource = settings.modelsSource || '';
      if (res.pi) piStatus = res.pi;
      if (res.piModelsConfig) piModelsConfig = res.piModelsConfig;
      presets = pres.presets || [];
      populateModelSelects(settings.models, settings.defaultModel);
      renderComposerRouteControls();
      renderRoutesWorkbench();
      syncPiRuntimeUI();
      if (effectiveRuntimeMode === 'pi_rpc' && !piModels.length) {
        syncPiModelsNow(true, 'both', reqSeq);
      } else if (routesState.routes.length > 0 && !startup) {
        api('pi/models').then(catRes => {
          if (reqSeq !== settingsFetchSeq || !catRes) return;
          routeCatalog = Array.isArray(catRes.piModels) ? catRes.piModels : [];
          renderComposerRouteControls();
          renderRoutesWorkbench();
        }).catch(() => {});
      }
      renderPresetSelect(settings.activePresetName || '');
      if ($('cfgRuntimeSource')) $('cfgRuntimeSource').value = settings.runtimeSource || (settings.runtimePolicyVersion ? 'auto' : 'external');
      $('cfgProviderType').value = settings.providerType || 'openai';
      $('cfgBaseUrl').value = settings.baseUrl || '';
      $('cfgApiKey').value = '';
      $('cfgKeyHint').textContent = settings.hasApiKey ? '（已存密钥）' : '（未设密钥）';
      $('cfgTemperature').value = settings.temperature ?? 0.85;
      $('cfgUserName').value = settings.userName || 'Player';
      $('cfgThinkingLevel').value = settings.thinkingLevel || '';
      chatThinking.value = thinkingOverride ?? settings.thinkingLevel ?? '';
      $('cfgUserPersona').value = settings.userPersona || '';
      $('cfgStylePrompt').value = settings.stylePrompt || '';
      $('cfgZhuyinCodec').checked = !!settings.enableZhuyinCodec;
      if ($('cfgCardScriptPolicy')) $('cfgCardScriptPolicy').value = settings.cardScriptPolicy === 'trusted' ? 'trusted' : 'sandboxed';
      rules = compile(mergedDisplayRegexScripts());
      renderMemoryPanel();
    }
    const chatThinking = $('chatThinking');
    for (const opt of $('cfgThinkingLevel').options) {
      const label = opt.value ? opt.textContent.split(' · ')[0] : '默认';
      chatThinking.add(new Option(`思考 · ${label}`, opt.value));
    }
    let thinkingOverride;
    chatThinking.addEventListener('change', () => { thinkingOverride = chatThinking.value; });
    function snapshotChatModelSelect() {
      const sel = $('modelSelect');
      if (!sel) return;
      chatSelectSnapshot = {
        value: sel.value,
        options: [...sel.children].map(child => child.cloneNode(true))
      };
    }
    function restoreChatEffectiveUI() {
      selectedRuntimeMode = effectiveRuntimeMode || '';
      syncPiRuntimeUI();
      if (routesState?.routes?.length > 0) {
        renderComposerRouteControls();
        chatSelectSnapshot = null;
        return;
      }
      const sel = $('modelSelect');
      if (sel && chatSelectSnapshot) {
        sel.replaceChildren(...chatSelectSnapshot.options.map(child => child.cloneNode(true)));
        if ([...sel.options].some(o => o.value === chatSelectSnapshot.value)) sel.value = chatSelectSnapshot.value;
      }
      chatSelectSnapshot = null;
    }
    const settingsDialog = createModalDialog(settingsModal, {
      initialFocus: () => settingsModal.querySelector('input[name="runtimeMode"]:checked') || $('settingsCloseBtn'),
      onClose: () => {
        settingsFetchSeq++;
        restoreChatEffectiveUI();
        uiHost.backFrom('btnOpenSettings');
      }
    });
    function openSettings() {
      settingsFetchSeq++;
      snapshotChatModelSelect();
      messageAccess.render();
      settingsDialog.open();
      $('settingsStatusText').textContent = '';
      run(loadSettings);
    }
    function closeSettings() {
      closeRouteCredPanel();
      closeRouteEditor();
      settingsDialog.close();
    }
    async function fetchUpstreamModels() {
      const payload = {
        providerType: $('cfgProviderType').value,
        baseUrl: $('cfgBaseUrl').value.trim(),
        apiKey: $('cfgApiKey').value.trim()
      };
      if (!payload.baseUrl) {
        $('settingsStatusText').textContent = '拉取模型列表失败：请先填写接口地址';
        return;
      }
      const reqSeq = ++settingsFetchSeq;
      $('settingsStatusText').textContent = '正在拉取模型列表…';
      let res = null;
      try {
        res = await trustedRouteApi('settings/models', payload, 'POST');
      } catch (err) {
        if (reqSeq !== settingsFetchSeq) return;
        // Keep the failure explicit and never fall back to cached Pi lists or saved models.
        $('settingsStatusText').textContent = `拉取模型列表失败：${formatRouteApiError(err, err.message || '请求失败')}`;
        return;
      }
      if (reqSeq !== settingsFetchSeq) return;
      const models = Array.isArray(res?.models) ? res.models.filter(Boolean) : [];
      if (!models.length) {
        $('settingsStatusText').textContent = '拉取模型列表失败：当前上游未返回可用模型';
        return;
      }
      // The live probe list is authoritative for the unsaved settings draft only:
      // never mutate the active chat model select, Pi groups or saved models.
      settingsDraftModelsSource = 'upstream';
      populateModelSelects(models, null, null, true, 'draft');
      $('settingsStatusText').textContent = `已拉取 ${models.length} 个模型`;
    }
    async function saveSettingsForm() {
      const saveSeq = ++settingsFetchSeq;
      const multiRoute = isMultiRouteMode(routesState);
      const currentModels = [...$('cfgDefaultModel').options].map(o => o.value);
      const nextProviderType = multiRoute ? (settings?.providerType || 'openai') : $('cfgProviderType').value;
      const nextBaseUrl = multiRoute ? (settings?.baseUrl || '') : $('cfgBaseUrl').value.trim();
      const nextDefaultModel = multiRoute ? (settings?.defaultModel || '') : $('cfgDefaultModel').value;
      const modelOrEndpointChanged = !multiRoute && (
        nextProviderType !== (settings?.providerType || 'openai') ||
        nextBaseUrl !== (settings?.baseUrl || '') ||
        nextDefaultModel !== (settings?.defaultModel || '')
      );
      const payload = {
        runtimeMode: selectedRuntimeMode || effectiveRuntimeMode || 'direct',
        runtimeSource: $('cfgRuntimeSource')?.value || 'auto',
        runtimePolicyVersion: 1,
        providerType: nextProviderType,
        baseUrl: nextBaseUrl,
        apiKey: multiRoute ? '' : $('cfgApiKey').value.trim(),
        defaultModel: nextDefaultModel,
        models: multiRoute ? (settings?.models || []) : currentModels,
        modelsSource: multiRoute ? (settings?.modelsSource || '') : settingsDraftModelsSource,
        temperature: Number($('cfgTemperature').value) || 0.85,
        userName: $('cfgUserName').value.trim() || 'Player',
        thinkingLevel: $('cfgThinkingLevel')?.value || '',
        userPersona: $('cfgUserPersona').value,
        activePresetName: $('cfgPresetSelect').value,
        stylePrompt: $('cfgStylePrompt').value,
        enableZhuyinCodec: $('cfgZhuyinCodec').checked,
        cardScriptPolicy: $('cfgCardScriptPolicy')?.value === 'trusted' ? 'trusted' : 'sandboxed',
        magicContextEnabled: settings?.magicContextEnabled ?? true,
        idleRollupEnabled: settings?.idleRollupEnabled === true,
        hotWindowTurns: settings?.hotWindowTurns || 30,
        rollupChunkTurns: settings?.rollupChunkTurns || 20,
        summaryModel: settings?.summaryModel || '',
        contextWindow: modelOrEndpointChanged ? 0 : (Number.isInteger(settings?.contextWindow) ? settings.contextWindow : 0),
        contextRetry: modelOrEndpointChanged ? false : settings?.contextRetry === true
      };
      // Revoke scheduled actions immediately, including re-enable before 400ms.
      if (!isTrustedBridgePolicy(payload)) {
        messageAccess.drop(true);
        ++policyRevision;
        clearTimeout(autoTriggerTimer);
        if (settings) settings.cardScriptPolicy = 'sandboxed';
      }
      const res = await api('settings', payload);
      if (saveSeq !== settingsFetchSeq) return;
      settings = res.settings;
      renderMemoryPanel();
      thinkingOverride = undefined;
      chatThinking.value = settings.thinkingLevel || '';
      effectiveRuntimeMode = res.effectiveRuntimeMode || payload.runtimeMode;
      selectedRuntimeMode = effectiveRuntimeMode;
      settingsDraftModelsSource = settings.modelsSource || '';
      chatSelectSnapshot = null;
      if (res.pi) piStatus = res.pi;
      if (res.piModelsConfig) piModelsConfig = res.piModelsConfig;
      if (effectiveRuntimeMode === 'pi_rpc') {
        await syncPiModelsNow(true, 'both', saveSeq);
        if (saveSeq !== settingsFetchSeq) return;
        if (res.piModelsConfig) piModelsConfig = res.piModelsConfig;
        await loadRoutesState(saveSeq, { fetchCatalog: false });
      } else {
        await loadRoutesState(saveSeq);
      }
      if (saveSeq !== settingsFetchSeq) return;
      if (!routesState.routes.length) {
        populateModelSelects(settings.models, settings.defaultModel);
      }
      syncPiRuntimeUI();
      refreshActiveTurnRegexRendering();
      if (res.piModelsNotice) {
        $('settingsStatusText').textContent = res.piModelsNotice;
        return;
      }
      $('settingsStatusText').textContent = '设置已保存';
      setTimeout(closeSettings, 350);
    }
    async function uploadPresets(fileList) {
      if (!fileList?.length) return;
      const fd = new FormData();
      for (const f of fileList) fd.append('files', f, f.name);
      const res = await fetch('/api/presets/upload', { method: 'POST', body: fd });
      const data = await res.json();
      if (!res.ok) throw new Error(data?.error || '预设导入失败');
      presets = data.presets || [];
      settings = data.settings || settings;
      renderPresetSelect(settings.activePresetName || '');
      $('cfgStylePrompt').value = settings.stylePrompt || '';
      $('cfgTemperature').value = settings.temperature ?? 0.85;
      refreshActiveTurnRegexRendering();
      $('settingsStatusText').textContent = `已导入并应用预设：${settings.activePresetName}`;
    }
    function awaitingReceipt(id) {
      const entry = pendingReceipts.get(id);
      return !!entry && (!abortCtrl || entry.owner !== abortCtrl);
    }
    function receiptStatus(row) {
      const counts = row.batches ? ` · 归档已占额 ${row.batches} 次，已保存 ${row.archived || 0} 批` : '';
      return (row.status === 'committed' ? '连接中断，已补读提交结果' : '连接中断，剧情未提交，未重发') + counts;
    }
    async function refreshReceiptHistory(id, current) {
      const data = await api(`sessions/detail?id=${encodeURIComponent(id)}`).catch(() => null);
      if (!current() || !data?.turns) return;
      active = data.session;
      turns = data.turns;
      sessionChapters = data.chapters || [];
      try { currVars = objectJSON(active.varsJson); } catch {}
      resetMessageWindow({stickToBottom:messageVirtual.stickToBottom});
      syncWorld();
      diff(); syncCanvasVars();
      markPanelsDirty();
      refreshVisibleDirtyPanels();
    }
    // GET-only. A slow response or an outage is never evidence of rollback.
    async function readInterruptedRun(sessionId, runId, current) {
      let after = 0, delay = 0;
      while (current()) {
        if (delay) await new Promise(resolve => setTimeout(resolve, delay));
        if (!current()) break;
        delay = Math.min(5000, delay ? 2 * delay : 150);
        const query = new URLSearchParams({sessionId, runId, after});
        const timeout = new AbortController();
        const timer = setTimeout(() => timeout.abort(), 4000);
        try {
          const res = await fetch(`/api/turn/transactions?${query}`, {cache:'no-store', signal:timeout.signal});
          if (!res.ok) continue;
          const row = (await res.json()).transactions?.[0];
          if (!current() || row?.runId !== runId || !Number.isSafeInteger(row.seq) || row.seq <= after) continue;
          if (row.status === 'revoked' || (row.status === 'committed' && row.turnId > 0)) return row;
          if (row.status !== 'staging') continue;
          after = row.seq;
          if (row.batches) reportStatus(`正在核对归档：已占额 ${row.batches} 次，已保存 ${row.archived || 0} 批`);
        } catch { /* Back off while the service is unavailable. */ }
        finally { clearTimeout(timer); }
      }
      return null;
    }

    function clearStreamErrorNotice() {
      ephemeralStreamError = null;
      const box = $('streamErrorNotice');
      if (box) {
        box.replaceChildren();
        box.hidden = true;
      }
    }

    function renderStreamErrorNotice() {
      const box = $('streamErrorNotice');
      if (!box) return;
      if (!ephemeralStreamError || ephemeralStreamError.sessionId !== active?.id) {
        box.replaceChildren();
        box.hidden = true;
        return;
      }
      const errState = ephemeralStreamError;
      box.replaceChildren();
      const card = node('article', 'msg-row msg-assistant msg-stream-error');
      card.dataset.ephemeralError = 'true';
      const meta = node('div', 'msg-meta', `${detail?.summary?.name || '助手'} · 生成失败（未保存）`);
      const body = node('div', 'msg-stream-error-body', errState.message || '请求失败');
      const actions = node('div', 'msg-actions');
      const retryBtn = node('button', 'btn-stream-retry', '重试');
      retryBtn.type = 'button';
      retryBtn.addEventListener('click', (e) => run(async () => {
        if (sending || awaitingReceipt(active?.id)) return;
        const p = errState.retry;
        if (!p || !active || active.id !== p.sessionId) {
          clearStreamErrorNotice();
          return;
        }
        await send(p.content, p.fromComposer, p.regenerate, p.triggerExisting, Boolean(e?.isTrusted), { retrySnapshot: p });
      }));
      const dismissBtn = node('button', 'btn-stream-dismiss', '关闭');
      dismissBtn.type = 'button';
      dismissBtn.addEventListener('click', () => clearStreamErrorNotice());
      actions.append(retryBtn);
      if (['stale_selection', 'capability_unsupported', 'credential_missing', 'credential_revoked', 'no_active_route', 'route_not_found', 'model_not_found', 'projection_sync_pending'].includes(errState.code)) {
        const cfgBtn = node('button', 'btn-stream-dismiss', '打开线路设置');
        cfgBtn.type = 'button';
        cfgBtn.addEventListener('click', () => openSettings());
        actions.append(cfgBtn);
      }
      actions.append(dismissBtn);
      card.append(meta, body, actions);
      box.append(card);
      box.hidden = false;
      bottom();
    }

    async function send(content, fromComposer = false, regenerate = false, triggerExisting = false, trustedSubmit = false, opts = null) {
      if (awaitingReceipt(active?.id)) return;
      if (sending) {
        if (!triggerExisting) abortCtrl?.abort();
        return;
      }
      let retrySnap = opts?.retrySnapshot || null;
      const isRetry = !!retrySnap;
      let text, attachedImages, effectiveFromComposer, effectiveRegenerate, effectiveTriggerExisting, effectiveModel, effectiveThinkingLevel, effectiveBridgeAuth, resolvedCatchupScope;
      let effectiveReuseTurnId = 0, effectiveReuseTurnVersion = '', effectivePersistedTurn = null;
      let effectivePreSendTail = null, effectiveStrictView = false, effectivePresent = undefined;
      if (isRetry) {
        if (retrySnap.persistence === 'unknown') {
          if (!active || active.id !== retrySnap.sessionId) {
            clearStreamErrorNotice();
            return;
          }
          const checkId = active.id, checkToken = generation;
          const refreshedBeforeRetry = await api(`sessions/detail?id=${encodeURIComponent(checkId)}`);
          if (!active || active.id !== checkId || generation !== checkToken) return;
          if (refreshedBeforeRetry?.turns) turns = refreshedBeforeRetry.turns;
          if (Array.isArray(refreshedBeforeRetry?.chapters)) sessionChapters = refreshedBeforeRetry.chapters;
          const rec = reconcileUnknownRetrySnapshot(retrySnap, turns);
          if (!rec.ok) {
            clearStreamErrorNotice();
            resetMessageWindow({ stickToBottom: messageVirtual.stickToBottom, keepMeasurements: true });
            reportError(new Error('待重试的消息已变更、已删除或已有新楼层，无法继续重试'));
            return;
          }
          retrySnap = rec.snapshot;
        }
        const resolved = resolveRetryExecution(retrySnap, {
          activeSessionId: active?.id || '',
          turns,
          policyRevision,
          settings,
          eventTrusted: Boolean(trustedSubmit),
          liveCatchupScope: catchup.scope(),
          turnView: strictView.resolveTurnView(active?.id || ''),
          operatorAvailable: isOperatorAvailable()
        });
        if (!resolved.ok) {
          clearStreamErrorNotice();
          if (resolved.reason === 'bridge_auth_revoked') {
            reportError(new Error('卡片脚本发送权限已被撤回，无法重试该请求'));
          } else if (resolved.reason === 'turn_stale') {
            reportError(new Error('待重试的消息已变更、已删除或已有新楼层，无法继续重试'));
          } else if (resolved.reason === 'operator_unavailable') {
            reportError(new Error('桌面操作员权限已失效，严格视角本次未发送'));
          } else if (resolved.reason === 'strict_view_changed') {
            reportError(new Error('当前会话视角已变更，本次未发送，请核对后再试'));
          }
          return;
        }
        text = resolved.content;
        attachedImages = resolved.images;
        effectiveReuseTurnId = resolved.reuseTurnId || 0;
        effectiveReuseTurnVersion = resolved.reuseTurnVersion || '';
        effectivePersistedTurn = resolved.persistedTurn || null;
        effectivePreSendTail = resolved.preSendTail || captureTailState(turns);
        effectiveFromComposer = resolved.fromComposer;
        effectiveRegenerate = resolved.regenerate;
        effectiveTriggerExisting = resolved.triggerExisting;
        effectiveModel = resolved.model;
        effectiveThinkingLevel = resolved.thinkingLevel;
        effectiveBridgeAuth = resolved.bridgeAuth;
        effectiveStrictView = Boolean(resolved.strictView);
        effectivePresent = resolved.present;
        resolvedCatchupScope = resolved.catchupScope;
      } else {
        effectiveFromComposer = Boolean(fromComposer);
        effectiveRegenerate = Boolean(regenerate);
        effectiveTriggerExisting = Boolean(triggerExisting);
        text = String(content ?? '').trim();
        attachedImages = (effectiveFromComposer && !effectiveRegenerate && !effectiveTriggerExisting)
          ? cloneImmutableImages(pendingImages)
          : cloneImmutableImages([]);
        effectivePreSendTail = captureTailState(turns);
        effectiveModel = $('modelSelect').value || settings?.defaultModel || '';
        effectiveThinkingLevel = thinkingOverride;
        effectiveBridgeAuth = opts?.bridgeAuth || null;
        effectiveStrictView = Boolean(opts?.strictView);
        effectivePresent = Array.isArray(opts?.present) ? opts.present.map(x => String(x)) : undefined;
        resolvedCatchupScope = (Boolean(trustedSubmit) && effectiveFromComposer && effectiveModel === settings?.defaultModel && catchup.scope()) || '';
      }
      if ((!text && !attachedImages.length && !effectiveRegenerate && !effectiveTriggerExisting && !(effectiveReuseTurnId > 0)) || !active || activeGeneration !== generation) return;
      clearStreamErrorNotice();

      const id = active.id;
      const token = generation;
      const controller = new AbortController();
      abortCtrl = controller;
      sending = true;
      publish('chat.started');
      const current = () => abortCtrl === controller && generation === token && active?.id === id;
      // Auto-sync unapplied scratch prompt edits before dispatching turn (even if drawer was collapsed)
      if ($('scratchPromptInput') && ($('scratchPromptInput').value || '').trim() !== String(active.scratchPrompt || '').trim()) {
        try { await saveScratchPrompt(true); }
        catch (err) {
          if (current()) { sending = false; abortCtrl = null; chrome(); }
          throw err;
        }
      }
      if (!current()) return;
      prevVars = structuredClone(currVars);
      const model = effectiveModel;
      chrome();
      $('cacheStatusBadge').textContent = '思考与生成中…';

      // Keep an optimistic user turn in the same virtualized history model so its
      // scroll position and floor number are stable while the stream starts.
      let optimisticTurn = null;
      const existingTurnIds = new Set(turns.map(t => t.id));
      let userTurnState = (effectiveRegenerate || effectiveTriggerExisting)
        ? 'not_needed'
        : (effectiveReuseTurnId > 0 ? 'persisted' : 'unknown');
      let persistedUserTurn = effectiveReuseTurnId > 0 ? effectivePersistedTurn : null;
      if (!effectiveRegenerate && !effectiveTriggerExisting && !(effectiveReuseTurnId > 0) && (text || attachedImages.length)) {
        optimisticTurn = { id: `pending-${Date.now()}`, role: 'user', content: text, images: attachedImages.map(im => ({ ...im })), __pending: true };
        turns.push(optimisticTurn);
        rebuildMessagePrefix();
        renderMessageWindow(true);
        bottom();
      }
      if (!isRetry && effectiveFromComposer) {
        if ($('composerInput').value === content) $('composerInput').value = '';
        if (attachedImages.length) {
          pendingImages = [];
          renderPendingImages();
        }
      }

      let assistRow = null, traceSlot = null, proseNode = null;
      let runId = '', terminalError = false, interrupted = null;
      let streamedRaw = '', pendingText = '', rafPending = 0, flushTimer = 0, lastFlushAt = 0, completed = false;
      const ensureAssistantRow = () => {
        if (assistRow || !current()) return;
        assistRow = node('article', 'msg-row msg-assistant');
        traceSlot = node('div', 'msg-traces');
        traceSlot.hidden = true;
        proseNode = node('div', 'msg-prose stream-preview', '');
        assistRow.append(node('div', 'msg-meta', detail?.summary.name || '角色'), traceSlot, proseNode);
        assistRow.dataset.virtualIndex = String(turns.length);
        assistRow.style.top = `${messageVirtual.prefix[turns.length] || 0}px`;
        activeStreamRow = assistRow;
        $('messageList').append(assistRow);
        messageVirtual.observer?.observe(assistRow);
        messageVirtual.updateExtent();
        if (messageVirtual.stickToBottom) bottom();
      };
      const flushProse = () => {
        rafPending = 0;
        flushTimer = 0;
        if (!proseNode || !current() || completed || !pendingText) return;
        lastFlushAt = performance.now();
        // Append inert text only; mount HTML panels from the saved turn, once.
        proseNode.append(document.createTextNode(pendingText));
        pendingText = '';
        messageVirtual.scheduleExtentUpdate({ stickToBottom: true });
      };
      const scheduleStreamFlush = () => {
        if (rafPending || flushTimer) return;
        const delay = Math.max(0, 64 - (performance.now() - lastFlushAt));
        if (delay) {
          flushTimer = setTimeout(() => {
            flushTimer = 0;
            rafPending = requestAnimationFrame(flushProse);
          }, delay);
        } else {
          rafPending = requestAnimationFrame(flushProse);
        }
      };

      try {
        const canOperateNow = isOperatorAvailable();
        const turnView = strictView.resolveTurnView(id);
        const useStrictView = Boolean(effectiveStrictView || turnView.strictView);
        if (!turnView.ok || !current() || (useStrictView && !canOperateNow) || (effectiveStrictView && !turnView.strictView)) {
          if (userTurnState === 'unknown') userTurnState = 'not_persisted';
          effectiveStrictView = Boolean(useStrictView || turnView.reason === 'operator_unavailable');
          effectivePresent = undefined;
          throw new Error(
            turnView.reason === 'operator_unavailable' || (useStrictView && !canOperateNow)
              ? '桌面操作员权限已失效，严格视角本次未发送'
              : '当前会话视角已变更，本次未发送，请核对后再试'
          );
        }
        const usePresent = useStrictView ? [...turnView.present] : undefined;
        effectiveStrictView = useStrictView;
        effectivePresent = usePresent;
        const body = {
            sessionId: id,
            content: (effectiveRegenerate || effectiveTriggerExisting || effectiveReuseTurnId > 0) ? '' : text,
            model,
            thinkingLevel: effectiveThinkingLevel,
            regenerate: effectiveRegenerate,
            images: (effectiveReuseTurnId > 0)
              ? []
              : attachedImages.map(im => ({ dataUrl: im.dataUrl, mimeType: im.mimeType, name: im.name }))
        };
        if (routesState?.activeSelection?.routeId) {
          body.routeId = routesState.activeSelection.routeId;
          if (routesState.configVersion > 0) body.configVersion = routesState.configVersion;
        }
        lastTurnCompatNote = '';
        renderComposerRouteMeta();
        if (effectiveReuseTurnId > 0) {
          body.reuseTurnId = effectiveReuseTurnId;
          if (effectiveReuseTurnVersion) body.reuseTurnVersion = effectiveReuseTurnVersion;
        }
        if (useStrictView) {
          body.strictView = true;
          body.present = usePresent;
        }
        const scope = resolvedCatchupScope;
        const useOperatorStream = canOperateNow && Boolean(scope || useStrictView);
        const res = useOperatorStream
          ? await archiveChannel.stream(scope ? { ...body, catchupScope: scope } : body, controller.signal)
          : await fetch('/api/chat/stream', {method:'POST', credentials:'same-origin', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body), signal:controller.signal});
        if (!res.ok) {
          if (userTurnState === 'unknown') userTurnState = 'not_persisted';
          throw await parseApiError(res, 'chat/stream');
        }

        const reader = res.body.getReader();
        const dec = new TextDecoder();
        let buf = '';
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          let sep;
          while ((sep = buf.indexOf('\n\n')) !== -1) {
            const block = buf.slice(0, sep).trim();
            buf = buf.slice(sep + 2);
            if (!block.startsWith('data:')) continue;
            const raw = block.slice(5).trim();
            if (!raw || raw === '[DONE]') continue;
            let ev;
            try { ev = JSON.parse(raw); } catch { continue; }
            if (!current()) return;

            if (ev.type === 'done' || ev.type === 'error') pendingReceipts.delete(id);
            if (ev.type === 'run_started') {
              runId = typeof ev.runId === 'string' ? ev.runId : '';
              if (runId) pendingReceipts.set(id, {runId, owner:controller});
              if (ev.turnRoute) {
                lastTurnRoute = ev.turnRoute;
                renderComposerRouteMeta();
              }
            } else if (ev.type === 'user_turn' && ev.turn) {
              userTurnState = 'persisted';
              persistedUserTurn = {
                id: Number(ev.turn.id) || 0,
                version: computeTurnVersion(ev.turn)
              };
              const pendingIdx = turns.findIndex(t => t.__pending);
              if (pendingIdx >= 0) {
                const pending = turns[pendingIdx];
                messageHeights.delete(String(pending.id));
                const pendingRow = messageRows.get(pendingIdx);
                if (pendingRow) disposeMessageRow(pendingIdx, pendingRow);
                turns[pendingIdx] = ev.turn;
                optimisticTurn = null;
                rebuildMessagePrefix();
                renderMessageWindow(true);
              } else if (!turns.some(t => t.id === ev.turn.id)) {
                turns.push(ev.turn);
                rebuildMessagePrefix();
                renderMessageWindow(true);
              }
              ensureAssistantRow();
            } else if (ev.type === 'extension_ui' && ev.extensionUI) {
              const ui = ev.extensionUI;
              if (ui.method === 'notify') {
                showToast(ui.message || '');
              } else if (ui.method === 'select' || ui.method === 'confirm' || ui.method === 'input' || ui.method === 'editor') {
                (async () => {
                  const body = { id: ui.id, sessionId: id };
                  const title = ui.title || '';
                  const message = ui.message || '';
                  try {
                    if (ui.method === 'confirm') {
                      const ans = await promptDialog.confirm({
                        title: title || '确认操作',
                        message: message || '请确认是否继续？'
                      });
                      if (ans.cancelled) body.cancelled = true;
                      else body.confirmed = !!ans.confirmed;
                    } else if (ui.method === 'select') {
                      const options = Array.isArray(ui.options) ? ui.options : [];
                      const ans = await promptDialog.select({
                        title: title || '请选择',
                        message,
                        options,
                        defaultValue: options[0] || ''
                      });
                      if (ans.cancelled || ans.value === null || !options.includes(ans.value)) body.cancelled = true;
                      else body.value = ans.value;
                    } else if (ui.method === 'input') {
                      const ans = await promptDialog.input({
                        title: title || '请输入',
                        message,
                        placeholder: ui.placeholder || '',
                        defaultValue: ui.prefill || ''
                      });
                      if (ans.cancelled || ans.value === null) body.cancelled = true;
                      else body.value = ans.value;
                    } else {
                      const ans = await promptDialog.editor({
                        title: title || '编辑内容',
                        message,
                        prefill: ui.prefill || '',
                        placeholder: ui.placeholder || ''
                      });
                      if (ans.cancelled || ans.value === null) body.cancelled = true;
                      else body.value = ans.value;
                    }
                  } catch (_) {
                    body.cancelled = true;
                  }
                  try {
                    const resp = await fetch('/api/pi/extension-ui-response', {
                      method: 'POST',
                      credentials: 'same-origin',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify(body)
                    });
                    if (!resp.ok) {
                      reportError(await parseApiError(resp, 'pi/extension-ui-response'));
                    }
                  } catch (netErr) {
                    reportError(netErr);
                  }
                })();
              }
            } else if (ev.type === 'tool_trace' || ev.type === 'context_budget') {
              ensureAssistantRow();
              appendTraceEntry(traceSlot, ev.toolTitle || ev.toolName, ev.toolDetail || '');
              if (ev.toolName === 'protocol_param_compat') {
                lastTurnCompatNote = String(ev.toolDetail || ev.toolTitle || '部分预设参数已映射或忽略').slice(0, 140);
                renderComposerRouteMeta();
              }
              messageVirtual.scheduleExtentUpdate({ stickToBottom: true });
            } else if (ev.type === 'vars_updated' && ev.varsJson) {
              active.varsJson = ev.varsJson;
              prevVars = currVars;
              try { currVars = objectJSON(ev.varsJson); } catch {}
              diff();
            } else if (ev.type === 'chapter_rollup' && ev.chapter) {
              const existC = sessionChapters.findIndex(c => c.id === ev.chapter.id);
              if (existC !== -1) sessionChapters[existC] = ev.chapter;
              else sessionChapters.push(ev.chapter);
              renderMemoryPanel();
              markPanelsDirty({ memory: false, usage: true, diff: false });
              refreshVisibleDirtyPanels();
              showToast(`📖 已自动冰封归档第 ${ev.chapter.chapterIndex} 章：「${ev.chapter.title}」`);
            } else if (ev.type === 'reset') {
              if (flushTimer) clearTimeout(flushTimer);
              if (rafPending) cancelAnimationFrame(rafPending);
              rafPending = flushTimer = 0;
              streamedRaw = typeof ev.delta === 'string' ? ev.delta : '';
              pendingText = '';
              if (streamedRaw && !proseNode) ensureAssistantRow();
              if (proseNode) proseNode.textContent = streamedRaw;
              messageVirtual.scheduleExtentUpdate({ stickToBottom: true });
            } else if (ev.type === 'delta' && ev.delta) {
              ensureAssistantRow();
              streamedRaw += ev.delta;
              pendingText += ev.delta;
              publish('chat.streaming');
              scheduleStreamFlush();
            } else if (ev.type === 'usage' && ev.promptTokens) {
              const k = (ev.promptTokens / 1000).toFixed(1);
              $('cacheStatusBadge').textContent = ev.cachedTokens > 0
                ? `缓存 ${ev.cacheRatio.toFixed(1)}% (${k}k)`
                : `输入 ${k}k tokens`;
            } else if (ev.type === 'done' && !ev.turn) {
              // Pi synchronous commands have no assistant row.
              completed = true;
              if (ev.turnRoute) {
                lastTurnRoute = ev.turnRoute;
                renderComposerRouteMeta();
              }
              markPanelsDirty({ memory: false, usage: true, diff: false });
              refreshVisibleDirtyPanels();
              reportStatus('命令已完成');
            } else if (ev.type === 'done' && ev.turn) {
              if (ev.turnRoute) {
                lastTurnRoute = ev.turnRoute;
                renderComposerRouteMeta();
              }
              if (flushTimer) clearTimeout(flushTimer);
              if (rafPending) cancelAnimationFrame(rafPending);
              rafPending = flushTimer = 0;
              completed = true;
              pendingText = '';
              if (assistRow) {
                messageVirtual.observer?.unobserve(assistRow);
                assistRow.remove();
              }
              assistRow = null;
              activeStreamRow = null;
              const prevArtifact = artifact && { key: artifact.key, html: artifact.html };
              const wasInline = inline;
              const existIdx = turns.findIndex(x => x.id === ev.turn.id);
              if (existIdx !== -1) turns[existIdx] = ev.turn;
              else turns.push(ev.turn);
              // Only reconcile via full sessions/detail if an unsynced optimistic user turn remains.
              if (optimisticTurn || turns.some(t => t.__pending)) {
                const refreshed = await api(`sessions/detail?id=${encodeURIComponent(id)}`).catch(() => null);
                if (!current()) return;
                if (refreshed?.turns) {
                  turns = refreshed.turns;
                  optimisticTurn = null;
                }
                if (Array.isArray(refreshed?.chapters)) sessionChapters = refreshed.chapters;
              }
              syncMessageWindow({ stickToBottom: messageVirtual.stickToBottom, preferNewest: true });
              if (!artifact || wasInline || artifact.key !== prevArtifact?.key || artifact.html !== prevArtifact?.html) canvas(!!artifact);
              else { renderCanvasTabs(); syncCanvasVars(); }
              const host = $('scriptHostFrame');
              if (host?.contentWindow) {
                try { host.contentWindow.postMessage({ type: 'pi-tavern-event', eventName: 'message_received', args: [turns.length - 1] }, '*'); } catch {}
              }
              publish('chat.committed');
              active.updatedAt = ev.turn.createdAt || Date.now();
              upsert(active);
              renderMemoryPanel();
              markPanelsDirty();
              refreshVisibleDirtyPanels();
              tree();
              if (messageVirtual.stickToBottom) messageVirtual.scheduleExtentUpdate({ stickToBottom: true });
              if ($('cacheStatusBadge').textContent.startsWith('思考')) $('cacheStatusBadge').textContent = '已完成';
            } else if (ev.type === 'error') {
              terminalError = true;
              const rawErr = String(ev.error || '');
              let evCode = String(ev.code || '').trim();
              if (!evCode && (rawErr.includes('projection_sync_pending') || rawErr.includes('config_out_of_sync'))) {
                evCode = 'projection_sync_pending';
              }
              if (evCode) {
                throw new ApiError(rawErr || '生成中断', {
                  status: evCode === 'retry_turn_stale' ? 409 : 0,
                  code: evCode
                });
              }
              throw new Error(rawErr || '生成中断');
            }
          }
        }
        if (current() && !completed) throw new Error('生成连接提前结束');
      } catch (err) {
        if (!current()) return;
        if (!completed && !terminalError && runId) {
          pendingReceipts.set(id, {runId, owner:null});
          chrome();
          reportStatus('连接中断，正在核对存档…');
          interrupted = await readInterruptedRun(id, runId, current);
          if (!current()) return;
          pendingReceipts.delete(id);
        }
        if (controller.signal.aborted || err.name === 'AbortError') {
          $('cacheStatusBadge').textContent = '已手动停止';
        } else if (terminalError || !runId || completed) {
          if ($('cacheStatusBadge').textContent.startsWith('思考')) {
            $('cacheStatusBadge').textContent = active?.ephemeral ? '临时无痕 · 已就绪' : '已就绪';
          }
          const errCode = err instanceof ApiError ? err.code : '';
          const friendlyMsg = errCode ? formatRouteApiError(err, err.message || '请求失败') : (err.message || '请求失败');
          if (errCode === 'stale_selection') {
            loadRoutesState().catch(() => {});
          }
          reportError(errCode ? new ApiError(friendlyMsg, { status: err.status, route: err.route, code: errCode, data: err.data }) : err);
          const isStaleTurnConflict = err instanceof ApiError && err.status === 409 && err.code === 'retry_turn_stale';
          if (!streamedRaw && !completed && !isStaleTurnConflict) {
            ephemeralStreamError = {
              sessionId: id,
              code: errCode,
              message: friendlyMsg,
              retry: buildRetrySnapshot({
                sessionId: id,
                content: effectiveReuseTurnId > 0 ? (retrySnap?.content || '') : text,
                images: effectiveReuseTurnId > 0 ? (retrySnap?.images || []) : attachedImages,
                model,
                thinkingLevel: effectiveThinkingLevel,
                regenerate: effectiveRegenerate,
                triggerExisting: effectiveTriggerExisting,
                fromComposer: effectiveFromComposer,
                bridgeAuth: effectiveBridgeAuth,
                strictView: effectiveStrictView,
                present: effectivePresent,
                persistence: userTurnState,
                persistedTurn: persistedUserTurn,
                preSendTail: effectivePreSendTail
              })
            };
          }
        }
      } finally {
        if (flushTimer) clearTimeout(flushTimer);
        if (rafPending) cancelAnimationFrame(rafPending);
        rafPending = flushTimer = 0;
        if (!current()) return;
        if (optimisticTurn) {
          const pendingIdx = turns.indexOf(optimisticTurn);
          if (pendingIdx >= 0) {
            turns.splice(pendingIdx, 1);
            messageHeights.delete(String(optimisticTurn.id));
          }
        }
        if (activeStreamRow === assistRow && assistRow) {
          messageVirtual.observer?.unobserve(assistRow);
          assistRow.remove();
          activeStreamRow = null;
        }
        if (!completed) {
          // Reconcile against the stored history; never convert a failed preview to a saved turn.
          const refreshed = await api(`sessions/detail?id=${encodeURIComponent(id)}`).catch(() => null);
          if (!current()) return;
          if (refreshed?.turns) turns = refreshed.turns;
          if (Array.isArray(refreshed?.chapters)) sessionChapters = refreshed.chapters;
          if (interrupted?.status === 'committed') {
            const visible = refreshed?.turns?.some(t => t.id === interrupted.turnId && t.role === 'assistant');
            reportStatus(visible ? receiptStatus(interrupted) : '已提交，当前楼层待核对');
            publish('chat.committed');
            markPanelsDirty();
            refreshVisibleDirtyPanels();
          } else {
            if (interrupted?.status === 'revoked') reportStatus(receiptStatus(interrupted));
            publish('chat.aborted');
            markPanelsDirty({ memory: false, usage: true, diff: false });
            refreshVisibleDirtyPanels();
          }
          if (refreshed?.session) {
            active = refreshed.session;
            try { currVars = objectJSON(active.varsJson); } catch {}
            diff();
          }
          if (!isRetry && !persistedUserTurn && interrupted?.status !== 'committed' && !interrupted?.batches && refreshed?.turns && optimisticTurn && effectiveFromComposer && !$('composerInput').value && !pendingImages.length && !turns.some(t => t.role === 'user' && !existingTurnIds.has(t.id) && t.content === text)) {
            $('composerInput').value = text;
            if (attachedImages.length) {
              pendingImages = attachedImages.map(im => ({ ...im }));
              renderPendingImages();
            }
          }
          if (refreshed?.turns && ephemeralStreamError && ephemeralStreamError.sessionId === id && ephemeralStreamError.retry?.persistence === 'unknown') {
            const rec = reconcileUnknownRetrySnapshot(ephemeralStreamError.retry, refreshed.turns);
            if (rec.ok) {
              ephemeralStreamError = { ...ephemeralStreamError, retry: rec.snapshot };
            } else {
              clearStreamErrorNotice();
            }
          }
          resetMessageWindow({ stickToBottom: messageVirtual.stickToBottom, keepMeasurements: true });
          if (ephemeralStreamError && ephemeralStreamError.sessionId === id) {
            renderStreamErrorNotice();
          }
          if (inline) canvas();
          else { renderCanvasTabs(); syncCanvasVars(); }
        }
        sending = false;
        abortCtrl = null;
        if (messageAccess.enabled()) await messageAccess.bind();
        catchup.refresh();
        syncWorld();
        messageAccess.render();
        chrome();
      }
    }
    let autoTriggerTimer = 0, policyRevision = 0;
    const bridgeDenyNotice = new Set();
    const bridgeRateState = new Map();
    window.__ptBridgeAudit = window.__ptBridgeAudit || [];
    function bridgeRateAllow(bucket, limit = 8, windowMs = 60000) {
      const key = `${active?.id || ''}:${bucket}`;
      const now = Date.now();
      const list = (bridgeRateState.get(key) || []).filter(t => now - t < windowMs);
      if (list.length >= limit) { bridgeRateState.set(key, list); return false; }
      list.push(now); bridgeRateState.set(key, list);
      return true;
    }
    window.addEventListener('message', e => {
      const hostFrame = $('scriptHostFrame');
      const mainFrame = inline ? inlineFrame : dock;
      const sourceFrame = e.origin === 'null' && [mainFrame, hostFrame, ...inlineLiveFrames.values()]
        .find(f => frameIsCurrent(f) && f.contentWindow === e.source);
      if (!active || !sourceFrame) return;
      const d = e.data;
      const reqSessionId = active.id, reqGeneration = generation;
      const stillCurrent = () => active?.id === reqSessionId && generation === reqGeneration;
      const ack = result => {
        if (stillCurrent() && frameIsCurrent(sourceFrame) && d?.reqId && e.source) {
          try { e.source.postMessage({ type: 'pi-tavern-ack', reqId: d.reqId, result: result ?? true }, '*'); } catch {}
        }
      };
      if (typeof d?.type !== 'string' || !d.type.startsWith('pi-tavern-')) return;
      const type = auditType(d.type);
      const authorization = policyRevision;
      const bridgePolicy = isTrustedBridgePolicy(settings) ? 'trusted' : 'sandboxed';
      const frameRole = sourceFrame === hostFrame ? 'script-host' : (sourceFrame === dock ? 'canvas-frame' : 'inline-frame');
      const recordDeny = (capability, detail = '') => {
        const entry = { time: Date.now(), sessionId: reqSessionId, role: frameRole, type, capability, detail };
        window.__ptBridgeAudit.push(entry);
        if (window.__ptBridgeAudit.length > 300) window.__ptBridgeAudit.shift();
        console.warn('[pi-tavern] card-script sandbox blocked bridge action', entry);
        const noticeKey = `${reqSessionId}:${frameRole}:${capability}`;
        if (!bridgeDenyNotice.has(noticeKey)) {
          bridgeDenyNotice.add(noticeKey);
          showToast(`卡片脚本沙箱已拦截越权操作：${capability}`);
        }
      };
      const denyBridge = (capability, detail = '') => {
        recordDeny(capability, detail);
        ack({ ok: false, blocked: true, capability });
      };
      const tooLarge = (value, maxBytes, capability) => {
        try {
          if (JSON.stringify(value).length <= maxBytes) return false;
        } catch { return true; }
        denyBridge(capability, `payload>${maxBytes}`);
        return true;
      };
      if (d.type === 'pi-tavern-page-refresh') {
        if (sourceFrame === hostFrame) messageAccess.refresh(sourceFrame, d);
        return;
      }
      if (d.type === 'pi-tavern-page-write') {
        if (sourceFrame !== hostFrame || !messageAccess.enabled() || typeof d.reqId !== 'string' || d.reqId.length > 100 || !bridgeRateAllow('message.write', 60)) {
          denyBridge('message.write');
        } else {
          messageAccess.write(sourceFrame, d).then(ack, () => ack({ ok: false }));
        }
        return;
      }
      if (type === 'pi-tavern-slash' && d.cmd?.length > 20000) {
        denyBridge('chat.slash', 'cmd>20000');
        return;
      }
      const parsed = type === 'pi-tavern-slash' ? slashGeneration(d.cmd) : null;
      const llmCapability = bridgeLlmCapability(type, parsed);
      if (bridgePolicy === 'sandboxed' && frameRole === 'script-host' && llmCapability) {
        if (!bridgeRateAllow('llm', 8, 60000)) denyBridge('llm_rate_limit', type);
        else denyBridge(llmCapability, 'policy:sandboxed');
        return;
      }
      if (type === 'unknown' || !bridgeIngressAllowed(bridgePolicy, frameRole, type)) {
        denyBridge('bridge.' + type.replace(/^pi-tavern-/, ''), 'role:' + frameRole);
        return;
      }
      if (d?.type === 'pi-tavern-inline-height' && Number.isFinite(d.height)) {
        const f = d.frameKey ? inlineLiveFrames.get(d.frameKey) : inlineLiveFrames.get(d.blockIdx);
        if (f?.contentWindow === e.source) f.style.height = `${Math.max(32, Math.min(1400, d.height))}px`;
        return;
      }
      if (d?.type === 'pi-tavern-host-active') {
        if (sourceFrame === hostFrame) setScriptHostInteractive(!!d.active, hostFrame);
        return;
      }
      if (d?.type === 'pi-tavern-pointermove' && Number.isFinite(d.x) && Number.isFinite(d.y)) {
        if (sourceFrame !== hostFrame) {
          const rect = sourceFrame.getBoundingClientRect();
          const sx = sourceFrame.clientWidth ? rect.width / sourceFrame.clientWidth : 1;
          const sy = sourceFrame.clientHeight ? rect.height / sourceFrame.clientHeight : 1;
          hostProbeX = rect.left + d.x * sx;
          hostProbeY = rect.top + d.y * sy;
          if (!scriptHostActive && !hostProbeRaf) {
            hostProbeRaf = requestAnimationFrame(() => {
              hostProbeRaf = 0;
              probeScriptHostAt(hostProbeX, hostProbeY);
            });
          }
        }
        return;
      }
      if (d?.type === 'pi-tavern-toast' && d.message) {
        showToast(d.message);
        return;
      }
      if (d?.type === 'pi-tavern-script-buttons' && d.scriptId && Array.isArray(d.buttons)) {
        scriptButtonsMap.set(d.scriptId, d.buttons);
        renderScriptButtonsBar();
        return;
      }
      if (d?.type === 'pi-tavern-storage' && d.entries && typeof d.entries === 'object') {
        frameStorageMap.set(active.id, d.entries);
        return;
      }
      if (d?.type === 'pi-tavern-stop') {
        if (sending) abortCtrl?.abort();
        ack(true);
        return;
      }
      if (d?.type === 'pi-tavern-generate-raw' && d.opts) {
        if (tooLarge(d.opts, 500000, 'llm.generate_raw')) return;
        run(async () => {
          const res = await api('agent/generate-raw', {
            sessionId: reqSessionId,
            prompt: d.opts.prompt || d.opts.user_input || '',
            systemPrompt: d.opts.system_prompt || '',
            orderedPrompts: d.opts.ordered_prompts || null,
            injects: d.opts.injects || null,
            model: $('modelSelect')?.value || ''
          });
          ack(res?.text || '');
        });
        return;
      }
      if (d?.type === 'pi-tavern-send' && typeof d.text === 'string') {
        if (d.text.length > 50000) { denyBridge('chat.send', 'text>50000'); return; }
        clearTimeout(autoTriggerTimer);
        ack(true);
        run(() => stillCurrent() && send(d.text, false, false, false, false, { bridgeAuth: { frameRole, type, capability: llmCapability || 'llm.send', authorization } }));
        return;
      }
      if (d?.type === 'pi-tavern-relay-event' && typeof d.eventName === 'string') {
        const payload = { type: 'pi-tavern-event', eventName: d.eventName, args: Array.isArray(d.args) ? d.args : [] };
        for (const f of [inlineFrame, dock, $('scriptHostFrame'), ...inlineLiveFrames.values()]) {
          const win = f?.contentWindow;
          if (!frameIsCurrent(f) || !win || win === e.source) continue;
          if (f.id !== 'scriptHostFrame' && f.hidden) continue;
          try { win.postMessage(payload, '*'); } catch {}
        }
        return;
      }
      if (d?.type === 'pi-tavern-vars' && d.vars && typeof d.vars === 'object') {
        const varsLimit = frameRole === 'script-host' ? 2000000 : 512000;
        if (tooLarge(d.vars, varsLimit, 'vars.write')) return;
        const varsSource = frameRole === 'script-host' ? 'card_script' : (frameRole === 'canvas-frame' ? 'canvas_script' : 'inline_widget');
        run(async () => {
          try { ack(await persistVariables(d.vars, varsSource, sourceFrame) ? d.vars : false); }
          catch (err) { ack(false); throw err; }
        });
        return;
      }
      if (d?.type === 'pi-tavern-create-msgs' && Array.isArray(d.msgs)) {
        if (d.msgs.length > 100 || tooLarge(d.msgs, 2000000, 'chat.create')) return;
        run(async () => {
          let addedUser = false;
          let addedCount = 0;
          for (const m of d.msgs) {
            const role = m?.role === 'assistant' || m?.role === 'system' ? m.role : 'user';
            const content = String(m?.message ?? m?.mes ?? m?.content ?? '').trim();
            if (!content) continue;
            if (!stillCurrent()) return;
            const res = await api('sessions/turn', { sessionId: reqSessionId, role, content });
            if (!stillCurrent()) return;
            if (res?.turn) {
              turns.push(res.turn);
              addedCount++;
              if (role === 'user') addedUser = true;
            }
          }
          if (!stillCurrent()) return;
          if (addedCount > 0) {
            syncMessageWindow({ stickToBottom: true, preferNewest: true });
            renderCanvasTabs();
            bottom();
          }
          syncCanvasVars();
          ack(true);
          if (addedUser) {
            clearTimeout(autoTriggerTimer);
            if (bridgePolicy !== 'trusted' || authorization !== policyRevision || !isTrustedBridgePolicy(settings)) {
              recordDeny('llm.implicit_trigger', 'policy:sandboxed');
            } else if (!frameIsCurrent(sourceFrame)) {
              recordDeny('llm.implicit_trigger', 'stale-frame');
            } else {
              autoTriggerTimer = setTimeout(() => {
                if (authorization !== policyRevision || !isTrustedBridgePolicy(settings)) {
                  recordDeny('llm.implicit_trigger', 'policy:sandboxed');
                  return;
                }
                if (!stillCurrent() || !frameIsCurrent(sourceFrame)) return;
                if (!sending) run(() => stillCurrent() && send('', false, false, true, false, { bridgeAuth: { frameRole, type: 'pi-tavern-trigger', capability: 'llm.implicit_trigger', authorization } }));
              }, 400);
            }
          }
        });
        return;
      }
      if (d?.type === 'pi-tavern-worldbook-update' && Array.isArray(d.entries)) {
        if (d.entries.length > 500 || tooLarge(d.entries, 4000000, 'worldbook.update')) return;
        run(async () => {
          const eff = getEffectiveLoreEntries();
          const byKey = new Map(eff.map(e => [e._key, e]));
          const byUid = new Map();
          eff.forEach(e => byUid.set(String(e.uid), e));
          const nextMap = JSON.parse(JSON.stringify(loreOverrides || {}));
          for (const up of d.entries) {
            let cur = up?._key ? byKey.get(up._key) : null;
            if (!cur && up?.uid !== undefined && up?.uid !== null) cur = byUid.get(String(up.uid));
            if (!cur && up?.comment !== undefined) cur = eff.find(e => (e.comment || '') === String(up.comment));
            if (!cur) continue;
            const ov = { ...(nextMap[cur._key] || {}) };
            const enabled = typeof up.enabled === 'boolean' ? up.enabled : !(up.disable === true);
            const desired = enabled ? (up.constant ? 'const' : 'key') : 'off';
            if (desired !== cur._origMode) ov.mode = desired; else delete ov.mode;
            const upTitle = typeof up.comment === 'string' ? up.comment : (typeof up.name === 'string' ? up.name : cur._baseComment);
            if (upTitle.trim() !== (cur._baseComment || '').trim()) ov.comment = upTitle; else delete ov.comment;
            if (Array.isArray(up.keys)) {
              const ks = up.keys.map(x => String(x || ''));
              if (ks.join('\x00') !== (cur._baseKeys || []).join('\x00')) ov.keys = ks; else delete ov.keys;
            }
            if (typeof up.content === 'string' && up.content !== cur._baseContent) ov.content = up.content; else delete ov.content;
            if (Object.keys(ov).length) nextMap[cur._key] = ov; else delete nextMap[cur._key];
          }
          await persistLoreOverrides(nextMap);
          if (!stillCurrent()) return;
          ack({ entries: getEffectiveLoreEntries() });
        });
        return;
      }
      if (d?.type === 'pi-tavern-set-msgs' && Array.isArray(d.msgs)) {
        if (d.msgs.length > 500 || tooLarge(d.msgs, 4000000, 'chat.set')) return;
        run(async () => {
          let touched = false;
          for (const m of d.msgs) {
            if (!stillCurrent()) return;
            const idx = Number(m?.message_id ?? m?.id);
            const target = Number.isFinite(idx) && turns[idx] ? turns[idx] : turns.find(t => m?.id !== undefined && t.id === m.id);
            if (!target?.id) continue;
            const rawSwipes = Array.isArray(m.swipes) ? m.swipes.map(x => typeof x === 'string' ? x : String(x?.content ?? '')) : null;
            if (rawSwipes && rawSwipes.length) {
              const swipeIndex = Number.isFinite(Number(m.swipe_id)) ? Number(m.swipe_id) : (Number.isFinite(Number(m.swipeIndex)) ? Number(m.swipeIndex) : 0);
              const res = await api('turns/swipes', { id: target.id, swipes: rawSwipes, swipeIndex });
              if (!stillCurrent()) return;
              if (res?.turn) {
                const ti = turns.findIndex(t => t.id === target.id);
                if (ti !== -1) turns[ti] = res.turn;
                Object.assign(target, res.turn);
              }
              if (res?.session) { active = res.session; upsert(active); }
              touched = true;
            } else if (m?.message !== undefined || m?.content !== undefined) {
              const content = String(m?.message ?? m?.content ?? '');
              if (content && content !== target.content) {
                await fetch('/api/turns', {
                  method: 'PUT',
                  headers: { 'Content-Type': 'application/json' },
                  body: JSON.stringify({ id: target.id, content })
                });
                if (!stillCurrent()) return;
                target.content = content;
                touched = true;
              }
            }
          }
          if (!stillCurrent()) return;
          if (touched) syncCanvasVars();
          ack(true);
          if (touched) await select(reqSessionId, { session: active, turns }, undefined, generation, { keepScriptHost: true });
        });
        return;
      }
      if (d?.type === 'pi-tavern-delete-msgs' && Array.isArray(d.ids)) {
        if (d.ids.length > 500) { denyBridge('chat.delete', 'ids>500'); return; }
        run(async () => {
          for (const idOrIdx of d.ids) {
            if (!stillCurrent()) return;
            const target = typeof idOrIdx === 'number' ? turns[idOrIdx] : turns.find(t => t.id === idOrIdx);
            if (target?.id) await fetch(`/api/turns?id=${encodeURIComponent(target.id)}`, { method: 'DELETE' });
          }
          if (!stillCurrent()) return;
          ack(true);
          await select(reqSessionId);
        });
        return;
      }
      if (d?.type === 'pi-tavern-trigger') {
        clearTimeout(autoTriggerTimer);
        ack(true);
        run(() => stillCurrent() && send('', false, false, true, false, { bridgeAuth: { frameRole, type, capability: llmCapability || 'llm.trigger', authorization } }));
        return;
      }
      if (d?.type === 'pi-tavern-slash' && typeof d.cmd === 'string') {
        const cmd = d.cmd.trim();
        if (parsed) {
          clearTimeout(autoTriggerTimer);
          ack(true);
          run(() => stillCurrent() && (parsed.action === 'send'
            ? send(parsed.text, false, false, false, false, { bridgeAuth: { frameRole, type, capability: llmCapability || 'llm.slash', authorization } })
            : send('', false, false, true, false, { bridgeAuth: { frameRole, type, capability: llmCapability || 'llm.slash', authorization } })));
          return;
        }
        const mSetInput = /^\/setinput\s+([\s\S]+)$/i.exec(cmd);
        if (mSetInput) {
          $('composerInput').value = mSetInput[1];
          $('composerInput').focus();
          ack(true);
          return;
        }
        const mEcho = /^\/echo\s+([\s\S]+)$/i.exec(cmd);
        if (mEcho) {
          showToast(mEcho[1]);
          ack(true);
          return;
        }
        const mGetVar = /^\/getvar\s+(\S+)$/i.exec(cmd);
        if (mGetVar) {
          const parts = mGetVar[1].replace(/^stat_data\./, '').split('.').filter(Boolean);
          let c = currVars?.stat_data ?? currVars;
          for (const p of parts) c = (c && typeof c === 'object') ? c[p] : undefined;
          ack(c ?? '');
          return;
        }
        const mSetVar = /^\/setvar\s+key=(\S+)\s+([\s\S]+)$/i.exec(cmd);
        if (mSetVar) {
          const next = structuredClone(currVars || {});
          const root = next.stat_data ?? next;
          root[mSetVar[1].replace(/^stat_data\./, '')] = mSetVar[2];
          run(async () => {
            try { ack(await persistVariables(next, 'command', sourceFrame) ? mSetVar[2] : false); }
            catch (err) { ack(false); throw err; }
          });
          return;
        }
        ack(true);
      }
    });
    let trustedSubmit = false;
    function markComposerGesture(e) {
      if (!e.isTrusted) return;
      trustedSubmit = true;
      setTimeout(()=>{trustedSubmit=false;},0);
    }
    $('btnSend').addEventListener('click', markComposerGesture);
    $('composerForm').addEventListener('submit', e => {
      e.preventDefault();
      const direct = trustedSubmit && e.isTrusted;
      trustedSubmit = false;
      if (direct && catchup.scope()) run(() => send($('composerInput').value,true,false,false,true));
      else run(ui.command('chat.submit'));
    });
    $('composerInput').addEventListener('keydown', e => {
      if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        markComposerGesture(e);
        $('composerForm').requestSubmit();
      }
    });
    $('composerInput').addEventListener('paste', e => {
      const items = [...(e.clipboardData?.items || [])];
      const imgFiles = items.filter(it => it.kind === 'file' && /^image\//i.test(it.type)).map(it => it.getAsFile()).filter(Boolean);
      if (imgFiles.length) {
        e.preventDefault();
        run(() => addComposerImageFiles(imgFiles));
      }
    });
    on('btnAttachImage', 'click', () => $('composerImageInput')?.click());
    onFiles('composerImageInput', addComposerImageFiles);
    on('btnTopbarPersona', 'click', () => togglePersonaDrawer());
    on('btnClosePersonaDrawer', 'click', () => togglePersonaDrawer(false));
    on('btnNewPersonaCard', 'click', () => { selectPersonaForEdit(null); $('personaFormName')?.focus(); });
    on('btnSavePersonaCard', 'click', savePersonaCard);
    on('btnDeletePersonaCard', 'click', deletePersonaCard);
    on('sessionPersonaSelect', 'change', e => bindSessionPersona(e.target.value, false));
    on('btnPickPersonaAvatar', 'click', () => $('personaAvatarInput')?.click());
    onFiles('personaAvatarInput', async ([file]) => {
      const parsed = await readImageFileAsDataUrl(file, 160);
      editingPersonaAvatar = parsed.dataUrl;
      fillAvatarNode($('personaFormAvatarPreview'), editingPersonaAvatar, '?');
    });
    on('btnUploadWorldbook', 'click', () => $('worldbookFileInput')?.click());
    onFiles('worldbookFileInput', uploadWorldbooks);
    on('btnExportJsonl', 'click', exportActiveSessionJsonl);
    on('btnImportJsonl', 'click', () => $('jsonlFileInput')?.click());
    on('btnEmptyImportJsonl', 'click', () => $('jsonlFileInput')?.click());
    onFiles('jsonlFileInput', uploadJsonlFiles);
    const stTa = $('send_textarea');
    const stBtn = $('send_but');
    if (stTa) {
      const syncToComposer = val => {
        const ci = $('composerInput');
        if (!ci) return;
        ci.value = String(val ?? '');
        ci.focus();
      };
      try {
        Object.defineProperty(stTa, 'value', {
          configurable: true,
          get: () => $('composerInput')?.value ?? '',
          set: v => syncToComposer(v)
        });
      } catch {}
      stTa.addEventListener('input', () => syncToComposer(stTa.value));
      stTa.addEventListener('change', () => syncToComposer(stTa.value));
      stTa.addEventListener('focus', () => $('composerInput')?.focus());
    }
    if (stBtn) {
      stBtn.addEventListener('click', () => {
        const ci = $('composerInput');
        if (ci && ci.value.trim()) $('composerForm').requestSubmit();
      });
    }
    for (const id of ['btnNewThread', 'btnOpenLibrary', 'btnEmptyPickCard']) on(id, 'click', () => openModal());
    for (const id of ['btnNewScratch', 'btnEmptyScratch']) on(id, 'click', () => createScratch());
    on('btnToggleScratchPrompt', 'click', () => toggleScratchDrawer());
    on('btnSaveScratchPrompt', 'click', () => saveScratchPrompt(false));
    on('btnCloseScratchPrompt', 'click', () => toggleScratchDrawer(false));
    on('btnPromoteSession', 'click', promoteActiveSession);
    on('btnResetEphemeral', 'click', resetActiveEphemeral);
    window.addEventListener('keydown', e => {
      if (e.altKey && lower(e.key) === 'n') {
        e.preventDefault();
        run(createScratch);
      }
    });
    for (const id of ['btnImportDir', 'btnEmptyScanDir', 'btnPickFolder']) on(id, 'click', pickFolder);
    for (const id of ['btnImportFiles', 'btnEmptyPickFiles', 'btnPickFiles']) on(id, 'click', pickFiles);
    onFiles('fallbackFileInput', uploadFileList);
    onFiles('fallbackDirInput', uploadFileList);
    let dragDepth = 0;
    const dropOverlay = $('dropOverlay');
    window.addEventListener('dragenter', e => {
      if (!e.dataTransfer?.types?.includes('Files')) return;
      e.preventDefault();
      dragDepth++;
      dropOverlay.hidden = false;
    });
    window.addEventListener('dragover', e => {
      if (e.dataTransfer?.types?.includes('Files')) e.preventDefault();
    });
    window.addEventListener('dragleave', () => {
      dragDepth = Math.max(0, dragDepth - 1);
      if (!dragDepth) dropOverlay.hidden = true;
    });
    window.addEventListener('drop', e => {
      // Drag data is only readable during the drop event.
      const files = Array.from(e.dataTransfer?.files || []);
      if (!files.length) return;
      e.preventDefault();
      dragDepth = 0;
      dropOverlay.hidden = true;
      run(() => uploadFileList(files));
    });
    on('modalCloseBtn', 'click', closeModal);
    on('btnOpenSettings', 'click', openSettings);
    on('piRuntimeBadge', 'click', openSettings);
    function selectRuntimeMode(mode) {
      settingsFetchSeq++;
      selectedRuntimeMode = mode;
      syncPiRuntimeUI();
      if (mode === 'pi_rpc') {
        if (!piModels.length) run(() => syncPiModelsNow(false, 'draft'));
        else populateModelSelects(settings?.models, settings?.defaultModel, piModels, false, 'draft');
      } else {
        populateModelSelects(settings?.models, settings?.defaultModel, null, false, 'draft');
      }
    }
    on('radioModePiRpc', 'change', () => { if ($('radioModePiRpc').checked) selectRuntimeMode('pi_rpc'); });
    on('radioModeDirect', 'change', () => { if ($('radioModeDirect').checked) selectRuntimeMode('direct'); });
    on('btnSyncPiModels', 'click', () => syncPiModelsNow(false, 'draft'));
    on('settingsCloseBtn', 'click', closeSettings);
    settingsModal.addEventListener('input', () => { settingsFetchSeq++; });
    settingsModal.addEventListener('change', () => { settingsFetchSeq++; });
    function markCredentialScopeChanged() {
      const keyEl = $('cfgApiKey');
      if (keyEl) keyEl.value = '';
      if ($('cfgKeyHint')) $('cfgKeyHint').textContent = '（地址或协议已变更，请重新输入密钥）';
      settingsFetchSeq++;
      settingsDraftModelsSource = '';
      piModels = [];
    }
    on('cfgBaseUrl', 'input', markCredentialScopeChanged);
    on('cfgProviderType', 'change', markCredentialScopeChanged);
    on('btnFetchModels', 'click', fetchUpstreamModels);
    on('btnSaveSettings', 'click', saveSettingsForm);
    on('routeSelect', 'change', () => {
      const rid = $('routeSelect')?.value || '';
      if (!rid) return;
      const rt = (routesState?.routes || []).find(r => r.routeId === rid);
      const nextModel = preferredModelForRoute(rt, routeCatalog, routesState);
      if (!nextModel) {
        showToast(`线路「${rt?.displayName || rid}」尚未配置模型，请前往设置添加`, { tone: 'warn' });
        renderComposerRouteControls();
        return;
      }
      run(() => selectActiveRouteModel(rid, nextModel));
    });
    on('modelSelect', 'change', () => {
      const activeRid = routesState?.activeSelection?.routeId || '';
      const mid = $('modelSelect')?.value || '';
      if (activeRid && mid && mid !== routesState?.activeSelection?.modelId) {
        run(() => selectActiveRouteModel(activeRid, mid));
      } else {
        renderComposerRouteMeta();
      }
    });
    on('btnAddNativeRoute', 'click', () => openRouteEditor('native'));
    on('btnAddCustomRoute', 'click', () => openRouteEditor('custom'));
    on('btnRefreshRoutes', 'click', () => run(() => loadRoutesState()));
    on('btnCloseRouteCred', 'click', closeRouteCredPanel);
    on('btnSaveRouteCred', 'click', () => run(saveRouteCredential));
    on('btnRevokeRouteCred', 'click', () => run(revokeRouteCredential));
    on('btnCloseRouteEditor', 'click', closeRouteEditor);
    on('btnCancelRouteEditor', 'click', closeRouteEditor);
    on('btnSubmitRouteEditor', 'click', () => run(submitRouteEditor));
    on('btnRouteDraftProbe', 'click', () => run(probeDraftRoute));
    on('btnAddCustomModelRow', 'click', () => appendCustomModelRow({}));
    on('routeEdNativeProvider', 'input', () => syncRouteDraftScope());
    on('routeEdNativeProvider', 'change', () => {
      const suggested = suggestApiForNativeProvider($('routeEdNativeProvider')?.value || '');
      if (suggested && $('routeEdApi')) $('routeEdApi').value = suggested;
      syncRouteDraftScope();
    });
    on('routeEdBaseUrl', 'input', () => syncRouteDraftScope());
    on('routeEdBaseUrl', 'change', () => syncRouteDraftScope());
    on('routeEdApi', 'change', () => syncRouteDraftScope());
    on('routeEdAuthMode', 'change', () => syncRouteDraftScope());
    on('routeEdApiKey', 'input', () => {
      if ($('routeEdApiKey')?.value.trim()) setRouteDraftApiKeyHint('');
    });
    on('cfgSummaryMode', 'change', () => {
      const isExplicit = $('cfgSummaryMode')?.value === 'explicit';
      if ($('cfgSummaryRoute')) $('cfgSummaryRoute').hidden = !isExplicit;
      if ($('cfgSummaryModel')) $('cfgSummaryModel').hidden = !isExplicit;
      if (isExplicit && $('cfgSummaryRoute')?.value) {
        populateSummaryModelOptions($('cfgSummaryRoute').value, routesState?.activeSelection?.summaryModelId || '');
      }
    });
    on('cfgSummaryRoute', 'change', () => {
      populateSummaryModelOptions($('cfgSummaryRoute')?.value || '');
    });
    on('btnApplySummaryRoute', 'click', () => {
      const mode = $('cfgSummaryMode')?.value === 'explicit' ? 'explicit' : 'follow_active';
      const sRid = mode === 'explicit' ? ($('cfgSummaryRoute')?.value || '') : '';
      const sMid = mode === 'explicit' ? ($('cfgSummaryModel')?.value || '') : '';
      run(() => applySummaryModeDirect(mode, sRid, sMid));
    });
    on('btnImportPreset', 'click', () => $('presetFileInput').click());
    onFiles('presetFileInput', async files => {
      $('settingsStatusText').textContent = '正在导入预设…';
      try {
        await uploadPresets(files);
      } catch (err) {
        $('settingsStatusText').textContent = `预设导入失败：${err.message}`;
        throw err;
      }
    });
    on('cfgPresetSelect', 'change', e => {
      const val = e.target.value;
      const found = presets.find(p => p.name === val);
      if (found) {
        $('cfgStylePrompt').value = found.stylePrompt || '';
        if (found.temperature > 0) $('cfgTemperature').value = found.temperature;
      } else if (!val) {
        $('cfgStylePrompt').value = '';
      }
      renderPresetWorkbench(val);
    });
    on('btnTogglePresetEntries', 'click', () => {
      const drawer = $('presetEntriesDrawer');
      const found = presets.find(p => p.name === $('cfgPresetSelect').value);
      if (!drawer || !found) return;
      drawer.hidden = !drawer.hidden;
      if (!drawer.hidden) renderPresetEntriesList(found);
    });
    on('btnDeletePreset', 'click', () => {
      const name = $('cfgPresetSelect').value;
      if (!name) return;
      run(async () => {
        const res = await fetch(`/api/presets?name=${encodeURIComponent(name)}`, { method: 'DELETE' });
        const data = await res.json();
        if (!res.ok) throw new Error(data?.error || '操作失败');
        presets = data.presets || [];
        if (data.settings) settings = data.settings;
        if ($('presetEntriesDrawer')) $('presetEntriesDrawer').hidden = true;
        renderPresetSelect(settings?.activePresetName || '');
        $('cfgStylePrompt').value = settings?.stylePrompt || '';
        refreshActiveTurnRegexRendering();
        $('settingsStatusText').textContent = presets.some(p => p.name === name && p.builtin)
          ? `已恢复内置预设默认：${name}`
          : `已移除预设：${name}`;
      });
    });
    for (const chip of settingsModal.querySelectorAll('[data-preset]')) {
      chip.addEventListener('click', () => {
        const p = chip.dataset.preset;
        const map = {
          gw8790: ['openai', 'http://127.0.0.1:8790/v1'],
          gw8793: ['gemini', 'http://127.0.0.1:8793'],
          gw8806: ['openai', 'http://127.0.0.1:8806/v1'],
          ollama: ['openai', 'http://127.0.0.1:11434/v1']
        }[p];
        if (!map) return;
        const scopeChanged = $('cfgProviderType').value !== map[0] || $('cfgBaseUrl').value.trim() !== map[1];
        $('cfgProviderType').value = map[0];
        $('cfgBaseUrl').value = map[1];
        if (scopeChanged) markCredentialScopeChanged();
        run(fetchUpstreamModels);
      });
    }
    on('sidebarSearch', 'input', tree);
    on('libSearchInput', 'input', applyFilter);
    on('loreFilterInput', 'input', lore);
    on('btnResetAllLore', 'click', () => persistLoreOverrides({}, '已恢复本局全部世界书词条为原卡默认'));
    on('btnMagicToggle', 'click', toggleMagicContext);
    on('btnSaveMagicCfg', 'click', saveMagicContextCfg);
    on('btnRollupNow', 'click', rollupNow);
    on('btnMemFlashTest', 'click', runFlashbackPreview);
    $('memFlashQuery')?.addEventListener('keydown', e => {
      if (e.key === 'Enter') {
        e.preventDefault();
        run(runFlashbackPreview);
      }
    });
    document.querySelectorAll('#panelInspector .subtab-btn').forEach(btn => {
      btn.addEventListener('click', () => setInspectorSubTab(btn.dataset.subtab));
    });
    document.querySelectorAll('#loreModeFilters .lore-pill').forEach(btn => {
      btn.addEventListener('click', () => {
        loreModeFilter = btn.dataset.loreFilter || 'all';
        lore();
      });
    });
    on('btnApplyVars', 'click', () => ui.run('variables.apply'));
    on('btnRefreshLongTerm', 'click', () => { loadLongTermMemories(); loadUsage(); });
    on('btnRefreshUsage', 'click', loadUsage);
    on('btnActivityReport', 'click', async e => {
      const session = active, token = generation;
      if (!e.isTrusted || !session || isEphemeralSession(session) || session.cardId === '__scratch__') return;
      const data = await api(`usage?sessionId=${encodeURIComponent(session.id)}`);
      if (active !== session || token !== generation || data.ephemeral) return;
      const report = activityReport(data);
      if (!report.runs.length) return showToast('没有可导出的运行记录');
      const blob = new Blob([JSON.stringify(report, null, 2)], {type:'application/json'});
      const link = document.createElement('a');
      link.href = URL.createObjectURL(blob);
      link.download = 'pi-tavern-activity.json';
      document.body.append(link);
      link.click();
      link.remove();
      setTimeout(() => URL.revokeObjectURL(link.href), 30000);
    });
    on('btnRefreshVarsLedger', 'click', loadVarsLedger);
    let memQueryTimer = 0;
    const memQueryInput = $('memLongTermQuery');
    if (memQueryInput) memQueryInput.addEventListener('input', () => {
      clearTimeout(memQueryTimer);
      memQueryTimer = setTimeout(loadLongTermMemories, 200);
    });
    on('btnPrevGreeting', 'click', () => switchGreeting(-1));
    on('btnNextGreeting', 'click', () => switchGreeting(1));
    on('btnCanvasReload', 'click', () => canvas(true));
    on('btnCanvasInlineToggle', 'click', () => { inline = !inline; canvas(true); bottom(); });
    const mobileSidebarQuery = window.matchMedia('(width < 820px)');
    function syncMobileScrim() {
      const scrim = $('mobileDrawerScrim');
      if (!scrim) return;
      if (!mobileSidebarQuery.matches) {
        scrim.hidden = true;
        shell.classList.remove('has-mobile-overlay');
        return;
      }
      const leftOpen = !shell.classList.contains('left-collapsed');
      const rightOpen = !shell.classList.contains('right-collapsed');
      const personaOpen = !!($('personaDrawer') && !$('personaDrawer').hidden);
      const scratchOpen = !!($('scratchPromptDrawer') && !$('scratchPromptDrawer').hidden);
      const anyOpen = leftOpen || rightOpen || personaOpen || scratchOpen;
      scrim.hidden = !anyOpen;
      shell.classList.toggle('has-mobile-overlay', anyOpen);
    }
    function closeAllMobileOverlays({ except = '' } = {}) {
      if (except !== 'left' && !shell.classList.contains('left-collapsed')) {
        shell.classList.add('left-collapsed');
        $('btnToggleLeft')?.setAttribute('aria-expanded', 'false');
      }
      if (except !== 'right' && !shell.classList.contains('right-collapsed')) {
        shell.classList.add('right-collapsed');
        $('btnToggleRight')?.setAttribute('aria-expanded', 'false');
      }
      if (except !== 'persona' && $('personaDrawer') && !$('personaDrawer').hidden) {
        $('personaDrawer').hidden = true;
        $('btnTopbarPersona')?.setAttribute('aria-expanded', 'false');
      }
      if (except !== 'scratch' && $('scratchPromptDrawer') && !$('scratchPromptDrawer').hidden) {
        $('scratchPromptDrawer').hidden = true;
        $('btnToggleScratchPrompt')?.setAttribute('aria-expanded', 'false');
      }
      syncMobileScrim();
    }
    const syncSidebarForViewport = () => {
      const toggle = $('btnToggleLeft');
      if (!toggle) return;
      // On narrow screens the story is the default; navigation opens as a drawer.
      const collapse = mobileSidebarQuery.matches || uiHost.isReading();
      shell.classList.toggle('left-collapsed', collapse);
      toggle.setAttribute('aria-expanded', String(!collapse));
      if (mobileSidebarQuery.matches && !shell.classList.contains('right-collapsed')) {
        shell.classList.add('right-collapsed');
        $('btnToggleRight')?.setAttribute('aria-expanded', 'false');
      }
      syncMobileScrim();
    };
    syncSidebarForViewport();
    mobileSidebarQuery.addEventListener?.('change', syncSidebarForViewport);
    on('mobileDrawerScrim', 'click', () => closeAllMobileOverlays());

    on('strictViewToggle', 'change', e => {
      if (!isOperatorAvailable() || !active?.id || strictView.getBoundSessionId() !== active.id) {
        e.target.checked = false;
        renderComposerContextStatus();
        return;
      }
      strictView.setEnabled(!!e.target.checked, active.id);
      renderComposerContextStatus();
    });
    on('strictPresentPresets', 'change', e => {
      const target = e.target;
      if (!target || target.name !== 'strictPresent' || !active?.id) return;
      strictView.togglePublicParticipant(target.value, !!target.checked, active.id);
      renderComposerContextStatus();
    });
    on('strictPresentCustomInput', 'input', e => {
      if (!isOperatorAvailable() || !active?.id || strictView.getBoundSessionId() !== active.id) {
        e.target.value = '';
        renderComposerContextStatus();
        return;
      }
      strictView.setCustomInput(e.target.value, active.id);
      renderComposerContextStatus();
    });
    on('btnStrictPresentClear', 'click', () => {
      if (!isOperatorAvailable() || !active?.id || strictView.getBoundSessionId() !== active.id) return;
      strictView.clearPresent(active.id);
      renderComposerContextStatus();
    });
    on('btnOpenMemoryFromComposer', 'click', () => {
      $('composerContextPopover')?.hidePopover?.();
      tab('memory');
    });
    renderComposerContextStatus();

    on('btnToggleLeft', 'click', () => {
      const willOpen = shell.classList.contains('left-collapsed');
      if (willOpen && mobileSidebarQuery.matches) {
        closeAllMobileOverlays({ except: 'left' });
      }
      shell.classList.toggle('left-collapsed', !willOpen);
      $('btnToggleLeft').setAttribute('aria-expanded', String(willOpen));
      syncMobileScrim();
    });
    on('btnToggleRight', 'click', () => {
      const willOpen = shell.classList.contains('right-collapsed');
      if (willOpen && mobileSidebarQuery.matches) {
        closeAllMobileOverlays({ except: 'right' });
      }
      shell.classList.toggle('right-collapsed', !willOpen);
      $('btnToggleRight').setAttribute('aria-expanded', String(willOpen));
      if (willOpen) refreshVisibleDirtyPanels();
      syncMobileScrim();
    });
    on('btnCloseRight', 'click', () => {
      shell.classList.add('right-collapsed');
      $('btnToggleRight').setAttribute('aria-expanded', 'false');
      syncMobileScrim();
    });
    setupReading(api);
    // Start on the conversation rather than an empty canvas; explicit panels open it on demand.
    if (!artifact) shell.classList.add('right-collapsed');
    rightTabs = initTablist(document.querySelector('.right-header .tab-bar'), {
      onSelect: btn => tab(btn.dataset.tab)
    });
    canvasTabs = initTablist($('canvasTabBar'), {
      onSelect: (_btn, idx) => {
        if (idx >= 0 && idx < canvasItems.length) {
          activeCanvasIdx = idx;
          artifact = canvasItems[idx];
          canvas(true);
        }
      }
    });
    inspectorSubtabs = initTablist(document.querySelector('#panelInspector .inspector-subtabs'), {
      onSelect: btn => setInspectorSubTab(btn.dataset.subtab)
    });
    for (const b of document.querySelectorAll('.tab-btn[data-tab]')) b.addEventListener('click', () => tab(b.dataset.tab));
    for (const b of $('libFilterBar').querySelectorAll('.filter-chip')) b.addEventListener('click', () => {
      filter = b.dataset.filter;
      for (const c of $('libFilterBar').querySelectorAll('.filter-chip')) {
        c.classList.toggle('is-active', c === b);
        c.classList.toggle('active', c === b);
        c.setAttribute('aria-pressed', String(c === b));
      }
      applyFilter();
    });
    viewport.addEventListener('scroll', schedule, { passive: true });
    new ResizeObserver(schedule).observe(viewport);
    window.addEventListener('pointermove', e => {
      hostProbeX = e.clientX;
      hostProbeY = e.clientY;
      if (scriptHostActive || hostProbeRaf) return;
      hostProbeRaf = requestAnimationFrame(() => {
        hostProbeRaf = 0;
        probeScriptHostAt(hostProbeX, hostProbeY);
      });
    }, { passive: true, capture: true });
    document.addEventListener('keydown', e => {
      if (e.isComposing || shell.querySelector('dialog[open]') || (e.key === 'Escape' && shell.querySelector(':popover-open'))) return;
      if (e.key === 'Escape') {
        const personaOpen = !!($('personaDrawer') && !$('personaDrawer').hidden);
        const scratchOpen = !!($('scratchPromptDrawer') && !$('scratchPromptDrawer').hidden);
        const mobileOverlayOpen = mobileSidebarQuery.matches && (
          !shell.classList.contains('left-collapsed') || !shell.classList.contains('right-collapsed')
        );
        if (personaOpen || scratchOpen || mobileOverlayOpen) {
          e.preventDefault();
          if (mobileSidebarQuery.matches) {
            closeAllMobileOverlays();
          } else {
            if (personaOpen) togglePersonaDrawer(false);
            if (scratchOpen) toggleScratchDrawer(false);
          }
        }
        return;
      }
      if (!(e.ctrlKey || e.metaKey) || e.altKey) return;
      if (lower(e.key) === 'k') { e.preventDefault(); openModal(); }
      if (lower(e.key) === 'b') { e.preventDefault(); shell.classList.toggle('left-collapsed'); syncMobileScrim(); }
    });
    function setupPaneResizer(resizer, container, pane, { minWidth = 240, maxRatio = 0.75, defaultWidth = 316 } = {}) {
      if (!resizer || !container || !pane) return;
      resizer.style.touchAction = 'none';
      const bounds = () => {
        const box = container.getBoundingClientRect();
        const max = Math.max(minWidth, Math.round(box.width * maxRatio));
        return { box, min: minWidth, max };
      };
      const currentWidth = () => {
        const inlinePx = parseFloat(pane.style.width);
        if (Number.isFinite(inlinePx) && inlinePx > 0) return inlinePx;
        const rectW = pane.getBoundingClientRect().width;
        return rectW > 0 ? rectW : defaultWidth;
      };
      const syncAria = value => {
        const { min, max } = bounds();
        const clamped = Math.round(Math.min(max, Math.max(min, value)));
        resizer.setAttribute('aria-valuemin', String(min));
        resizer.setAttribute('aria-valuemax', String(max));
        resizer.setAttribute('aria-valuenow', String(clamped));
        return clamped;
      };
      const applyWidth = nextWidth => {
        const clamped = syncAria(nextWidth);
        const px = `${clamped}px`;
        container.style.setProperty('--right-width', px);
        container.style.setProperty('--right-pane-width', px);
        pane.style.width = px;
        pane.style.flexBasis = px;
      };
      resizer.addEventListener('pointerdown', e => {
        if (e.button !== 0) return;
        e.preventDefault();
        resizer.setPointerCapture(e.pointerId);
      });
      resizer.addEventListener('pointermove', e => {
        if (!resizer.hasPointerCapture(e.pointerId)) return;
        const { box } = bounds();
        applyWidth(box.right - e.clientX);
      });
      resizer.addEventListener('keydown', e => {
        const step = e.shiftKey ? 64 : 24;
        const { min, max } = bounds();
        if (e.key === 'ArrowLeft') { e.preventDefault(); applyWidth(currentWidth() + step); }
        else if (e.key === 'ArrowRight') { e.preventDefault(); applyWidth(currentWidth() - step); }
        else if (e.key === 'Home') { e.preventDefault(); applyWidth(min); }
        else if (e.key === 'End') { e.preventDefault(); applyWidth(max); }
        else if (e.key === 'Enter') { e.preventDefault(); applyWidth(defaultWidth); }
      });
      window.addEventListener('resize', () => syncAria(currentWidth()), { passive: true });
      syncAria(currentWidth());
    }
    setupPaneResizer($('rightResizer'), shell, $('rightPane'));
    clear();
    run(async () => {
      const initialGeneration = generation;
      try {
        const [, library, history] = await Promise.all([
          loadSettings(true).catch(() => {}),
          api('cards'),
          api('sessions')
        ]);
        cards = library.cards || [];
        sessions = history.sessions || [];
        applyFilter();
        tree();
        // Don't switch away from a story the player opened while Pi was being checked.
        if (generation !== initialGeneration || active) return;
        if (sessions.length) await select(recent()[0].id);
        else if (cards.length) await create((cards.find(c => c.hasRegexHtml) || cards[0]).id);
        uiHost.ready(!!active);
      } finally {
        starting = false;
        chrome();
      }
    });
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init, { once: true });
  else init();
})();
