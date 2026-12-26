import {parseMvuCommands} from './mvu-commands.js';
import {applyMvuCommand} from './mvu-apply.js';

// Keep the preview in the originating sandbox. Never hand card URLs or HTML
// to the trusted parent, or reload the panel to change its size.
function installPanelPreview(resize) {
  let preview = null;
  window.addEventListener('click', event => {
    const target = event.target;
    if (preview || event.defaultPrevented || !(target instanceof Element)) return;
    const img = target.closest('img');
    const interactive = target.closest('a,button,label,summary,[onclick],[role=button],input,[contenteditable]');
    if (!event.altKey && (interactive || !img || img.onclick || getComputedStyle(img).cursor === 'pointer')) return;
    let content;
    if (img?.naturalWidth && (event.altKey || Math.max(img.clientWidth, img.clientHeight) >= 100)) {
      content = document.createElement('img');
      content.alt = img.alt;
      content.referrerPolicy = img.referrerPolicy;
      content.src = img.currentSrc;
    } else if (event.altKey) {
      // Some status bars use a cropped CSS backdrop instead of an img.
      for (let el = target; el; el = el.parentElement) {
        const background = getComputedStyle(el).backgroundImage;
        if (!background.includes('url(')) continue;
        content = document.createElement('div');
        content.style.background = `${background} center / contain no-repeat`;
        break;
      }
    }
    if (!content) return;
    const dialog = document.createElement('dialog');
    dialog.setAttribute('aria-label', '查看完整图片');
    dialog.style.cssText = 'position:fixed;inset:0;width:100%;max-width:none;height:100%;max-height:none;margin:0;padding:0;border:0;background:#131315;color:white;cursor:zoom-out';
    content.style.cssText += ';display:block;width:100%;height:100%;object-fit:contain;max-height:none;border-radius:0;margin:0';
    const close = document.createElement('button');
    close.type = 'button';
    close.textContent = '收起图片';
    close.style.cssText = 'position:absolute;top:10px;right:10px; padding:6px 12px;background:#29292d;color:white;border:1px solid #777;border-radius:6px;cursor:pointer';
    dialog.append(content, close);
    dialog.addEventListener('click', () => dialog.close());
    dialog.addEventListener('close', () => {
      dialog.remove();
      preview = null;
      resize(false);
    });
    document.body.append(dialog);
    preview = dialog;
    dialog.showModal();
    resize(true);
  });
}

// This runs inside srcdoc. Only expand rendered text: the stored value, code,
// input controls and templates must stay literal even on a subsequent write.
function watchPanelText(meta) {
  const rendered = new WeakMap();
  const expand = text => {
    const value = text.data;
    if (!value.includes('{{') || rendered.get(text) === value) return;
    if (!text.parentElement || text.parentElement.closest('script,style,template,pre,code,textarea,select,[contenteditable]')) return;
    const next = value.replace(/\{\{\s*(user|char)\s*\}\}/gi, (_, key) => meta[key.toLowerCase()] ?? _);
    if (next === value) return;
    rendered.set(text, next);
    text.data = next;
  };
  function scan(node) {
    if (node.nodeType === Node.TEXT_NODE) return expand(node);
    const iter = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
    while (iter.nextNode()) expand(iter.currentNode);
  }
  const watch = () => {
    if (!document.body) return;
    scan(document.body);
    new MutationObserver(records => {
      for (const rec of records) {
        if (rec.type === 'characterData') expand(rec.target);
        else rec.addedNodes.forEach(scan);
      }
    }).observe(document.body, { childList: true, characterData: true, subtree: true });
  };
  document.addEventListener('DOMContentLoaded', watch, { once: true });
}

