(() => {
  'use strict';

  function init() {
    const $ = id => document.getElementById(id);
    const shell = $('appShell');
    const modal = $('cardLibraryModal');
    const settingsModal = $('settingsModal');
    const viewport = $('libVirtualViewport');
    const spacer = $('libVirtualSpacer');
    const dock = $('artifactFrame');
    const ROW_H = 56;
    const sandbox = 'allow-scripts allow-forms allow-modals';
    const frameStorageMap = new Map();
    const makeBridge = (varsObj, storeSeed, msgCount, metaObj) => `<script>(()=>{
      const seed=${JSON.stringify(storeSeed||{}).replace(/</g,'\\u003c')};
      const mk=(sync)=>{
        const m=new Map(Object.entries(sync?seed:{}));
        const push=()=>{if(sync)parent.postMessage({type:'pi-tavern-storage',entries:Object.fromEntries(m)},'*')};
        return{getItem:k=>m.has(String(k))?m.get(String(k)):null,setItem:(k,v)=>{m.set(String(k),String(v));push()},removeItem:k=>{m.delete(String(k));push()},clear:()=>{m.clear();push()},key:i=>[...m.keys()][i]??null,get length(){return m.size}};
      };
      try{window.localStorage.getItem('_pt')}catch{try{Object.defineProperty(window,'localStorage',{value:mk(true)});Object.defineProperty(window,'sessionStorage',{value:mk(false)})}catch{}}
      window.__ptVars=${JSON.stringify(varsObj||{stat_data:{}}).replace(/</g,'\\u003c')};
      if(!window.__ptVars.stat_data)window.__ptVars={stat_data:structuredClone(window.__ptVars)};
      window.__ptMeta=${JSON.stringify(metaObj||{user:'Player',char:'Character',sessionId:''}).replace(/</g,'\\u003c')};
      window.__ptMsgCount=${Number(msgCount)||1};
      let reqSeq=0;
      const pending=new Map();
      const askParent=(payload)=>new Promise(resolve=>{
        const reqId='pt_'+(++reqSeq)+'_'+Date.now();
        const timer=setTimeout(()=>{pending.delete(reqId);resolve(null)},4000);
        pending.set(reqId,(res)=>{clearTimeout(timer);resolve(res)});
        parent.postMessage({...payload,reqId},'*');
      });
      const listeners=new Map();
      window.eventOn=(ev,fn)=>{if(!listeners.has(ev))listeners.set(ev,[]);listeners.get(ev).push(fn);return{stop:()=>{}}};
      window.eventEmit=(ev,...args)=>{for(const fn of listeners.get(ev)||[]){try{fn(...args)}catch{}}};
      window.getCurrentMessageId=()=>Math.max(0,window.__ptMsgCount-1);
      window.getLastMessageId=()=>Math.max(0,window.__ptMsgCount-1);
      window.substitudeMacros=s=>String(s??'').replace(/\\{\\{user\\}\\}|<user>/gi,window.__ptMeta.user).replace(/\\{\\{char\\}\\}|<char>/gi,window.__ptMeta.char);
      window.substituteMacros=window.substitudeMacros;
      window.getVariables=()=>structuredClone(window.__ptVars||{});
      window.replaceVariables=(next)=>{
        if(next&&typeof next==='object'){window.__ptVars=next.stat_data?structuredClone(next):{stat_data:structuredClone(next)}}
        return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>window.__ptVars);
      };
      window.getvar=(k,o)=>{const root=window.__ptVars||{};if(!k||k==='stat_data')return root.stat_data??root??o?.defaults;const parts=String(k).replace(/^stat_data\\./,'').split('.').filter(Boolean);let c=root.stat_data??root;for(const p of parts){if(c==null||typeof c!=='object')return o?.defaults;c=c[p]}return c===undefined?o?.defaults:c};
      window.insertOrAssignVariables=patch=>{Object.assign(window.__ptVars.stat_data||(window.__ptVars.stat_data={}),patch||{});askParent({type:'pi-tavern-vars',vars:window.__ptVars});return window.__ptVars};
      window.updateVariablesWith=fn=>{const next=fn(structuredClone(window.__ptVars||{}));if(next&&typeof next==='object'){window.__ptVars=next;askParent({type:'pi-tavern-vars',vars:window.__ptVars})}return window.__ptVars};
      window.createChatMessages=(msgs,opts)=>{
        const arr=Array.isArray(msgs)?msgs:[msgs];
        window.__ptMsgCount+=arr.length;
        return askParent({type:'pi-tavern-create-msgs',msgs:arr,refresh:opts?.refresh});
      };
      window.setChatMessages=(msgs)=>askParent({type:'pi-tavern-set-msgs',msgs:Array.isArray(msgs)?msgs:[msgs]});
      window.getChatMessages=()=>[];
      window.deleteChatMessages=()=>Promise.resolve();
      window.triggerSlash=(cmd)=>askParent({type:'pi-tavern-slash',cmd:String(cmd??'')});
      window.triggerSlashWithResult=window.triggerSlash;
      window.generate=(opts)=>{
        if(opts&&typeof opts==='object'&&opts.user_input)return askParent({type:'pi-tavern-send',text:String(opts.user_input)});
        return askParent({type:'pi-tavern-trigger'});
      };
      window.generateRaw=window.generate;
      window.stopGeneration=()=>askParent({type:'pi-tavern-stop'});
      window.sendTavernMessage=(txt)=>askParent({type:'pi-tavern-send',text:String(txt??'')});
      window.Mvu={
        events:{VARIABLE_UPDATE_ENDED:'mag_variable_updated',VARIABLE_INITIALIZED:'mag_variable_initialized'},
        get data(){return window.__ptVars},
        get variables(){return window.__ptVars},
        getMvuData:()=>structuredClone(window.__ptVars||{stat_data:{}}),
        replaceMvuData:(nextData)=>{
          if(nextData&&typeof nextData==='object')window.__ptVars=structuredClone(nextData);
          return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>{window.eventEmit('mag_variable_updated',window.__ptVars);return window.__ptVars});
        },
        getMvuVariable:(p,o)=>window.getvar(p,o),
        getVariables:()=>structuredClone(window.__ptVars||{}),
        parseMessage:()=>Promise.resolve(false),
        isDuringExtraAnalysis:()=>false
      };
      window.TavernHelper={
        builtin:{},
        createChatMessages:window.createChatMessages,
        setChatMessages:window.setChatMessages,
        getChatMessages:window.getChatMessages,
        deleteChatMessages:window.deleteChatMessages,
        triggerSlash:window.triggerSlash,
        triggerSlashWithResult:window.triggerSlashWithResult,
        getVariables:window.getVariables,
        replaceVariables:window.replaceVariables,
        insertOrAssignVariables:window.insertOrAssignVariables,
        updateVariablesWith:window.updateVariablesWith,
        generate:window.generate,
        generateRaw:window.generateRaw,
        stopGeneration:window.stopGeneration,
        substitudeMacros:window.substitudeMacros,
        substituteMacros:window.substituteMacros,
        errorCatched:fn=>fn,
        getLorebooks:()=>[],getCharWorldbookNames:()=>({primary:'',additional:[]}),getCurrentCharPrimaryLorebook:()=>'',getGlobalWorldbookNames:()=>[],getWorldbook:()=>Promise.resolve([]),getLorebookEntries:()=>Promise.resolve([]),setLorebookEntries:()=>Promise.resolve(),createLorebookEntries:()=>Promise.resolve([]),deleteLorebookEntries:()=>Promise.resolve(),updateWorldbookWith:()=>Promise.resolve([]),updateWorldInfo:()=>Promise.resolve(),getPreset:()=>({})
      };
      window.SillyTavern={getContext:()=>({chatId:window.__ptMeta.sessionId,name1:window.__ptMeta.user,name2:window.__ptMeta.char,substitudeMacros:window.substitudeMacros,substituteMacros:window.substituteMacros,generateQuietPrompt:(p)=>window.generate({user_input:p})})};
      window.addEventListener('message',e=>{
        const d=e.data;
        if(d?.type==='pi-tavern-ack'&&d.reqId&&pending.has(d.reqId)){const fn=pending.get(d.reqId);pending.delete(d.reqId);fn(d.result)}
        if(d?.type==='pi-tavern-sync-vars'){window.__ptVars=d.vars||{stat_data:{}};window.__ptMsgCount=d.msgCount||window.__ptMsgCount;window.eventEmit('mag_variable_updated',window.__ptVars)}
      });
      window.toastr=window.toastr||{info:console.log,success:console.log,warning:console.warn,error:console.error};
    })();<\/script>`;
    const collapsed = new Set();
    const greetingIndices = new Map();
    let cards = [], sessions = [], presets = [], filtered = [], filter = 'all';
    let active = null, detail = null, greetings = [], turns = [], greeting = 0;
    let prevVars = {}, currVars = {}, rules = [], settings = null;
    let generation = 0, sending = false, abortCtrl = null, inline = false, inlineFrame = null;
    let artifact = null, frameTurn = null, animation = 0, modalOpener = null;
    let scanBusy = false, varsBusy = false;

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
    function run(fn) {
      Promise.resolve().then(fn).catch(err => {
        $('cacheStatusBadge').textContent = `错误：${err.message}`;
        if (!modal.hidden) $('scanStatusText').textContent = err.message;
      });
    }
    function on(id, event, fn) {
      $(id).addEventListener(event, e => run(() => fn(e)));
    }
    async function api(path, body, method = body === undefined ? 'GET' : 'POST') {
      const res = await fetch(`/api/${path}`, {
        method,
        headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body)
      });
      if (!res.ok) throw new Error(`${path.split('?')[0]}：HTTP ${res.status}`);
      return res.json();
    }
    const query = id => `?id=${encodeURIComponent(id)}`;
    const lower = value => String(value ?? '').toLocaleLowerCase();
    const matches = (values, term) => values.some(v => lower(v).includes(term));
    const recent = () => [...sessions].sort((a, b) =>
      (Date.parse(b.updatedAt || b.createdAt) || 0) - (Date.parse(a.updatedAt || a.createdAt) || 0));
    function upsert(s) {
      sessions = [s, ...sessions.filter(item => item.id !== s.id)];
    }
    function tree() {
      const groups = new Map();
      for (const s of recent()) {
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
      for (const [id, items] of groups) {
        const name = names.get(id) || items[0]?.cardName || id;
        const visible = items.filter(s => matches([name, s.title], term));
        if (!visible.length && !matches([name], term)) continue;
        const group = node('section', 'project-group');
        const head = node('div', 'project-header');
        const icon = node('span', 'project-icon', [...name][0]);
        icon.style.cssText = 'width:18px;height:18px;flex:none';
        const toggle = () => {
          if (!items.length) return create(id);
          if (!collapsed.delete(id)) collapsed.add(id);
          tree();
        };
        const title = button('project-name', name, toggle);
        title.setAttribute('aria-expanded', String(!!term || !collapsed.has(id)));
        head.append(icon, title, button('btn-project-add', '+', () => create(id), `新建 ${name} 会话`));
        head.addEventListener('click', () => run(toggle));
        const list = node('div', 'thread-list');
        list.hidden = !term && collapsed.has(id);
        for (const s of visible) {
          const item = node('div', `thread-item${active?.id === s.id ? ' is-active' : ''}`);
          item.append(button('thread-title', s.title || name, () => select(s.id)),
            button('btn-thread-del', '×', () => remove(s), '删除会话'));
          item.addEventListener('click', () => run(() => select(s.id)));
          list.append(item);
        }
        group.append(head, list);
        frag.append(group);
      }
      $('projectTree').replaceChildren(frag);
    }
    async function remove(s) {
      if (!window.confirm(`删除「${s.title || s.cardName}」？`)) return;
      await api(`sessions${query(s.id)}`, undefined, 'DELETE');
      sessions = sessions.filter(item => item.id !== s.id);
      greetingIndices.delete(s.id);
      if (active?.id === s.id) {
        clear();
        if (sessions.length) await select(recent()[0].id);
      }
      tree();
    }
    function openModal() {
      if (modal.hidden) modalOpener = document.activeElement;
      modal.hidden = false;
      applyFilter();
      run(loadDirs);
      $('libSearchInput').focus();
    }
    function closeModal() {
      if (modal.hidden) return;
      modal.hidden = true;
      modalOpener?.focus();
    }
    function applyFilter() {
      const term = lower($('libSearchInput').value.trim());
      const key = { lore: 'hasWorldbook', mvu: 'hasMvu', ejs: 'hasEjs', html: 'hasRegexHtml' }[filter];
      filtered = cards.filter(c => (!key || c[key]) && matches([c.name, c.creator, c.filePath, ...(c.tags || [])], term));
      $('libraryCountBadge').textContent = cards.length;
      spacer.style.position = 'relative';
      spacer.style.height = `${filtered.length * ROW_H}px`;
      viewport.scrollTop = 0;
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
      const frag = document.createDocumentFragment();
      for (let i = start; i < end; i++) {
        const c = filtered[i];
        const row = node('div', 'lib-row');
        row.style.cssText = `position:absolute;inset-inline:0;top:${i * ROW_H}px;height:${ROW_H}px;box-sizing:border-box`;
        const avatar = node('span', 'lib-avatar', [...c.name][0]);
        if (/\.png$/i.test(c.filePath)) {
          const img = node('img', 'lib-avatar');
          img.alt = '';
          img.onload = () => avatar.replaceChildren(img);
          img.src = `/api/cards/avatar${query(c.id)}`;
        }
        const info = node('div', 'lib-info');
        info.append(node('div', 'lib-title', c.name), node('div', 'lib-meta', [c.creator, c.spec].filter(Boolean).join(' · ')));
        row.append(avatar, info, node('div', 'lib-tags', (c.tags || []).join(' · ')),
          button('btn-start-card', '开始', () => create(c.id)));
        row.addEventListener('click', () => run(() => create(c.id)));
        frag.append(row);
      }
      spacer.replaceChildren(frag);
    }
    async function refreshCards() {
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
        chip.append(
          node('span', '', `${d.dirPath} (${d.cardCount})`),
          button('', '↻', () => mountDir(d.dirPath), '重新扫描该目录'),
          button('', '×', async () => {
            await api(`cards/dirs?dir=${encodeURIComponent(d.dirPath)}`, undefined, 'DELETE');
            await Promise.all([refreshCards(), loadDirs()]);
          }, '移除该目录')
        );
        bar.append(chip);
      }
      for (const cand of detected) {
        bar.append(button('dir-chip dir-chip-detected', `+ 一键挂载酒馆目录：${cand}`, () => mountDir(cand)));
      }
    }
    async function mountDir(dir) {
      if (scanBusy) return;
      scanBusy = true;
      $('scanStatusText').textContent = '正在扫描文件夹…';
      try {
        const { stats, indexed } = await api('cards/scan', { dir });
        await Promise.all([refreshCards(), loadDirs()]);
        $('scanStatusText').textContent = `已挂载 ${indexed} 张卡 · ${stats.elapsedMs} ms`;
        $('cacheStatusBadge').textContent = `已导入 ${indexed} 张卡`;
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
        $('cacheStatusBadge').textContent = msg;
      } finally { scanBusy = false; }
    }
    async function pickFiles() {
      const res = await api('cards/pick-files', {});
      if (res.fallback === 'files') {
        $('fallbackFileInput').click();
        return;
      }
      if (res.canceled || !res.imported?.length) return;
      await refreshCards();
      $('scanStatusText').textContent = `已导入 ${res.count} 张角色卡`;
      $('cacheStatusBadge').textContent = `已导入 ${res.count} 张卡`;
      if (res.imported.length === 1) await create(res.imported[0].id);
    }
    async function uploadFileList(fileList) {
      const valid = [...(fileList || [])].filter(f => /\.(png|json|charx)$/i.test(f.name));
      if (!valid.length) return;
      $('cacheStatusBadge').textContent = `正在导入 ${valid.length} 个文件…`;
      const fd = new FormData();
      for (const f of valid) fd.append('files', f, f.name);
      const r = await fetch('/api/cards/upload', { method: 'POST', body: fd });
      if (!r.ok) throw new Error(`上传失败：HTTP ${r.status}`);
      const data = await r.json();
      await refreshCards();
      const msg = `已导入 ${data.count} 张角色卡`;
      $('scanStatusText').textContent = msg;
      $('cacheStatusBadge').textContent = msg;
      if (data.imported?.length === 1) await create(data.imported[0].id);
    }

    function tab(name) {
      shell.classList.remove('right-collapsed');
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
    }
    function compile(list) {
      const out = [];
      for (const rule of list || []) {
        if (rule.disabled || rule.promptOnly || !rule.findRegex) continue;
        try {
          const raw = rule.findRegex;
          const m = raw.startsWith('/') && /^\/([\s\S]*)\/([a-z]*)$/i.exec(raw);
          if (raw.startsWith('/') && !m) continue;
          const tpl = String(rule.replaceString ?? '');
          out.push([new RegExp(m ? m[1] : raw, m ? m[2] : ''), tpl]);
        } catch { /* Invalid patterns do not invalidate the rest of the card. */ }
      }
      return out;
    }
    function safeReplace(input, re, tpl) {
      return input.replace(re, (match, ...rest) => {
        const groups = rest.slice(0, -2);
        return tpl
          .replace(/\{\{match\}\}/gi, () => match)
          .replace(/\$(\d)/g, (tok, d) => {
            const idx = Number(d) - 1;
            return idx >= 0 && idx < groups.length && groups[idx] !== undefined ? groups[idx] : tok;
          });
      });
    }
    function extract(content) {
      let text = String(content ?? '')
        .replace(/\{\{user\}\}|<user>/gi, () => settings?.userName || 'Player')
        .replace(/\{\{char\}\}|<char>/gi, () => detail?.summary?.name || '')
        .replace(/<UpdateVariables?>[\s\S]*?<\/UpdateVariables?>/gi, '');
      for (const [re, tpl] of rules) text = safeReplace(text, re, tpl);
      const payloads = [];
      const pattern = /```html[ \t]*\r?\n?([\s\S]*?)```|(?:<!doctype\s+html\b[^>]*>[\s\S]*?|<html\b[^>]*>)[\s\S]*?<\/html\s*>/gi;
      text = text.replace(pattern, (whole, fenced) => {
        payloads.push(fenced ?? whole);
        return '\n';
      });
      if (/<style\b/i.test(text) && /<div\b/i.test(text)) {
        const start = text.search(/<(?:style|div)\b/i);
        const ends = [...text.matchAll(/<\/(?:style|div|script)\s*>/gi)];
        const last = ends.at(-1);
        if (last && last.index > start) {
          const end = last.index + last[0].length;
          payloads.push(text.slice(start, end));
          text = text.slice(0, start) + text.slice(end);
        }
      }
      return { text: text.trim(), payloads };
    }
    function withBridge(html) {
      const storeSeed = active ? (frameStorageMap.get(active.id) || {}) : {};
      const meta = {
        user: settings?.userName || 'Player',
        char: detail?.summary?.name || 'Character',
        sessionId: active?.id || ''
      };
      const b = makeBridge(currVars, storeSeed, turns.length, meta);
      const head = /<head(?:\s[^>]*)?>/i;
      if (head.test(html)) return html.replace(head, m => m + b);
      const root = /<html(?:\s[^>]*)?>/i;
      if (root.test(html)) return html.replace(root, m => `${m}<head>${b}</head>`);
      return html.replace(/^(?:\s*<!doctype[^>]*>)?/i, m => m + b);
    }
    function syncCanvasVars() {
      const frame = inline ? inlineFrame : dock;
      if (frame?.contentWindow && !frame.hidden) {
        try { frame.contentWindow.postMessage({ type: 'pi-tavern-sync-vars', vars: currVars, msgCount: turns.length }, '*'); } catch {}
      }
    }
    function canvas(reveal = false) {
      inlineFrame?.remove();
      inlineFrame = null;
      frameTurn = null;
      dock.removeAttribute('srcdoc');
      dock.hidden = !artifact || inline;
      $('canvasLiveDot').classList.toggle('is-live', !!artifact);
      $('canvasLiveDot').classList.toggle('active', !!artifact);
      $('canvasEmptyState').hidden = !!artifact && !inline;
      $('canvasTitle').textContent = artifact ? `${detail.summary.name} · 前端面板` : '画布';
      $('btnCanvasInlineToggle').setAttribute('aria-pressed', String(inline));
      $('btnCanvasInlineToggle').textContent = inline ? '停靠到右侧' : '内联显示';
      if (!artifact) return;
      let frame = dock;
      if (inline) {
        inlineFrame = frame = node('iframe', 'artifact-frame inline-artifact');
        ($('messageList').lastElementChild || artifact.row).append(frame);
      } else if (reveal) tab('canvas');
      frame.title = $('canvasTitle').textContent;
      frame.setAttribute('sandbox', sandbox);
      frame.referrerPolicy = 'no-referrer';
      frame.srcdoc = withBridge(artifact.html);
      frameTurn = active.id;
    }
    function makeTraceNode(title, detailText) {
      const trace = node('details', 'tool-trace');
      const body = node('div', 'tool-trace-body');
      body.append(node('pre', '', detailText || ''));
      trace.append(node('summary', 'tool-trace-summary', title), body);
      return trace;
    }
    async function switchSwipe(turnId, nextIdx) {
      const res = await api('turns/swipe', { id: turnId, index: nextIdx });
      if (!res?.turn || !active) return;
      const idx = turns.findIndex(x => x.id === turnId);
      if (idx !== -1) turns[idx] = res.turn;
      await select(active.id, { session: active, turns }, greeting);
    }
    async function forkFromTurn(turnId) {
      if (!active) return;
      const res = await api('sessions/fork', { sessionId: active.id, upToTurnId: turnId });
      if (!res?.session) return;
      upsert(res.session);
      collapsed.delete(res.session.cardId);
      tree();
      await select(res.session.id, res);
    }
    async function deleteTurnItem(turnId) {
      if (!active) return;
      const res = await fetch(`/api/turns?id=${encodeURIComponent(turnId)}`, { method: 'DELETE' });
      if (!res.ok) return;
      await select(active.id);
    }
    function startEditTurn(row, proseEl, t) {
      if (row.querySelector('.turn-edit-area')) return;
      const area = node('textarea', 'turn-edit-area');
      area.value = t.content;
      const bar = node('div', 'msg-actions');
      bar.append(
        button('', '保存修改', async () => {
          const res = await fetch('/api/turns', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ id: t.id, content: area.value })
          });
          if (res.ok && active) await select(active.id);
        }),
        button('', '取消', () => { area.remove(); bar.remove(); proseEl.hidden = false; })
      );
      proseEl.hidden = true;
      proseEl.after(area, bar);
      area.focus();
    }
    function renderTurn(t, isLatestAssistant = false) {
      const user = t.role === 'user';
      const row = node('article', `msg-row msg-${user ? 'user' : 'assistant'}`);
      const { text, payloads } = extract(t.content);
      row.append(node('div', 'msg-meta', user ? (settings?.userName || '你') : detail.summary.name));
      let st = null;
      if (!user && t.stateJson) {
        try {
          st = JSON.parse(t.stateJson);
          for (const tr of st?.traces || []) {
            row.append(makeTraceNode(tr.title || tr.toolName, tr.detail || ''));
          }
        } catch { /* Ignore non-trace stateJson */ }
      }
      const proseEl = node('div', 'msg-prose', text);
      row.append(proseEl);
      for (const html of payloads) {
        const a = { row, html };
        row.append(button('artifact-chip', '前端面板已就绪 · 在右侧画布查看', () => {
          artifact = a;
          inline = false;
          canvas(true);
        }));
        artifact = a;
      }
      const actions = node('div', 'msg-actions');
      if (!user && st?.swipes?.length > 1) {
        const curIdx = st.swipeIndex ?? (st.swipes.length - 1);
        const pill = node('span', 'swipe-pill');
        pill.append(
          button('', '‹', () => switchSwipe(t.id, curIdx - 1)),
          node('span', '', `${curIdx + 1} / ${st.swipes.length}`),
          button('', '›', () => switchSwipe(t.id, curIdx + 1))
        );
        actions.append(pill);
      }
      if (!user && isLatestAssistant) {
        actions.append(button('', '↻ 重新生成', () => send('', false, true)));
      }
      if (t.id) {
        actions.append(
          button('', '编辑', () => startEditTurn(row, proseEl, t)),
          button('', '从此处分支', () => forkFromTurn(t.id)),
          button('', '删除', () => deleteTurnItem(t.id))
        );
      }
      if (actions.childNodes.length) row.append(actions);
      $('messageList').append(row);
      return payloads.length > 0;
    }
    const bottom = () => { $('messageViewport').scrollTop = $('messageViewport').scrollHeight; };

    function objectJSON(raw) {
      const obj = JSON.parse(raw || '{}');
      if (!obj || Array.isArray(obj) || typeof obj !== 'object') throw new Error('变量必须是 JSON 对象');
      return obj;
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
      syncCanvasVars();
    }
    async function saveVars() {
      if (!active || varsBusy) return;
      const id = active.id, next = objectJSON($('varsEditor').value);
      const varsJson = JSON.stringify(next);
      varsBusy = $('btnApplyVars').disabled = true;
      try {
        await api('sessions/vars', { sessionId: id, varsJson });
        if (active?.id !== id) return;
        active.varsJson = varsJson;
        prevVars = currVars;
        currVars = next;
        diff();
      } finally { varsBusy = $('btnApplyVars').disabled = false; }
    }
    function lore() {
      const q = lower($('loreFilterInput').value.trim());
      const list = $('inspectorLoreList');
      list.replaceChildren();
      for (const e of detail?.loreEntries || []) {
        if (!matches([e.comment, e.preview, ...(e.keys || [])], q)) continue;
        const item = node('div', 'lore-item');
        item.append(node('span', e.constant ? 'badge-const' : 'badge-key', e.constant ? '[常驻]' : '[关键词]'),
          node('strong', '', e.comment || `#${e.uid}`), node('small', '', ` ${e.charLength ?? 0} 字 · ${(e.keys || []).join(', ')}`),
          node('p', '', e.preview));
        list.append(item);
      }
    }
    function inspector() {
      $('inspectorMeta').textContent = detail ? JSON.stringify(detail.summary, null, 2) : '';
      const prompts = $('inspectorPrompts'), regex = $('inspectorRegexList');
      prompts.replaceChildren();
      regex.replaceChildren();
      if (detail) {
        for (const key of ['description', 'personality', 'scenario', 'systemPrompt', 'firstMessage']) {
          if (detail[key]) prompts.append(node('strong', '', key), node('p', '', detail[key]));
        }
        for (const r of detail.regexScripts || []) regex.append(node('div', 'regex-item',
          `${r.disabled ? '[禁用] ' : ''}${r.scriptName || 'Regex'} · ${r.findRegex}`));
      }
      lore();
    }
    function chrome() {
      $('breadcrumbCard').textContent = detail?.summary.name || 'Pi-Tavern';
      $('breadcrumbThread').textContent = active?.title || '工作台';
      $('emptyWorkspace').hidden = !!active;
      $('greetingSwitcher').hidden = !greetings.length;
      $('greetingLabel').textContent = `开场白 ${greetings.length ? greeting + 1 : 0} / ${greetings.length}`;
      $('btnPrevGreeting').disabled = $('btnNextGreeting').disabled = greetings.length < 2;
      const btnSend = $('btnSend');
      btnSend.disabled = !active;
      btnSend.textContent = sending ? '■ 停止' : '↑ 发送';
    }
    function clear() {
      generation++;
      active = detail = artifact = null;
      greetings = turns = [];
      prevVars = currVars = {};
      greeting = 0;
      $('messageList').replaceChildren();
      $('composerInput').value = '';
      chrome(); canvas(); inspector(); diff(); tree();
    }
    async function select(id, loaded, index, token = ++generation) {
      const data = loaded || await api(`sessions/detail${query(id)}`);
      if (token !== generation) return;
      const result = await api(`cards/detail${query(data.session.cardId)}`);
      if (token !== generation) return;
      active = data.session;
      upsert(active);
      detail = result.card;
      turns = data.turns || [];
      greetings = result.greetings || [detail.firstMessage, ...(detail.altGreetings || [])].filter(Boolean);
      greeting = index ?? greetingIndices.get(id) ?? active.greetingIndex ?? greetings.indexOf(turns.find(t => t.role === 'assistant')?.content);
      greeting = Math.max(0, Math.min(greeting, greetings.length - 1));
      greetingIndices.set(id, greeting);
      rules = compile(detail.regexScripts);
      try { currVars = objectJSON(active.varsJson); } catch { currVars = {}; }
      prevVars = {};
      artifact = null;
      $('messageList').replaceChildren();
      $('composerInput').value = '';
      const lastAssistIdx = turns.findLastIndex(t => t.role === 'assistant');
      turns.forEach((t, idx) => renderTurn(t, idx === lastAssistIdx && idx > 0));
      chrome(); inspector(); diff(); tree(); canvas(true); bottom();
      $('cacheStatusBadge').textContent = '已就绪';
    }
    async function create(cardId, index = 0) {
      const token = ++generation;
      const name = cards.find(c => c.id === cardId)?.name || detail?.summary.name || cardId;
      const data = await api('sessions', { cardId, title: `${name} · 开场白 ${index + 1}`, greetingIndex: index });
      upsert(data.session);
      greetingIndices.set(data.session.id, index);
      collapsed.delete(cardId);
      tree();
      if (token === generation) {
        closeModal();
        await select(data.session.id, data, index, token);
      }
    }
    function switchGreeting(delta) {
      if (!active || greetings.length < 2) return;
      const i = (greeting + delta + greetings.length) % greetings.length;
      const s = recent().find(s => s.cardId === active.cardId && (greetingIndices.get(s.id) ?? s.greetingIndex) === i);
      return s ? select(s.id, null, i) : create(active.cardId, i);
    }
    function populateModelSelects(models, preferred) {
      const list = [...new Set([...(models || []), preferred].filter(Boolean))];
      if (!list.length) list.push('gemini-4-carbon');
      for (const sel of [$('modelSelect'), $('cfgDefaultModel')]) {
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
    function renderPresetSelect(activeName) {
      const sel = $('cfgPresetSelect');
      if (!sel) return;
      const blank = node('option', '', '-- 自定义 / 未选预设 --');
      blank.value = '';
      sel.replaceChildren(blank, ...presets.map(p => {
        const opt = node('option', '', p.name);
        opt.value = p.name;
        return opt;
      }));
      sel.value = presets.some(p => p.name === activeName) ? activeName : '';
    }
    async function loadSettings() {
      const [res, pres] = await Promise.all([api('settings'), api('presets').catch(() => ({ presets: [] }))]);
      settings = res.settings || {};
      presets = pres.presets || [];
      populateModelSelects(settings.models, settings.defaultModel);
      renderPresetSelect(settings.activePresetName || '');
      $('cfgProviderType').value = settings.providerType || 'openai';
      $('cfgBaseUrl').value = settings.baseUrl || '';
      $('cfgApiKey').value = '';
      $('cfgKeyHint').textContent = settings.hasApiKey ? '（已存密钥）' : '（未设密钥）';
      $('cfgTemperature').value = settings.temperature ?? 0.85;
      $('cfgUserName').value = settings.userName || 'Player';
      $('cfgUserPersona').value = settings.userPersona || '';
      $('cfgStylePrompt').value = settings.stylePrompt || '';
      $('cfgZhuyinCodec').checked = !!settings.enableZhuyinCodec;
    }
    function openSettings() {
      settingsModal.hidden = false;
      $('settingsStatusText').textContent = '';
      run(loadSettings);
    }
    function closeSettings() {
      settingsModal.hidden = true;
    }
    async function fetchUpstreamModels() {
      $('settingsStatusText').textContent = '正在拉取模型列表…';
      const res = await api('settings/models', {
        providerType: $('cfgProviderType').value,
        baseUrl: $('cfgBaseUrl').value.trim(),
        apiKey: $('cfgApiKey').value.trim()
      });
      populateModelSelects(res.models, $('cfgDefaultModel').value);
      $('settingsStatusText').textContent = `已拉取 ${res.models?.length || 0} 个模型`;
    }
    async function saveSettingsForm() {
      const currentModels = [...$('cfgDefaultModel').options].map(o => o.value);
      const payload = {
        providerType: $('cfgProviderType').value,
        baseUrl: $('cfgBaseUrl').value.trim(),
        apiKey: $('cfgApiKey').value.trim(),
        defaultModel: $('cfgDefaultModel').value,
        models: currentModels,
        temperature: Number($('cfgTemperature').value) || 0.85,
        userName: $('cfgUserName').value.trim() || 'Player',
        userPersona: $('cfgUserPersona').value,
        activePresetName: $('cfgPresetSelect').value,
        stylePrompt: $('cfgStylePrompt').value,
        enableZhuyinCodec: $('cfgZhuyinCodec').checked
      };
      const res = await api('settings', payload);
      settings = res.settings;
      populateModelSelects(settings.models, settings.defaultModel);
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
      $('settingsStatusText').textContent = `已导入并应用预设：${settings.activePresetName}`;
    }
    async function send(content, fromComposer = false, regenerate = false, triggerExisting = false) {
      if (sending) {
        if (!triggerExisting) abortCtrl?.abort();
        return;
      }
      const text = String(content ?? '').trim();
      if ((!text && !regenerate && !triggerExisting) || !active) return;

      sending = true;
      abortCtrl = new AbortController();
      prevVars = structuredClone(currVars);
      const id = active.id;
      const model = $('modelSelect').value || settings?.defaultModel || '';
      chrome();
      $('cacheStatusBadge').textContent = '思考与生成中…';

      // Optimistically render user bubble immediately when typing from composer or /send
      if (!regenerate && !triggerExisting && text) {
        renderTurn({ role: 'user', content: text });
        bottom();
      }
      // On regenerate, hide the old bubble temporarily until the new swipe candidate arrives
      if (regenerate && turns.length > 1 && turns.at(-1).role === 'assistant') {
        $('messageList').lastElementChild?.remove();
      }
      if (fromComposer && $('composerInput').value === content) $('composerInput').value = '';

      let assistRow = null, traceSlot = null, proseNode = null;
      let streamedRaw = '', rafPending = 0;
      const ensureAssistantRow = () => {
        if (assistRow) return;
        assistRow = node('article', 'msg-row msg-assistant');
        traceSlot = node('div', 'msg-traces');
        proseNode = node('div', 'msg-prose', '');
        assistRow.append(node('div', 'msg-meta', detail?.summary.name || '角色'), traceSlot, proseNode);
        $('messageList').append(assistRow);
        bottom();
      };
      const flushProse = () => {
        rafPending = 0;
        if (!proseNode) return;
        proseNode.textContent = streamedRaw;
        bottom();
      };

      try {
        const res = await fetch('/api/chat/stream', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ sessionId: id, content: (regenerate || triggerExisting) ? '' : text, model, regenerate }),
          signal: abortCtrl.signal
        });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);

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
            if (id !== active?.id) continue;

            if (ev.type === 'user_turn' && ev.turn) {
              if (!turns.some(t => t.id === ev.turn.id)) {
                turns.push(ev.turn);
                renderTurn(ev.turn);
              }
              ensureAssistantRow();
            } else if (ev.type === 'tool_trace') {
              ensureAssistantRow();
              traceSlot.append(makeTraceNode(ev.toolTitle || ev.toolName, ev.toolDetail || ''));
              bottom();
            } else if (ev.type === 'vars_updated' && ev.varsJson) {
              active.varsJson = ev.varsJson;
              prevVars = currVars;
              try { currVars = objectJSON(ev.varsJson); } catch {}
              diff();
            } else if (ev.type === 'delta' && ev.delta) {
              ensureAssistantRow();
              streamedRaw += ev.delta;
              if (!rafPending) rafPending = requestAnimationFrame(flushProse);
            } else if (ev.type === 'usage' && ev.promptTokens) {
              const k = (ev.promptTokens / 1000).toFixed(1);
              $('cacheStatusBadge').textContent = ev.cachedTokens > 0
                ? `缓存 ${ev.cacheRatio.toFixed(1)}% (${k}k)`
                : `输入 ${k}k tokens`;
            } else if (ev.type === 'done' && ev.turn) {
              if (rafPending) { cancelAnimationFrame(rafPending); rafPending = 0; }
              assistRow?.remove();
              assistRow = null;
              const prevArtifactHtml = artifact?.html || null;
              const existIdx = turns.findIndex(x => x.id === ev.turn.id);
              if (existIdx !== -1) turns[existIdx] = ev.turn;
              else turns.push(ev.turn);
              // Fetch latest turns so newly created user turn IDs are synced cleanly
              const refreshed = await api(`sessions/detail?id=${encodeURIComponent(id)}`).catch(() => null);
              if (refreshed?.turns) turns = refreshed.turns;
              $('messageList').replaceChildren();
              const lastAssistIdx = turns.findLastIndex(t => t.role === 'assistant');
              turns.forEach((t, idx) => renderTurn(t, idx === lastAssistIdx && idx > 0));
              if (artifact && artifact.html !== prevArtifactHtml) canvas(true);
              else syncCanvasVars();
              active.updatedAt = ev.turn.createdAt || Date.now();
              upsert(active);
              tree();
              bottom();
              if ($('cacheStatusBadge').textContent.startsWith('思考')) $('cacheStatusBadge').textContent = '已完成';
            } else if (ev.type === 'error') {
              throw new Error(ev.error || '生成中断');
            }
          }
        }
      } catch (err) {
        if (err.name === 'AbortError') {
          $('cacheStatusBadge').textContent = '已手动停止';
        } else {
          $('cacheStatusBadge').textContent = `错误：${err.message}`;
          if (proseNode && !streamedRaw) proseNode.textContent = `[请求失败] ${err.message}`;
        }
      } finally {
        sending = false;
        abortCtrl = null;
        chrome();
      }
    }
    let autoTriggerTimer = 0;
    window.addEventListener('message', e => {
      const frame = inline ? inlineFrame : dock;
      if (!artifact || !active || frameTurn !== active.id || !frame || e.origin !== 'null' || e.source !== frame.contentWindow) return;
      const d = e.data;
      const ack = result => {
        if (d?.reqId) {
          try { frame.contentWindow.postMessage({ type: 'pi-tavern-ack', reqId: d.reqId, result: result ?? true }, '*'); } catch {}
        }
      };
      if (d?.type === 'pi-tavern-storage' && d.entries && typeof d.entries === 'object') {
        frameStorageMap.set(active.id, d.entries);
        return;
      }
      if (d?.type === 'pi-tavern-stop') {
        if (sending) abortCtrl?.abort();
        ack(true);
        return;
      }
      if (d?.type === 'pi-tavern-send' && typeof d.text === 'string') {
        clearTimeout(autoTriggerTimer);
        ack(true);
        run(() => send(d.text));
        return;
      }
      if (d?.type === 'pi-tavern-vars' && d.vars && typeof d.vars === 'object') {
        const varsJson = JSON.stringify(d.vars);
        active.varsJson = varsJson;
        prevVars = currVars;
        currVars = d.vars;
        diff();
        run(async () => {
          await api('sessions/vars', { sessionId: active.id, varsJson });
          ack(currVars);
        });
        return;
      }
      if (d?.type === 'pi-tavern-create-msgs' && Array.isArray(d.msgs)) {
        run(async () => {
          let addedUser = false;
          for (const m of d.msgs) {
            const role = m?.role === 'assistant' || m?.role === 'system' ? m.role : 'user';
            const content = String(m?.message ?? m?.mes ?? m?.content ?? '').trim();
            if (!content) continue;
            const res = await api('sessions/turn', { sessionId: active.id, role, content });
            if (res?.turn) {
              turns.push(res.turn);
              renderTurn(res.turn, false);
              bottom();
              if (role === 'user') addedUser = true;
            }
          }
          ack(true);
          // Fallback: if card doesn't explicitly call /trigger within 400ms after creating a user turn, auto-generate
          if (addedUser) {
            clearTimeout(autoTriggerTimer);
            autoTriggerTimer = setTimeout(() => {
              if (!sending) run(() => send('', false, false, true));
            }, 400);
          }
        });
        return;
      }
      if (d?.type === 'pi-tavern-trigger') {
        clearTimeout(autoTriggerTimer);
        ack(true);
        run(() => send('', false, false, true));
        return;
      }
      if (d?.type === 'pi-tavern-slash' && typeof d.cmd === 'string') {
        const cmd = d.cmd.trim();
        if (/^\/(trigger|continue)\b/i.test(cmd)) {
          clearTimeout(autoTriggerTimer);
          ack(true);
          run(() => send('', false, false, true));
          return;
        }
        const m = /^\/(?:send|sendas\s+\S+)\s+([\s\S]+)$/i.exec(cmd);
        if (m) {
          clearTimeout(autoTriggerTimer);
          ack(true);
          run(() => send(m[1]));
          return;
        }
        ack(true);
      }
    });
    $('composerForm').addEventListener('submit', e => {
      e.preventDefault();
      run(() => send($('composerInput').value, true));
    });
    $('composerInput').addEventListener('keydown', e => {
      if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        $('composerForm').requestSubmit();
      }
    });
    for (const id of ['btnNewThread', 'btnOpenLibrary', 'btnEmptyPickCard']) on(id, 'click', () => openModal());
    for (const id of ['btnImportDir', 'btnEmptyScanDir', 'btnPickFolder']) on(id, 'click', pickFolder);
    for (const id of ['btnImportFiles', 'btnEmptyPickFiles', 'btnPickFiles']) on(id, 'click', pickFiles);
    on('fallbackFileInput', 'change', e => { const files = e.target.files; run(() => uploadFileList(files)); e.target.value = ''; });
    on('fallbackDirInput', 'change', e => { const files = e.target.files; run(() => uploadFileList(files)); e.target.value = ''; });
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
      if (!e.dataTransfer?.files?.length) return;
      e.preventDefault();
      dragDepth = 0;
      dropOverlay.hidden = true;
      run(() => uploadFileList(e.dataTransfer.files));
    });
    on('modalCloseBtn', 'click', closeModal);
    modal.addEventListener('click', e => { if (e.target === modal) closeModal(); });
    on('btnOpenSettings', 'click', openSettings);
    on('settingsCloseBtn', 'click', closeSettings);
    settingsModal.addEventListener('click', e => { if (e.target === settingsModal) closeSettings(); });
    on('btnFetchModels', 'click', fetchUpstreamModels);
    on('btnSaveSettings', 'click', saveSettingsForm);
    on('btnImportPreset', 'click', () => $('presetFileInput').click());
    on('presetFileInput', 'change', e => { const files = e.target.files; run(() => uploadPresets(files)); e.target.value = ''; });
    on('cfgPresetSelect', 'change', e => {
      const found = presets.find(p => p.name === e.target.value);
      if (found) {
        $('cfgStylePrompt').value = found.stylePrompt;
        if (found.temperature > 0) $('cfgTemperature').value = found.temperature;
      }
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
        $('cfgProviderType').value = map[0];
        $('cfgBaseUrl').value = map[1];
        run(fetchUpstreamModels);
      });
    }
    on('sidebarSearch', 'input', tree);
    on('libSearchInput', 'input', applyFilter);
    on('loreFilterInput', 'input', lore);
    on('btnApplyVars', 'click', saveVars);
    on('btnPrevGreeting', 'click', () => switchGreeting(-1));
    on('btnNextGreeting', 'click', () => switchGreeting(1));
    on('btnCanvasReload', 'click', () => canvas(true));
    on('btnCanvasInlineToggle', 'click', () => { inline = !inline; canvas(true); bottom(); });
    on('btnToggleLeft', 'click', () => shell.classList.toggle('left-collapsed'));
    on('btnToggleRight', 'click', () => shell.classList.toggle('right-collapsed'));
    on('btnCloseRight', 'click', () => shell.classList.add('right-collapsed'));
    try { shell.dataset.theme = localStorage.getItem('pi-tavern-theme') === 'light' ? 'light' : 'dark'; } catch { shell.dataset.theme = 'dark'; }
    on('btnThemeToggle', 'click', () => {
      shell.dataset.theme = shell.dataset.theme === 'dark' ? 'light' : 'dark';
      try { localStorage.setItem('pi-tavern-theme', shell.dataset.theme); } catch { /* Persistence unavailable. */ }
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
    document.addEventListener('keydown', e => {
      if (e.isComposing) return;
      if (e.key === 'Escape') { closeModal(); closeSettings(); }
      if (!(e.ctrlKey || e.metaKey) || e.altKey) return;
      if (lower(e.key) === 'k') { e.preventDefault(); openModal(); }
      if (lower(e.key) === 'b') { e.preventDefault(); shell.classList.toggle('left-collapsed'); }
    });
    const resizer = $('rightResizer');
    resizer.style.touchAction = 'none';
    resizer.addEventListener('pointerdown', e => {
      if (e.button !== 0) return;
      e.preventDefault();
      resizer.setPointerCapture(e.pointerId);
    });
    resizer.addEventListener('pointermove', e => {
      if (!resizer.hasPointerCapture(e.pointerId)) return;
      const box = shell.getBoundingClientRect();
      const width = `${Math.min(box.width * 0.75, Math.max(240, box.right - e.clientX))}px`;
      shell.style.setProperty('--right-width', width);
      shell.style.setProperty('--right-pane-width', width);
      $('rightPane').style.width = width;
      $('rightPane').style.flexBasis = width;
    });
    clear();
    run(async () => {
      await loadSettings().catch(() => {});
      const [library, history] = await Promise.all([api('cards'), api('sessions')]);
      cards = library.cards || [];
      sessions = history.sessions || [];
      applyFilter();
      tree();
      if (sessions.length) await select(recent()[0].id);
      else if (cards.length) await create((cards.find(c => c.hasRegexHtml) || cards[0]).id);
    });
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init, { once: true });
  else init();
})();