/* Sandboxed TavernHelper/SillyTavern host bridge document builder. */
const normalizeMessagePage = page => {
  if (!page || typeof page !== 'object' || Array.isArray(page)) return null;
  if (page.turnId === undefined || page.turnId === null || page.turnId === '') return null;
  const slot = page.slot, revision = page.revision;
  if (typeof slot !== 'number' || !Number.isInteger(slot) || slot < 0) return null;
  if (typeof revision !== 'number' || !Number.isInteger(revision) || revision < 0) return null;
  if (page.value !== undefined && page.value !== null && (typeof page.value !== 'object' || Array.isArray(page.value))) return null;
  const origin = typeof page.origin === 'string' ? page.origin : 'missing';
  const value = page.value || {};
  return { turnId: page.turnId, slot, revision, origin, value };
};
export const makeBridge = (varsObj, storeSeed, msgCount, metaObj, opts = {}) => {
      const bridgeCfg = {
        vars: varsObj || { stat_data: {} },
        seed: storeSeed || {},
        msgCount: Number.isFinite(Number(msgCount)) ? Number(msgCount) : 0,
        meta: metaObj || { user: 'Player', char: 'Character', sessionId: '' },
        turns: Array.isArray(opts.turns) ? opts.turns : [],
        worldbookEntries: Array.isArray(opts.worldbookEntries) ? opts.worldbookEntries : [],
        scriptId: opts.scriptId || '',
        scriptName: opts.scriptName || '',
        buttons: Array.isArray(opts.buttons) ? opts.buttons : [],
        isInline: !!opts.isInline,
        blockIdx: Number.isFinite(opts.blockIdx) ? opts.blockIdx : -1,
        frameKey: opts.frameKey || '',
        messageId: typeof opts.messageId === 'number' && Number.isFinite(opts.messageId) ? opts.messageId : -1,
        iframeName: typeof opts.iframeName === 'string' ? opts.iframeName : '',
        messagePage: normalizeMessagePage(opts.messagePage),
        messageViews: opts.isHost && opts.messagePage && Array.isArray(opts.messageViews)
          ? opts.messageViews.map(({turnId,slot,value})=>({turnId,slot,value})) : [],
        messageDocument: opts.messageDocument || null,
        roleName: opts.isHost ? 'script-host' : (opts.isInline ? 'inline-frame' : 'canvas-frame')
      };
      return `<script>(()=>{
      const cfg=${JSON.stringify(bridgeCfg).replace(/</g,'\\u003c')};
      const __ptNativeParent=window.parent;
      const seed=cfg.seed||{};
      const mk=(sync)=>{
        const m=new Map(Object.entries(sync?seed:{}));
        const push=()=>{if(sync)__ptNativeParent.postMessage({type:'pi-tavern-storage',entries:Object.fromEntries(m)},'*')};
        return{getItem:k=>m.has(String(k))?m.get(String(k)):null,setItem:(k,v)=>{m.set(String(k),String(v));push()},removeItem:k=>{m.delete(String(k));push()},clear:()=>{m.clear();push()},key:i=>[...m.keys()][i]??null,get length(){return m.size}};
      };
      try{window.localStorage.getItem('_pt')}catch{try{Object.defineProperty(window,'localStorage',{value:mk(true)});Object.defineProperty(window,'sessionStorage',{value:mk(false)})}catch{}}
      window.__VUE_PROD_DEVTOOLS__=true;
      window.__VUE_OPTIONS_API__=true;
      window.__VUE_PROD_HYDRATION_MISMATCH_DETAILS__=false;
      const panelVars=value=>value?.stat_data ? value : {stat_data:value||{}};
      window.__ptVars=panelVars(cfg.vars);
      let committedVars=structuredClone(window.__ptVars);
      window.__ptMeta=cfg.meta;
      (${watchPanelText.toString()})(cfg.meta);
      const varsEqual=window._?.isEqual || ((a,b)=>JSON.stringify(a)===JSON.stringify(b));
      window.__ptMsgCount=cfg.msgCount;
      window.__ptTurns=cfg.turns;
      window.__ptLore=cfg.worldbookEntries;
      window.__ptScriptId=cfg.scriptId;
      window.__ptButtons=cfg.buttons;
      let pageState=cfg.messagePage?{turnId:cfg.messagePage.turnId,slot:cfg.messagePage.slot,revision:cfg.messagePage.revision,origin:cfg.messagePage.origin,value:structuredClone(cfg.messagePage.value??{})}:null;
      const storedPages=new Map(cfg.messageViews.map(p=>[p.turnId+':'+p.slot,p.value]));
      const pageValueCopy=()=>structuredClone(pageState?.value??{});
      let reqSeq=0;
      const pending=new Map();
      const askParent=(payload,timeoutMs=15000)=>new Promise(resolve=>{
        const reqId='pt_'+(++reqSeq)+'_'+Date.now();
        const timer=setTimeout(()=>{pending.delete(reqId);resolve(null)},timeoutMs);
        pending.set(reqId,(res)=>{clearTimeout(timer);resolve(res)});
        try{__ptNativeParent.postMessage({...payload,reqId,role:cfg.roleName,scriptId:cfg.scriptId,blockIdx:cfg.blockIdx},'*')}catch(e){clearTimeout(timer);pending.delete(reqId);resolve(null)}
      });
      const listeners=new Map();
      const emitLocalEvent=(ev,...args)=>{for(const fn of [...(listeners.get(ev)||[])]){try{fn(...args)}catch(err){console.error(err)}}};
      const globalResolvers=new Map();
      const globals=new Map();
      window.tavern_events={
        MESSAGE_RECEIVED:'message_received',
        MESSAGE_SENT:'message_sent',
        MESSAGE_UPDATED:'message_updated',
        MESSAGE_EDITED:'message_edited',
        MESSAGE_DELETED:'message_deleted',
        MESSAGE_SWIPED:'message_swiped',
        CHAT_CHANGED:'chat_id_changed',
        GENERATION_STARTED:'generation_started',
        GENERATION_ENDED:'generation_ended',
        GENERATION_STOPPED:'generation_stopped',
        WORLDINFO_UPDATED:'worldinfo_updated'
      };
      window.iframe_events={
        MESSAGE_IFRAME_RENDER_STARTED:'message_iframe_render_started',
        MESSAGE_IFRAME_RENDER_ENDED:'message_iframe_render_ended'
      };
      window.eventOn=(ev,fn)=>{if(!listeners.has(ev))listeners.set(ev,[]);const list=listeners.get(ev);list.push(fn);return{stop:()=>{const i=list.indexOf(fn);if(i!==-1)list.splice(i,1)}}};
      window.eventOnce=(ev,fn)=>{let h;h=window.eventOn(ev,(...a)=>{h.stop();return fn(...a)});return h};
      window.eventMakeLast=window.eventOn;
      window.eventMakeFirst=(ev,fn)=>{if(!listeners.has(ev))listeners.set(ev,[]);listeners.get(ev).unshift(fn);return{stop:()=>{}}};
      window.eventEmit=(ev,...args)=>{
        for(const fn of [...(listeners.get(ev)||[])]){try{fn(...args)}catch(e){console.error(e)}}
        if(!ev.startsWith('pt_local_')){
          try{__ptNativeParent.postMessage({type:'pi-tavern-relay-event',eventName:ev,args:JSON.parse(JSON.stringify(args))},'*')}catch{}
        }
      };
      window.eventEmitAndWait=async(ev,...args)=>{
        for(const fn of [...(listeners.get(ev)||[])]){try{await fn(...args)}catch(e){console.error(e)}}
        if(!ev.startsWith('pt_local_')){
          try{__ptNativeParent.postMessage({type:'pi-tavern-relay-event',eventName:ev,args:JSON.parse(JSON.stringify(args))},'*')}catch{}
        }
      };
      window.eventRemoveListener=(ev,fn)=>{const list=listeners.get(ev);if(!list)return;const i=list.indexOf(fn);if(i!==-1)list.splice(i,1)};
      window.eventClearAll=()=>listeners.clear();
      window.eventClearEvent=(ev)=>listeners.delete(ev);
      window.eventOnButton=(name,fn)=>window.eventOn(window.getButtonEvent(name),fn);
      window.getButtonEvent=(name)=>\`script_button_\${cfg.scriptId}_\${String(name??'')}\`;
      window.getScriptId=()=>{
        if(cfg.scriptId)return cfg.scriptId;
        const name=window.getIframeName();
        if(!name.startsWith('TH-script--'))throw new Error('你只能在脚本 iframe 内获取 getScriptId!');
        return name.replace(/^TH-script--.+--/,'');
      };
      window.getScriptName=()=>cfg.scriptName||'';
      window.getScriptButtons=()=>structuredClone(window.__ptButtons||[]);
      window.replaceScriptButtons=(buttons)=>{window.__ptButtons=Array.isArray(buttons)?buttons:[];__ptNativeParent.postMessage({type:'pi-tavern-script-buttons',scriptId:cfg.scriptId,buttons:window.__ptButtons},'*')};
      window.updateScriptButtonsWith=(fn)=>{const next=fn(window.getScriptButtons());if(Array.isArray(next))window.replaceScriptButtons(next);return window.getScriptButtons()};
      window.appendInexistentScriptButtons=(btns)=>{const cur=window.getScriptButtons();const add=(Array.isArray(btns)?btns:[]).filter(b=>!cur.some(c=>c.name===b.name));if(add.length)window.replaceScriptButtons([...cur,...add])};
      window.initializeGlobal=(name,val)=>{globals.set(name,val);try{window[name]=val}catch{};const ws=globalResolvers.get(name)||[];globalResolvers.delete(name);ws.forEach(r=>r(val));window.eventEmit('pt_global_initialized_'+name,val)};
      window.waitGlobalInitialized=(name)=>new Promise(resolve=>{if(globals.has(name))return resolve(globals.get(name));if(window[name]!==undefined)return resolve(window[name]);if(!globalResolvers.has(name))globalResolvers.set(name,[]);globalResolvers.get(name).push(resolve)});
      window.getMessageId=(iframeName)=>{
        const match=String(iframeName??'').match(/^TH-message--(\\d+)--\\d+(?:_\\d+)?$/);
        if(!match)throw Error('获取 '+iframeName+' 所在楼层 id 时出错: 不要对全局脚本 iframe 调用 getMessageId!');
        return parseInt(match[1],10);
      };
      window.getIframeName=()=>{
        if(cfg.iframeName)return cfg.iframeName;
        if(window.name)return window.name;
        let id='';
        try{id=window.frameElement?.id||''}catch{}
        if(id)return id;
        throw new TypeError('Cannot resolve iframe name before the iframe is attached');
      };
      window.getCurrentMessageId=()=>{
        const own=cfg.messageId;
        if(typeof own==='number'&&Number.isFinite(own)&&own>=0)return own;
        return window.getMessageId(window.getIframeName());
      };
      window.getLastMessageId=()=>Math.max(0,window.__ptMsgCount-1);
      window.substitudeMacros=s=>String(s??'').replace(/\\{\\{\\s*(user|char|lastMessageId)\\s*\\}\\}|<(user|char)>/gi,(_,a,b)=>{
        const key=(a||b).toLowerCase();
        return key==='lastmessageid'?String(window.getLastMessageId()):window.__ptMeta[key];
      });
      window.substituteMacros=window.substitudeMacros;
      const parseTurnState=(t)=>{if(t&&t.stateJson){try{return JSON.parse(t.stateJson)||{}}catch{}}return{}};
      const parseSnapshotVars=(raw)=>{
        if(typeof raw!=='string'||!raw.trim())return null;
        try{const v=JSON.parse(raw);return v&&typeof v==='object'&&!Array.isArray(v)?v:null}catch{return null}
      };
      const messageSwipeIndex=(st,swipes)=>{
        const id=Number(st.swipeIndex);
        return Number.isInteger(id)&&id>=0&&id<swipes.length?id:0;
      };
      // A turn's root may be its only committed snapshot on older saves.
      const swipeVars=(st,selected,index)=>parseSnapshotVars(st.swipes?.[index]?.postVarsJson)
        ?? (index===selected?parseSnapshotVars(st.postVarsJson):null) ?? {};
      const resolveMessageTarget=(option)=>{
        const list=Array.isArray(window.__ptTurns)?window.__ptTurns:[];
        const total=list.length;
        const rawId=option?.message_id;
        const requested=rawId===undefined||rawId==='latest'?-1:rawId;
        const numeric=typeof requested==='string'&&/^-?\\d+$/.test(requested.trim())?Number(requested.trim()):requested;
        if(total<=0||!Number.isInteger(numeric)||numeric< -total||numeric>=total){
          throw Error('提供的消息楼层号 '+JSON.stringify(rawId)+' 超出了范围 ['+(-total)+', '+total+')');
        }
        let index;
        if(rawId===undefined||rawId==='latest'){
          index=-1;
          for(let i=total-1;i>=0;i--){if(list[i]?.role!=='system'){index=i;break}}
        }else index=numeric<0?total+numeric:numeric;
        const turn=index<0?null:list[index];
        const st=turn?parseTurnState(turn):{};
        const selected=messageSwipeIndex(st,st.swipes||[]);
        const bySwipeId=option?.swipe_id, bySwipeIndex=option?.swipe_index;
        if(bySwipeId!=null&&bySwipeIndex!=null&&bySwipeId!==bySwipeIndex)throw invalidVarScopeError();
        const slot=bySwipeId??bySwipeIndex??selected;
        const swipeCount=Math.max(1,st.swipes?.length||0);
        if(!Number.isInteger(slot)||slot<0||slot>=swipeCount)throw invalidVarScopeError();
        return {index,slot};
      };
      const isFrozenPage=(turn,slot)=>!!pageState&&turn!=null&&String(turn.id)===String(pageState.turnId)&&slot===pageState.slot;
      const readPage=(turn,st,selected,slot)=>{
        if(isFrozenPage(turn,slot))return pageValueCopy();
        const key=turn.id+':'+slot;
        if(pageState&&storedPages.has(key))return structuredClone(storedPages.get(key));
        return swipeVars(st,selected,slot);
      };
      const snapshotVarsForMessage=(option)=>{
        const target=resolveMessageTarget(option);
        if(target.index<0)return{};
        const turn=window.__ptTurns[target.index];
        const st=parseTurnState(turn);
        return readPage(turn,st,messageSwipeIndex(st,st.swipes||[]),target.slot);
      };
      const messageWriteError=()=>new Error('消息和候选的历史变量只读，不能直接修改剧情快照。');
      const invalidVarScopeError=()=>new Error('变量作用域或候选索引无效或不支持。');
      const resolveVarScope=(option)=>{
        if(option===undefined||option===null)return 'chat';
        if(typeof option!=='object'||Array.isArray(option))throw invalidVarScopeError();
        const kinds=new Set();
        const add=kind=>{
          const normalized=typeof kind==='string'?kind.trim().toLowerCase():'';
          if(normalized==='message')kinds.add('message');
          else if(normalized==='chat')kinds.add('chat');
          else throw invalidVarScopeError();
        };
        if(option.type!==undefined&&option.type!==null&&option.type!=='')add(option.type);
        if(option.scope!==undefined&&option.scope!==null&&option.scope!=='')add(option.scope);
        if(option.message_id!==undefined&&option.message_id!==null)kinds.add('message');
        if(option.swipe_id!==undefined&&option.swipe_id!==null)kinds.add('message');
        if(option.swipe_index!==undefined&&option.swipe_index!==null)kinds.add('message');
        if(kinds.size>1)throw invalidVarScopeError();
        return kinds.size===1?[...kinds][0]:'chat';
      };
      const rejectMessageWrite=(option)=>{if(resolveVarScope(option)==='message')throw messageWriteError()};
      const messageWriteInvalid=()=>new Error('消息变量必须是完整且可序列化的普通 JSON 对象。');
      const normalizePageRefresh=(value)=>{
        if(value===undefined||value===null)return 'affected';
        if(value==='none'||value==='affected'||value==='all')return value;
        throw invalidVarScopeError();
      };
      const clonePlainJson=(input)=>{
        const seen=new Set();
        const walk=(value,depth)=>{
          if(depth>32)throw messageWriteInvalid();
          if(value===null||typeof value==='string'||typeof value==='boolean')return value;
          if(typeof value==='number'){if(!Number.isFinite(value))throw messageWriteInvalid();return value}
          if(typeof value!=='object')throw messageWriteInvalid();
          if(seen.has(value))throw messageWriteInvalid();
          seen.add(value);
          let out;
          if(Array.isArray(value)){
            if(Object.getPrototypeOf(value)!==Array.prototype)throw messageWriteInvalid();
            if(Object.getOwnPropertySymbols(value).length)throw messageWriteInvalid();
            out=[];
            for(let i=0;i<value.length;i++){
              const desc=Object.getOwnPropertyDescriptor(value,i);
              if(!desc||!('value' in desc))throw messageWriteInvalid();
              out.push(walk(desc.value,depth+1));
            }
          }else{
            const proto=Object.getPrototypeOf(value);
            if(proto!==Object.prototype&&proto!==null)throw messageWriteInvalid();
            if(Object.getOwnPropertySymbols(value).length)throw messageWriteInvalid();
            out={};
            for(const key of Object.keys(value)){
              if(key==='__proto__'||key==='constructor'||key==='prototype')throw messageWriteInvalid();
              const desc=Object.getOwnPropertyDescriptor(value,key);
              if(!desc||!('value' in desc))throw messageWriteInvalid();
              const item=desc.value;
              if(item===undefined)throw messageWriteInvalid();
              out[key]=walk(item,depth+1);
            }
          }
          seen.delete(value);
          return out;
        };
        if(input===null||typeof input!=='object'||Array.isArray(input))throw messageWriteInvalid();
        const cloned=walk(input,0);
        const text=JSON.stringify(cloned);
        let bytes=text.length*3;
        try{bytes=typeof TextEncoder==='function'?new TextEncoder().encode(text).length:unescape(encodeURIComponent(text)).length}catch{}
        if(bytes>262144)throw new Error('消息变量超过单页 256 KiB 上限，写入已拒绝。');
        return cloned;
      };
      // Frame-local schema, never loaded from a remote module.
      let mvuSchema=null;
      const schemaMethod=(schema,name)=>{
        let node=schema;
        for(let depth=0;node&&depth<32;depth++){
          const desc=Object.getOwnPropertyDescriptor(node,name);
          if(desc)return 'value' in desc&&typeof desc.value==='function'?desc.value:null;
          node=Object.getPrototypeOf(node);
        }
        return null;
      };
      const registerMvuSchema=(schema)=>{
        if(schema===null||(typeof schema!=='object'&&typeof schema!=='function'))return schema;
        const parseAsync=schemaMethod(schema,'safeParseAsync');
        const parse=parseAsync||schemaMethod(schema,'safeParse');
        if(!parse)return schema;
        mvuSchema={schema,parse,async:!!parseAsync};
        try{window.__ptMvuSchema=schema}catch{}
        return schema;
      };
      const schemaValidationError=()=>new Error('消息变量未通过 MVU schema 校验。');
      const normalizeSchemaResult=(cloned,result)=>{
        if(!result||typeof result!=='object')throw schemaValidationError();
        const success=Object.getOwnPropertyDescriptor(result,'success');
        const data=Object.getOwnPropertyDescriptor(result,'data');
        if(!success||!('value' in success)||success.value!==true||!data||!('value' in data))throw schemaValidationError();
        const next={};
        for(const key of Object.keys(cloned))next[key]=key==='stat_data'?data.value:cloned[key];
        return clonePlainJson(next);
      };
      const applyMvuSchema=(cloned)=>{
        const entry=mvuSchema;
        if(!entry)return cloned;
        let outcome;
        try{outcome=entry.parse.call(entry.schema,cloned.stat_data)}catch{return Promise.reject(schemaValidationError())}
        const then=schemaMethod(outcome&&(typeof outcome==='object'||typeof outcome==='function')?outcome:null,'then');
        if(then){
          return new Promise((resolve,reject)=>{
            let settled=false;
            const ok=result=>{if(settled)return;settled=true;try{resolve(normalizeSchemaResult(cloned,result))}catch(err){reject(err)}};
            const fail=()=>{if(settled)return;settled=true;reject(schemaValidationError())};
            try{then.call(outcome,ok,fail)}catch{fail()}
          });
        }
        return normalizeSchemaResult(cloned,outcome);
      };
      const activeFrozenTarget=()=>{
        if(!pageState)return null;
        const list=Array.isArray(window.__ptTurns)?window.__ptTurns:[];
        let index=-1;
        for(let i=list.length-1;i>=0;i--){if(list[i]?.role!=='system'){index=i;break}}
        if(index<0)return null;
        const turn=list[index];
        if(String(turn?.id)!==String(pageState.turnId))return null;
        const st=parseTurnState(turn);
        if(messageSwipeIndex(st,st.swipes||[])!==pageState.slot)return null;
        return {index,turn};
      };
      const captureMessageWriteContext=(option,kind)=>{
        if(!pageState)throw messageWriteError();
        const refresh=normalizePageRefresh(option?.refresh);
        const target=resolveMessageTarget(option);
        const active=activeFrozenTarget();
        if(!active||target.index!==active.index||target.slot!==pageState.slot||String(active.turn.id)!==String(pageState.turnId))throw new Error('只能写入当前选中的非系统末页，目标不匹配或旧页不可写。');
        let action;
        if(pageState.origin!=='stored'){
          if(kind!=='replace'||option?.initialize!==true)throw new Error('该消息页没有已存独立数据，请用完整对象显式指定 initialize:true 初始化。');
          action='message.initialize';
        }else{
          if(option?.initialize===true)throw new Error('已存消息页不能重复初始化。');
          action='message.replace';
        }
        return {turnId:pageState.turnId,slot:pageState.slot,revision:pageState.revision,action,refresh,schema:mvuSchema};
      };
      const assertMessageWriteTarget=(ctx)=>{
        if(ctx.expired||ctx.schema!==mvuSchema)throw messageWriteError();
        if(!pageState||pageState.revision!==ctx.revision)throw new Error('消息页版本已变化，请重新读取后再写。');
        const active=activeFrozenTarget();
        if(!active||String(active.turn.id)!==String(ctx.turnId)||ctx.slot!==pageState.slot)throw new Error('消息页已切换或失效，写入已取消。');
      };
      const dispatchMessageWrite=(ctx,cloned)=>{
        try{assertMessageWriteTarget(ctx)}catch(err){return Promise.reject(err)}
        return askParent({type:'pi-tavern-page-write',documentId:cfg.messageDocument,turnId:ctx.turnId,slot:ctx.slot,baseRevision:ctx.revision,action:ctx.action,refresh:ctx.refresh,valueJSON:JSON.stringify(cloned)}).then(res=>{
          if(!res||res.ok!==true||res.revision!==ctx.revision+1||!res.operationId)throw Object.assign(new Error('消息页写入未获宿主确认。'),{code:res?.error||'unconfirmed'});
          const current=activeFrozenTarget();
          if(!pageState||pageState.revision!==ctx.revision||!current||String(current.turn.id)!==String(ctx.turnId)||ctx.slot!==pageState.slot)throw new Error('消息页已切换，迟到的写入结果已丢弃。');
          const previous=pageValueCopy();
          pageState.revision=Number(res.revision);
          pageState.origin='stored';
          pageState.value=structuredClone(cloned);
          const payload={turnId:ctx.turnId,slot:ctx.slot,revision:pageState.revision,operationId:res.operationId,action:ctx.action,refresh:ctx.refresh};
          emitLocalEvent('message_state_committed',payload);
          if(!ctx.parsed)emitLocalEvent('mag_variable_update_ended',pageValueCopy(),previous);
          try{__ptNativeParent.postMessage({type:'pi-tavern-page-refresh',documentId:cfg.messageDocument,operationId:res.operationId,refresh:ctx.refresh,turnId:ctx.turnId},'*')}catch{}
          return pageValueCopy();
        });
      };
      // The helpers are static module source, never card-supplied code.
      const parseCommands=${parseMvuCommands.toString()};
      const applyCommand=${applyMvuCommand.toString()};
      const draftTargets=new WeakMap();
      const ensureDraft=ctx=>{
        assertMessageWriteTarget(ctx);
        if(ctx.schema!==mvuSchema)throw schemaValidationError();
      };
      const emitDraft=async (ctx,ev,...args)=>{
        ensureDraft(ctx);
        for(const fn of [...(listeners.get(ev)||[])]){
          await fn(...args);
          ensureDraft(ctx);
        }
      };
      // A listener or schema may never settle. Expire this operation only;
      // a late result must never reach the parent or another candidate.
      const withDraftDeadline=(ctx,fn)=>new Promise((resolve,reject)=>{
        const timer=setTimeout(()=>{ctx.expired=true;reject(new Error('消息变量处理超时'))},15000);
        Promise.resolve().then(fn).then(resolve,reject).finally(()=>clearTimeout(timer));
      });
      const parseMvuMessage=async (text,old)=>{
        if(!pageState||cfg.roleName!=='script-host')throw messageWriteError();
        const ctx=captureMessageWriteContext({type:'message',initialize:pageState.origin!=='stored'},'replace');
        const data=clonePlainJson(old);
        if(!data.stat_data||typeof data.stat_data!=='object'||Array.isArray(data.stat_data))throw messageWriteInvalid();
        const original=structuredClone(data);
        const commands=parseCommands(text);
        return withDraftDeadline(ctx,async()=>{
          const ev=window.Mvu.events;
          const display=structuredClone(data.stat_data),delta={};
          data.stat_data.$internal={display_data:display,delta_data:delta};
          await emitDraft(ctx,ev.VARIABLE_UPDATE_STARTED,data);
          for(const suffix of ['', '_for_zod', '_ended_for_zod']){
            await emitDraft(ctx,ev.COMMAND_PARSED+suffix,data,commands,text);
          }
          if(commands.length>128)throw messageWriteInvalid();
          const sequence=clonePlainJson({commands}).commands;
          for(const cmd of sequence){
            const working=clonePlainJson(data);
            const result=applyCommand({stat_data:working.stat_data,display_data:display,delta_data:delta},cmd);
            data.stat_data=working.stat_data;
            data.stat_data.$internal={display_data:display,delta_data:delta};
            await emitDraft(ctx,ev.SINGLE_VARIABLE_UPDATED,data.stat_data,result.path,result.oldValue,result.newValue);
          }
          data.display_data=display;data.delta_data=delta;
          await emitDraft(ctx,ev.VARIABLE_UPDATE_ENDED,data,original);
          delete data.stat_data.$internal;
          await emitDraft(ctx,ev.VARIABLE_UPDATE_ENDED+'_for_zod',data,original);
          if(mvuSchema){delete data.display_data;delete data.delta_data}
          const draft=await applyMvuSchema(clonePlainJson(data));
          ensureDraft(ctx);
          draftTargets.set(draft,ctx);
          return draft;
        });
      };
      const prepareDraft=async(ctx,value)=>{
        const bound=draftTargets.get(value);
        ensureDraft(bound);
        const active=activeFrozenTarget();
        const info={variables:clonePlainJson(value),message_id:active.index,swipe_id:ctx.slot,message_content:active.turn.content||''};
        await emitDraft(ctx,window.Mvu.events.BEFORE_MESSAGE_UPDATE,info);
        ensureDraft(bound);
        const next=clonePlainJson(info.variables);
        if(mvuSchema){delete next.display_data;delete next.delta_data}
        return applyMvuSchema(next);
      };
      const sendMessageWrite=(ctx,value)=>{
        if(draftTargets.has(value)){
          ctx.parsed=true;
          return withDraftDeadline(ctx,()=>prepareDraft(ctx,value)).then(next=>dispatchMessageWrite(ctx,next));
        }
        let cloned;
        try{cloned=clonePlainJson(value)}catch(err){return Promise.reject(err)}
        try{assertMessageWriteTarget(ctx)}catch(err){return Promise.reject(err)}
        let validated;
        try{validated=applyMvuSchema(cloned)}catch(err){return Promise.reject(err)}
        if(validated&&typeof validated.then==='function')return validated.then(next=>dispatchMessageWrite(ctx,next));
        return dispatchMessageWrite(ctx,validated);
      };
      window.getVariables=option=>resolveVarScope(option)==='message'?snapshotVarsForMessage(option):structuredClone(window.__ptVars||{});
      // postVarsJson is a complete historical chat snapshot, not TH per-message
      // overrides. Merging it would resurrect deleted fields and mask live edits.
      const mergeForbiddenKeys=new Set(['__proto__','constructor','prototype']);
      const mergePlainObject=value=>value!==null&&typeof value==='object'&&!Array.isArray(value);
      const safeDeepMerge=(target,source)=>{
        if(!mergePlainObject(source))return target;
        for(const key of Object.keys(source)){
          if(mergeForbiddenKeys.has(key))continue;
          const item=source[key];
          if(item===undefined)continue;
          if(mergePlainObject(item)){
            const base=mergePlainObject(target[key])?target[key]:{};
            const next={};
            for(const k of Object.keys(base)){if(!mergeForbiddenKeys.has(k))next[k]=base[k]}
            safeDeepMerge(next,item);
            target[key]=next;
          }else target[key]=structuredClone(item);
        }
        return target;
      };
      const mergedStoredVars=(active)=>{
        const merged=structuredClone(window.__ptVars||{});
        const list=Array.isArray(window.__ptTurns)?window.__ptTurns:[];
        const limit=Math.min(active.index,list.length-1);
        for(let i=0;i<=limit;i++){
          const turn=list[i];
          if(!turn||turn.role==='system')continue;
          const st=parseTurnState(turn);
          const slot=messageSwipeIndex(st,st.swipes||[]);
          let value;
          if(pageState&&String(turn.id)===String(pageState.turnId)&&slot===pageState.slot){
            if(pageState.origin!=='stored')continue;
            value=pageValueCopy();
          }else if(storedPages.has(turn.id+':'+slot)){
            value=storedPages.get(turn.id+':'+slot);
          }else continue;
          safeDeepMerge(merged,value);
        }
        return merged;
      };
      // Merged read view: chat copy plus selected independent stored pages up to
      // the bound tail page, only for an authorized script host with a live page.
      window.getAllVariables=option=>{
        if(option!==undefined||cfg.roleName!=='script-host')return window.getVariables(option);
        const active=activeFrozenTarget();
        if(!active)return window.getVariables();
        return mergedStoredVars(active);
      };
      window.getVariable=(k,o)=>window.getvar(k,o);
      window.replaceVariables=(next,option)=>{
        if(pageState&&resolveVarScope(option)==='message')return new Promise((resolve,reject)=>{
          let ctx;
          try{ctx=captureMessageWriteContext(option,'replace')}catch(err){reject(err);return}
          sendMessageWrite(ctx,next).then(resolve,reject);
        });
        rejectMessageWrite(option);
        if(next&&typeof next==='object'){window.__ptVars=panelVars(structuredClone(next))}
        return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>window.__ptVars);
      };
      window.getvar=(k,o)=>{const root=resolveVarScope(o)==='message'?snapshotVarsForMessage(o):(window.__ptVars||{});if(!k||k==='stat_data')return root.stat_data??root??o?.defaults;const parts=String(k).replace(/^stat_data\\./,'').split('.').filter(Boolean);let c=root.stat_data??root;for(const p of parts){if(c==null||typeof c!=='object')return o?.defaults;c=c[p]}return c===undefined?o?.defaults:c};
      window.insertOrAssignVariables=(patch,option)=>{rejectMessageWrite(option);Object.assign(window.__ptVars.stat_data||(window.__ptVars.stat_data={}),patch||{});askParent({type:'pi-tavern-vars',vars:window.__ptVars});return window.__ptVars};
      window.insertVariables=(patch,option)=>{rejectMessageWrite(option);const target=window.__ptVars.stat_data||(window.__ptVars.stat_data={});for(const[k,v]of Object.entries(patch||{})){if(!(k in target))target[k]=v}askParent({type:'pi-tavern-vars',vars:window.__ptVars});return window.__ptVars};
      window.deleteVariable=(key,option)=>{rejectMessageWrite(option);const target=window.__ptVars.stat_data||window.__ptVars;if(target&&typeof key==='string'){const parts=key.replace(/^stat_data\\./,'').split('.').filter(Boolean);let c=target;for(let i=0;i<parts.length-1;i++){if(c==null||typeof c!=='object')return window.__ptVars;c=c[parts[i]]}if(c&&parts.length)delete c[parts[parts.length-1]];askParent({type:'pi-tavern-vars',vars:window.__ptVars})}return window.__ptVars};
      window.registerMvuSchema=registerMvuSchema;
      window.registerVariableSchema=schema=>{registerMvuSchema(schema);return true};
      window.updateVariablesWith=(fn,option)=>{
        if(pageState&&resolveVarScope(option)==='message')return new Promise((resolve,reject)=>{
          let ctx,next;
          try{
            ctx=captureMessageWriteContext(option,'replace');
            next=fn(pageValueCopy());
          }catch(err){reject(err);return}
          Promise.resolve(next).then(v=>sendMessageWrite(ctx,v)).then(resolve,reject);
        });
        rejectMessageWrite(option);
        let next;
        try{next=fn(structuredClone(window.__ptVars||{}))}catch(e){return Promise.reject(e)}
        if(next&&typeof next.then==='function'){
          return next.then(v=>{if(v&&typeof v==='object'){window.__ptVars=panelVars(v);return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>window.__ptVars)}return window.__ptVars});
        }
        if(next&&typeof next==='object'){window.__ptVars=panelVars(next);askParent({type:'pi-tavern-vars',vars:window.__ptVars})}
        return window.__ptVars;
      };
      window.createChatMessages=(msgs,opts)=>{
        const arr=Array.isArray(msgs)?msgs:[msgs];
        return askParent({type:'pi-tavern-create-msgs',msgs:arr,refresh:opts?.refresh});
      };
      window.setChatMessages=(msgs,opts)=>{
        const arr=Array.isArray(msgs)?msgs:[msgs];
        return askParent({type:'pi-tavern-set-msgs',msgs:arr,refresh:opts?.refresh});
      };
      window.getChatMessages=(range,option)=>{
        const list=Array.isArray(window.__ptTurns)?window.__ptTurns:[];
        const includeSwipes=!!option?.include_swipes;
        const mapTurn=(t,i)=>{
          const st=parseTurnState(t);
          let swipes=Array.isArray(st.swipes)?st.swipes.map(sc=>String(sc?.content??'')):[];
          if(!swipes.length)swipes=[t.content||''];
          const swipeId=messageSwipeIndex(st,swipes);
          const swipesData=swipes.map((_,j)=>readPage(t,st,swipeId,j));
          const base={message_id:i,id:t.id,name:t.role==='user'?window.__ptMeta.user:window.__ptMeta.char,role:t.role,is_user:t.role==='user',is_hidden:false,swipe_id:swipeId,swipes,swipes_data:swipesData,variables:structuredClone(swipesData)};
          if(includeSwipes)return base;
          return Object.assign(base,{message:t.content||'',data:structuredClone(swipesData[swipeId]||{})});
        };
        if(!list.length||option?.hide_state==='hidden')return[];
        // The range addresses the original transcript. Filter only after resolving
        // absolute indexes, and decode snapshots only for the requested rows.
        let start=0,end=list.length-1;
        if(range!==undefined&&range!==null&&range!==''){
          const text=window.substitudeMacros(String(range)).trim();
          const match=/^(-?\\d+)(?:\\s*-\\s*(-?\\d+))?$/.exec(text);
          if(!match)return[];
          const bound=n=>Math.max(0,Math.min(list.length-1,n<0?list.length+n:n));
          start=bound(Number(match[1]));
          end=match[2]===undefined?start:bound(Number(match[2]));
          if(start>end)[start,end]=[end,start];
        }
        const result=[];
        for(let i=start;i<=end;i++){
          if(!option?.role||option.role==='all'||list[i].role===option.role)result.push(mapTurn(list[i],i));
        }
        return result;
      };
      window.getSTChat=()=>(window.getChatMessages()||[]).map(m=>({message_id:m.message_id,id:m.id,name:m.name,role:m.role,is_user:m.is_user,is_system:false,mes:m.message,message:m.message,send_date:'',swipe_id:m.swipe_id,swipes:m.swipes,data:m.data,variables:m.variables,extra:{}}));
      window.deleteChatMessages=(ids)=>askParent({type:'pi-tavern-delete-msgs',ids:Array.isArray(ids)?ids:[ids]});
      window.triggerSlash=(cmd)=>askParent({type:'pi-tavern-slash',cmd:String(cmd??'')});
      window.triggerSlashWithResult=window.triggerSlash;
      window.generate=(opts)=>{
        if(opts&&typeof opts==='object'&&(opts.ordered_prompts||opts.prompt||opts.user_input||opts.injects)){
          return askParent({type:'pi-tavern-generate-raw',opts},120000);
        }
        return askParent({type:'pi-tavern-trigger'});
      };
      window.generateRaw=(opts)=>askParent({type:'pi-tavern-generate-raw',opts:opts||{}},120000);
      window.stopGeneration=()=>askParent({type:'pi-tavern-stop'});
      window.sendTavernMessage=(txt)=>askParent({type:'pi-tavern-send',text:String(txt??'')});
      window.Mvu={
        registerMvuSchema:window.registerMvuSchema,
        events:{
          VARIABLE_INITIALIZED:'mag_variable_initialized',
          VARIABLE_UPDATE_STARTED:'mag_variable_update_started',
          COMMAND_PARSED:'mag_command_parsed',
          SINGLE_VARIABLE_UPDATED:'mag_variable_updated',
          VARIABLE_UPDATE_ENDED:'mag_variable_update_ended',
          BEFORE_MESSAGE_UPDATE:'mag_before_message_update'
        },
        get data(){return window.__ptVars},
        get variables(){return window.__ptVars},
        getMvuData:(option)=>{
          if(resolveVarScope(option)==='message')return snapshotVarsForMessage(option);
          return structuredClone(window.__ptVars||{stat_data:{}});
        },
        replaceMvuData:(nextData,option)=>{
          if(pageState&&resolveVarScope(option)==='message')return new Promise((resolve,reject)=>{
            let ctx;
            try{ctx=captureMessageWriteContext(option,'replace')}catch(err){reject(err);return}
            sendMessageWrite(ctx,nextData).then(resolve,reject);
          });
          rejectMessageWrite(option);
          if(nextData&&typeof nextData==='object')window.__ptVars=panelVars(structuredClone(nextData));
          return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>window.__ptVars);
        },
        getMvuVariable:(p,o)=>window.getvar(p,o),
        getVariables:(option)=>window.getVariables(option),
        getCurrentMvuData:()=>window.getVariables({type:'message',message_id:pageState?'latest':window.getCurrentMessageId()}),
        replaceCurrentMvuData:(value,options)=>{
          if(!pageState)throw messageWriteError();
          return window.replaceVariables(value,{type:'message',message_id:'latest',initialize:options?.initialize===true,refresh:options?.refresh});
        },
        parseMessage:parseMvuMessage,
        isDuringExtraAnalysis:()=>false
      };
      const patchZod=(src)=>{
        if(!src||typeof src!=='object')return src;
        try{
          if(src.ZodObject?.prototype&&!src.ZodObject.prototype.loose)src.ZodObject.prototype.loose=function(){return this.passthrough()};
          if(src.ZodType?.prototype&&!src.ZodType.prototype.prefault)src.ZodType.prototype.prefault=function(v){return this.default(v)};
          if(src.ZodType?.prototype&&!src.ZodType.prototype.overwrite)src.ZodType.prototype.overwrite=function(fn){return this.transform(fn)};
        }catch{}
        const base=(src.z&&typeof src.z==='object'&&src.z!==src)?src.z:src;
        const wrapped=Object.assign({},src,base);
        if(!wrapped.looseObject)wrapped.looseObject=(shape)=>wrapped.object(shape).passthrough();
        if(!wrapped.strictObject)wrapped.strictObject=(shape)=>wrapped.object(shape).strict();
        if(!wrapped.stringbool)wrapped.stringbool=()=>wrapped.preprocess(v=>v==='true'||v===true?true:(v==='false'||v===false?false:v),wrapped.boolean());
        wrapped.z=wrapped;
        return wrapped;
      };
      if(window.z){
        try{window.z=patchZod(window.z)}catch{}
      }
      try{
        const mvuObj=window.Mvu;
        Object.defineProperty(window,'Mvu',{get:()=>mvuObj,set:()=>{},configurable:true});
      }catch{}
      globals.set('Mvu',window.Mvu);
      if(!window.YAML){
        const parseScalar=s=>{const t=s.trim();if(t==='true')return true;if(t==='false')return false;if(t==='null'||t==='~')return null;if(/^-?\\d+(?:\\.\\d+)?$/.test(t))return Number(t);if((t.startsWith('"')&&t.endsWith('"'))||(t.startsWith("'")&&t.endsWith("'")))return t.slice(1,-1);if((t.startsWith('{')&&t.endsWith('}'))||(t.startsWith('[')&&t.endsWith(']')))try{return JSON.parse(t)}catch{}return t};
        window.YAML={
          parse:src=>{
            const s=String(src??'').trim();if(!s)return{};
            if(s.startsWith('{')||s.startsWith('['))try{return JSON.parse(s)}catch{}
            const root={};const stack=[{indent:-1,obj:root}];
            for(const raw of s.split(/\\r?\\n/)){
              if(!raw.trim()||raw.trim().startsWith('#'))continue;
              const indent=raw.search(/\\S/);
              while(stack.length>1&&indent<=stack[stack.length-1].indent)stack.pop();
              const cur=stack[stack.length-1].obj;
              const line=raw.trim();
              const kv=/^([^:]+):(.*)$/.exec(line);
              if(kv&&!Array.isArray(cur)){
                const k=kv[1].trim().replace(/^['"]|['"]$/g,'');
                const v=kv[2].trim();
                if(!v){const child={};cur[k]=child;stack.push({indent,obj:child})}
                else cur[k]=parseScalar(v);
              }
            }
            return root;
          },
          stringify:v=>JSON.stringify(v,null,2)
        };
      }
      if(!window.EjsTemplate){
        window.EjsTemplate={
          evalTemplate:async(tpl,ctx)=>{
            let s=window.substitudeMacros(String(tpl??''));
            if(s.includes('<%')){
              const vars=Object.assign({},window.__ptVars||{},ctx||{},{getvar:window.getvar,setvar:window.setvar,_:window._});
              s=s.replace(/<%[=-]\s*([\s\S]*?)\s*%>/g,(_,expr)=>{
                try{const fn=new Function('vars','with(vars){return ('+expr+')}');const v=fn(vars);return v==null?'':String(v);}catch{return '';}
              });
            }
            return s;
          },
          prepareContext:async()=>Object.assign({stat_data:window.__ptVars?.stat_data||{}},window.__ptVars||{})
        };
      }
      const loreEntryToTH=(e,idx)=>{
        const title=String(e?.comment??e?.name??'');
        const enabled=typeof e?.enabled==='boolean'?e.enabled:!(e?.disable===true);
        return Object.assign({},e,{uid:e?.uid??e?._key??idx,name:title,comment:title,enabled,disable:!enabled,content:String(e?.content??e?.preview??''),keys:Array.isArray(e?.keys)?e.keys:[]});
      };
      const bookFilter=(book)=>{
        const name=String(book??'').trim();
        const list=Array.isArray(window.__ptLore)?window.__ptLore:[];
        const mine=window.__ptMeta.char||'';
        return list.filter((e,i)=>{
          if(!name)return true;
          const w=String(e?.world||'').trim();
          if(w)return w===name;
          return name===mine;
        }).map(loreEntryToTH);
      };
      window.getWorldbookNames=()=>Promise.resolve((window.__ptMeta.worldbookNames||[window.__ptMeta.char||'default']).slice());
      window.getLorebooks=()=>window.getWorldbookNames();
      window.getCharWorldbookNames=()=>Promise.resolve({primary:window.__ptMeta.worldName||window.__ptMeta.char||'default',additional:[]});
      window.getCurrentCharPrimaryLorebook=()=>window.__ptMeta.worldName||window.__ptMeta.char||'default';
      window.getGlobalWorldbookNames=()=>Promise.resolve([]);
      window.getWorldbook=(book)=>Promise.resolve(bookFilter(book));
      window.getLorebookEntries=window.getWorldbook;
      const applyWorldbookEntries=async(entries,book)=>{
        const res=await askParent({type:'pi-tavern-worldbook-update',book:String(book??''),entries:Array.isArray(entries)?entries:[]});
        if(res&&Array.isArray(res.entries))window.__ptLore=res.entries;
        return bookFilter(book);
      };
      window.setLorebookEntries=async(entries)=>{
        const arr=Array.isArray(entries)?entries:[entries];
        const current=bookFilter(arr[0]?.world||window.__ptMeta.worldName||window.__ptMeta.char);
        const byUid=new Map(current.map(e=>[String(e.uid),e]));
        for(const e of arr){const uid=String(e?.uid??'');if(byUid.has(uid))byUid.set(uid,Object.assign({},byUid.get(uid),e));}
        return applyWorldbookEntries([...byUid.values()],arr[0]?.world||window.__ptMeta.worldName||window.__ptMeta.char);
      };
      window.updateWorldbookWith=async(book,updater,opts)=>{
        const cur=bookFilter(book);
        const work=structuredClone(cur);
        let res;try{res=await updater(work)}catch(e){console.error(e);throw e}
        const next=Array.isArray(res)?res:work;
        return applyWorldbookEntries(next,book);
      };
      window.createLorebookEntries=()=>Promise.resolve([]);
      window.deleteLorebookEntries=()=>Promise.resolve();
      window.updateWorldInfo=()=>Promise.resolve();
      window.injectPrompts=(arr)=>{window.__ptInjects=Array.isArray(arr)?arr:[];return true};
      window.uninjectPrompts=()=>{window.__ptInjects=[];return true};
      window.TavernHelper={
        builtin:{},
        getIframeName:window.getIframeName,
        getMessageId:window.getMessageId,
        getCurrentMessageId:window.getCurrentMessageId,
        getLastMessageId:window.getLastMessageId,
        createChatMessages:window.createChatMessages,
        setChatMessages:window.setChatMessages,
        getChatMessages:window.getChatMessages,
        deleteChatMessages:window.deleteChatMessages,
        triggerSlash:window.triggerSlash,
        triggerSlashWithResult:window.triggerSlashWithResult,
        getVariables:window.getVariables,
        getAllVariables:window.getAllVariables,
        getVariable:window.getVariable,
        replaceVariables:window.replaceVariables,
        insertOrAssignVariables:window.insertOrAssignVariables,
        insertVariables:window.insertVariables,
        deleteVariable:window.deleteVariable,
        registerVariableSchema:window.registerVariableSchema,
        updateVariablesWith:window.updateVariablesWith,
        generate:window.generate,
        generateRaw:window.generateRaw,
        stopGeneration:window.stopGeneration,
        substitudeMacros:window.substitudeMacros,
        substituteMacros:window.substituteMacros,
        initializeGlobal:window.initializeGlobal,
        waitGlobalInitialized:window.waitGlobalInitialized,
        getScriptId:window.getScriptId,
        getScriptName:window.getScriptName,
        getScriptButtons:window.getScriptButtons,
        replaceScriptButtons:window.replaceScriptButtons,
        updateScriptButtonsWith:window.updateScriptButtonsWith,
        appendInexistentScriptButtons:window.appendInexistentScriptButtons,
        getButtonEvent:window.getButtonEvent,
        eventOn:window.eventOn,
        eventRemoveListener:window.eventRemoveListener,
        eventClearEvent:window.eventClearEvent,
        eventClearAll:window.eventClearAll,
        eventOnce:window.eventOnce,
        eventMakeLast:window.eventMakeLast,
        eventMakeFirst:window.eventMakeFirst,
        eventEmit:window.eventEmit,
        eventEmitAndWait:window.eventEmitAndWait,
        eventOnButton:window.eventOnButton,
        getTavernHelperVersion:()=>'3.4.3',
        getTavernVersion:()=>'1.12.12',
        updateTavernHelper:async()=>true,
        errorCatched:fn=>fn,
        getWorldbookNames:window.getWorldbookNames,
        getLorebooks:window.getLorebooks,
        getCharWorldbookNames:window.getCharWorldbookNames,
        getCurrentCharPrimaryLorebook:window.getCurrentCharPrimaryLorebook,
        getGlobalWorldbookNames:window.getGlobalWorldbookNames,
        getWorldbook:window.getWorldbook,
        getLorebookEntries:window.getLorebookEntries,
        setLorebookEntries:window.setLorebookEntries,
        createLorebookEntries:window.createLorebookEntries,
        deleteLorebookEntries:window.deleteLorebookEntries,
        updateWorldbookWith:window.updateWorldbookWith,
        updateWorldInfo:window.updateWorldInfo,
        injectPrompts:window.injectPrompts,
        uninjectPrompts:window.uninjectPrompts,
        getPreset:()=>({}),
        getLoadedPresetName:()=>window.__ptMeta.presetName||'',
        getPresetNames:()=>[window.__ptMeta.presetName||''],
        getLoadedWorldName:()=>window.__ptMeta.worldName||window.__ptMeta.char||'',
        getCharLorebooks:()=>({primary:window.__ptMeta.worldName||window.__ptMeta.char||''})
      };
      for(const[k,v]of Object.entries(window.TavernHelper)){
        if(k!=='builtin'&&!(k in window))window[k]=v;
      }
      const stCtxFn=()=>{
        const vw=Number(window.__ptMeta.viewportWidth)||window.innerWidth;
        const mob=vw<=768;
        const lore=(window.__ptLore||[]).reduce((acc,e,i)=>{acc[String(e.uid??i)]=e;return acc},{});
        const regex=Array.isArray(window.__ptMeta.regexScripts)?window.__ptMeta.regexScripts:[];
        const cardFields=Object.assign({name:window.__ptMeta.char,description:'',personality:'',scenario:'',first_mes:'',mes_example:'',system_prompt:'',post_history_instructions:'',alternate_greetings:[]},window.__ptMeta.cardFields||{});
        const worldNames=Array.isArray(window.__ptMeta.worldbookNames)?window.__ptMeta.worldbookNames:[window.__ptMeta.worldName||window.__ptMeta.char||'default'];
        const book=window.__ptMeta.characterBook||{name:window.__ptMeta.worldName||window.__ptMeta.char||'default',entries:[]};
        const charExt=Object.assign({regex_scripts:regex,world:window.__ptMeta.worldName||window.__ptMeta.char||'default',world_info:[]},window.__ptMeta.charExtensions||{});
        const charData=Object.assign({name:window.__ptMeta.char,avatar:'char.png',description:cardFields.description,personality:cardFields.personality,scenario:cardFields.scenario,first_mes:cardFields.first_mes,mes_example:cardFields.mes_example,extensions:charExt,character_book:book},window.__ptMeta.charData||{});
        return {
          chatId:window.__ptMeta.sessionId,
          getCurrentChatId:()=>window.__ptMeta.sessionId||'',
          name1:window.__ptMeta.user,
          name2:window.__ptMeta.char,
          characterId:0,
          powerUserSettings:{auto_fix_generated_markdown:false,trim_sentences:false,forbid_external_media:false,encode_tags:false},
          saveSettingsDebounced:()=>{},
          saveSettings:async()=>true,
          saveChat:async()=>true,
          reloadCurrentChat:async()=>true,
          this_chid:0,
          characters:[{name:window.__ptMeta.char,avatar:'char.png',data:charData}],
          get chat(){return window.getSTChat()},
          chatMetadata:{},
          extensionSettings:{regex,world_info:{world_names:worldNames},character_allowed_regex:[]},
          world_info:{world_names:worldNames},
          chatCompletionSettings:{},
          getCharacterCardFields:()=>cardFields,
          getChatCompletionModel:()=>'',
          getCurrentLocale:()=>'zh-CN',
          getRequestHeaders:()=>({'Content-Type':'application/json'}),
          loadWorldInfo:async()=>({entries:lore}),
          registerMacro:()=>{},
          unregisterMacro:()=>{},
          ToolManager:{registerFunctionTool:()=>{},unregisterFunctionTool:()=>{}},
          unregisterFunctionTool:()=>{},
          POPUP_TYPE:{TEXT:1,CONFIRM:2,INPUT:3,DISPLAY:4},
          POPUP_RESULT:{AFFIRMATIVE:1,NEGATIVE:0,CANCELLED:null},
          callGenericPopup:async()=>1,
          isMobile:mob,
          device:{mobile:mob},
          saveChat:async()=>{},
          saveSettingsDebounced:()=>{},
          saveMetadataDebounced:()=>{},
          writeExtensionField:async()=>{},
          substitudeMacros:window.substitudeMacros,
          substituteMacros:window.substituteMacros,
          generateQuietPrompt:(p)=>window.generateRaw({prompt:p}),
          eventSource:{on:(e,fn)=>window.eventOn(e,fn),emit:(e,...a)=>window.eventEmit(e,...a),makeLast:(e,fn)=>window.eventMakeLast(e,fn),makeFirst:(e,fn)=>window.eventMakeFirst(e,fn),removeListener:(e,fn)=>window.eventRemoveListener(e,fn)}
        };
      };
      const stBase=stCtxFn();
      window.SillyTavern={
        ...stBase,
        getContext:stCtxFn,
        get chat(){return window.getSTChat()},
        get name1(){return window.__ptMeta.user},
        get name2(){return window.__ptMeta.char},
        get chatId(){return window.__ptMeta.sessionId},
        reloadCurrentChat:async()=>{}
      };
      window.addEventListener('message',e=>{
        if(e.source!==__ptNativeParent)return;
        if(e.data?.type==='TH_UPDATE_VIEWPORT_HEIGHT'&&Number.isFinite(e.data.height)){
          document.documentElement?.style?.setProperty('--TH-viewport-height',e.data.height+'px');
        }
      });
      if(cfg.roleName!=='script-host'){
        const mediaStyle=document.createElement('style');
        mediaStyle.textContent=':where(img){object-fit:contain}';
        (document.head||document.documentElement).appendChild(mediaStyle);
      }
      if(cfg.isInline){
        const st=document.createElement('style');
        st.textContent='html{font-size:clamp(14px,calc(12px + 0.75vw),18px)}html,body{height:auto!important;min-height:0!important;width:100%!important;max-width:100%!important;min-width:0!important;background:transparent!important;overflow:hidden!important}body>:not(script):not(style){max-width:100%!important;min-width:0!important}:where(img,video,canvas,svg,iframe){max-width:100%;height:auto}';
        (document.head||document.documentElement).appendChild(st);
        let lastH=0,expanded=false;
        const reportH=()=>{
          const body=document.body;
          let h=0;
          if(body){
            const cs=getComputedStyle(body);
            const padB=parseFloat(cs.paddingBottom)||0;
            for(const el of body.children){
              if(el.hidden||el.tagName==='SCRIPT'||el.tagName==='STYLE'||el.tagName==='TEXTAREA')continue;
              const est=getComputedStyle(el);
              if(est.display==='none'||est.position==='absolute'||est.position==='fixed')continue;
              const r=el.getBoundingClientRect();
              if(r.height>0)h=Math.max(h,Math.ceil(r.bottom+padB));
            }
            if(!h)h=body.scrollHeight||48;
          }
          if(!h)h=36;
          if(expanded)h=Math.max(h,Math.round((parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--TH-viewport-height'))||640)*0.68));
          h=Math.max(32,Math.min(h,1400));
          // Don't clip content taller than the bounded inline viewport.
          document.documentElement.style.setProperty('overflow-y',h===1400?'auto':'hidden','important');
          if(Math.abs(h-lastH)<=1)return;
          lastH=h;
          __ptNativeParent.postMessage({type:'pi-tavern-inline-height',frameKey:cfg.frameKey,blockIdx:cfg.blockIdx,height:h},'*');
        };
        (${installPanelPreview.toString()})(open=>{expanded=open;reportH()});
        window.addEventListener('load',reportH);
        if(typeof ResizeObserver!=='undefined'){
          const ro=new ResizeObserver(reportH);
          if(document.body)ro.observe(document.body);
          else window.addEventListener('DOMContentLoaded',()=>{if(document.body)ro.observe(document.body);reportH()});
        }
      }else if(cfg.roleName==='canvas-frame'){
        (${installPanelPreview.toString()})(()=>{});
      }
      window.addEventListener('message',e=>{
        if(e.source!==__ptNativeParent)return;
        const d=e.data;
        if(d?.type==='pi-tavern-ack'&&d.reqId&&pending.has(d.reqId)){const fn=pending.get(d.reqId);pending.delete(d.reqId);fn(d.result)}
        if(d?.type==='pi-tavern-sync-vars'){
          const prev=committedVars;
          window.__ptVars=panelVars(d.vars);
          committedVars=structuredClone(window.__ptVars);
          if(Number.isFinite(d.msgCount))window.__ptMsgCount=d.msgCount;
          if(Array.isArray(d.turns)){
            window.__ptTurns=d.turns;
            if(pageState&&!activeFrozenTarget()){pageState=null;storedPages.clear()}
          }
          const emitLocal=(ev,...args)=>{for(const fn of [...(listeners.get(ev)||[])]){try{fn(...args)}catch(err){console.error(err)}}};
          if(!varsEqual(prev,committedVars)){
            emitLocal('mag_variable_update_ended',window.__ptVars,prev);
            emitLocal('mag_variable_updated',window.__ptVars);
          }
          emitLocal('message_updated',Math.max(0,window.__ptMsgCount-1));
        }
        if(d?.type==='pi-tavern-sync-theme'&&(d.colorScheme==='light'||d.colorScheme==='dark')){
          const scheme=d.colorScheme;
          document.documentElement.style.colorScheme=scheme;
          let meta=document.querySelector('meta[name="color-scheme"]');
          if(!meta){meta=document.createElement('meta');meta.name='color-scheme';(document.head||document.documentElement).appendChild(meta);}
          meta.setAttribute('content',scheme);
        }
        if(d?.type==='pi-tavern-event'&&d.eventName){
          for(const fn of [...(listeners.get(d.eventName)||[])]){try{fn(...(Array.isArray(d.args)?d.args:[]))}catch(err){console.error(err)}}
        }
      });
      window.toastr=window.toastr||{info:m=>__ptNativeParent.postMessage({type:'pi-tavern-toast',level:'info',message:String(m??'')},'*'),success:m=>__ptNativeParent.postMessage({type:'pi-tavern-toast',level:'success',message:String(m??'')},'*'),warning:m=>__ptNativeParent.postMessage({type:'pi-tavern-toast',level:'warning',message:String(m??'')},'*'),error:m=>__ptNativeParent.postMessage({type:'pi-tavern-toast',level:'error',message:String(m??'')},'*')};
      if(__ptNativeParent&&__ptNativeParent!==window){
        document.addEventListener('pointermove',e=>{__ptNativeParent.postMessage({type:'pi-tavern-pointermove',x:e.clientX,y:e.clientY},'*')},{passive:true,capture:true});
      }
      if(cfg.roleName==='script-host'){
        const probe=(x,y)=>{
          if(!Number.isFinite(x)||!Number.isFinite(y)||typeof document.elementsFromPoint!=='function')return false;
          const list=document.elementsFromPoint(x,y)||[];
          for(const el of list){
            if(!el||el===document.documentElement||el===document.body)continue;
            const cs=getComputedStyle(el);
            if(cs.display==='none'||cs.visibility==='hidden'||cs.pointerEvents==='none'||parseFloat(cs.opacity||'1')<0.02)continue;
            const tag=el.tagName||'';
            if(/^(BUTTON|A|INPUT|TEXTAREA|SELECT|LABEL|SUMMARY|VIDEO|CANVAS|IMG)$/i.test(tag))return true;
            if(el.isContentEditable)return true;
            const role=el.getAttribute&&el.getAttribute('role');
            if(role&&/^(button|link|menuitem|tab|checkbox|radio|switch|option|dialog|slider)$/i.test(role))return true;
            if((el.hasAttribute&&el.hasAttribute('onclick'))||cs.cursor==='pointer')return true;
            const bg=cs.backgroundColor||'';
            const hasBg=bg&&bg!=='transparent'&&!/rgba\(0, 0, 0, 0\)/.test(bg);
            if(hasBg||(cs.backgroundImage&&cs.backgroundImage!=='none'))return true;
            const bw=(parseFloat(cs.borderTopWidth)||0)+(parseFloat(cs.borderRightWidth)||0)+(parseFloat(cs.borderBottomWidth)||0)+(parseFloat(cs.borderLeftWidth)||0);
            if(bw>0||(cs.boxShadow&&cs.boxShadow!=='none'))return true;
            if(el.childElementCount===0){for(const n of el.childNodes){if(n.nodeType===3&&n.nodeValue&&n.nodeValue.trim())return true;}}
          }
          return false;
        };
        let hostActive=false,lastX=-1,lastY=-1;
        const postActive=a=>{if(a===hostActive)return;hostActive=a;__ptNativeParent.postMessage({type:'pi-tavern-host-active',active:a},'*')};
        const recheck=()=>{if(lastX>=0)postActive(probe(lastX,lastY));else if(hostActive)postActive(false)};
        window.addEventListener('message',e=>{
          if(e.source!==__ptNativeParent)return;
          const d=e.data;
          if(d?.type==='pi-tavern-host-probe'){lastX=Number(d.x);lastY=Number(d.y);postActive(probe(lastX,lastY))}
          else if(d?.type==='pi-tavern-host-forward-click'){
            const list=document.elementsFromPoint?document.elementsFromPoint(Number(d.x),Number(d.y)):[];
            const target=list.find(el=>el&&el!==document.body&&el!==document.documentElement&&getComputedStyle(el).pointerEvents!=='none');
            if(target){try{target.click()}catch{}}
          }
        });
        document.addEventListener('mousemove',e=>{lastX=e.clientX;lastY=e.clientY;postActive(probe(lastX,lastY))},true);
        document.addEventListener('mouseleave',()=>postActive(false),true);
        try{new MutationObserver(()=>recheck()).observe(document.documentElement,{childList:true,subtree:true,attributes:true,attributeFilter:['style','class','hidden']})}catch{}
        window.addEventListener('load',()=>{setTimeout(()=>{try{const n=document.createComment('pi-tavern-host-ready');document.body.appendChild(n);n.remove()}catch{}},160)});
        window.__ptHostProbe=probe;
        window.__ptHostPostActive=postActive;
      }
      try{
        const parentBag=Object.create(null);
        const nativePost=__ptNativeParent.postMessage.bind(__ptNativeParent);
        const parentLocation={search:'',hash:'',pathname:'/',href:'about:srcdoc',origin:'null',host:'',hostname:'',protocol:'about:',reload(){},assign(){},replace(){},toString(){return this.href}};
        const facade=new Proxy({},{
          get(_t,prop){
            if(prop==='document')return document;
            if(prop==='location')return parentLocation;
            if(prop==='window'||prop==='self'||prop==='top'||prop==='parent')return facade;
            if(prop==='postMessage')return nativePost;
            if(prop==='frameElement')return null;
            if(prop==='closed')return false;
            if(prop==='localStorage'||prop==='sessionStorage')return window[prop];
            if(prop in window){
              const v=window[prop];
              if(typeof v==='function'){try{return v.bind(window)}catch{return v}}
              return v;
            }
            return parentBag[prop];
          },
          set(_t,prop,value){parentBag[prop]=value;return true},
          deleteProperty(_t,prop){delete parentBag[prop];return true},
          has(_t,prop){return prop==='document'||prop in window||prop in parentBag},
          ownKeys(){return Object.keys(parentBag)}
        });
        Object.defineProperty(window,'parent',{value:facade,configurable:true});
        window.__ptParentFacade=facade;
      }catch(e){try{console.warn('[pi-tavern] parent shim unavailable',e)}catch{}}
    })();<\/script>`;
    };
