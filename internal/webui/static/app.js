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
    const sandbox = 'allow-scripts allow-same-origin allow-forms allow-modals';
    const frameStorageMap = new Map();
    const makeBridge = (varsObj, storeSeed, msgCount, metaObj, opts = {}) => {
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
        roleName: opts.isHost ? 'script-host' : (opts.isInline ? 'inline-frame' : 'canvas-frame')
      };
      return `<script>(()=>{
      const cfg=${JSON.stringify(bridgeCfg).replace(/</g,'\\u003c')};
      const seed=cfg.seed||{};
      const mk=(sync)=>{
        const m=new Map(Object.entries(sync?seed:{}));
        const push=()=>{if(sync)parent.postMessage({type:'pi-tavern-storage',entries:Object.fromEntries(m)},'*')};
        return{getItem:k=>m.has(String(k))?m.get(String(k)):null,setItem:(k,v)=>{m.set(String(k),String(v));push()},removeItem:k=>{m.delete(String(k));push()},clear:()=>{m.clear();push()},key:i=>[...m.keys()][i]??null,get length(){return m.size}};
      };
      try{window.localStorage.getItem('_pt')}catch{try{Object.defineProperty(window,'localStorage',{value:mk(true)});Object.defineProperty(window,'sessionStorage',{value:mk(false)})}catch{}}
      window.__VUE_PROD_DEVTOOLS__=true;
      window.__VUE_OPTIONS_API__=true;
      window.__VUE_PROD_HYDRATION_MISMATCH_DETAILS__=false;
      window.__ptVars=cfg.vars||{stat_data:{}};
      if(!window.__ptVars.stat_data)window.__ptVars={stat_data:structuredClone(window.__ptVars)};
      window.__ptMeta=cfg.meta;
      window.__ptMsgCount=cfg.msgCount;
      window.__ptTurns=cfg.turns;
      window.__ptLore=cfg.worldbookEntries;
      window.__ptScriptId=cfg.scriptId;
      window.__ptButtons=cfg.buttons;
      let reqSeq=0;
      const pending=new Map();
      const askParent=(payload,timeoutMs=15000)=>new Promise(resolve=>{
        const reqId='pt_'+(++reqSeq)+'_'+Date.now();
        const timer=setTimeout(()=>{pending.delete(reqId);resolve(null)},timeoutMs);
        pending.set(reqId,(res)=>{clearTimeout(timer);resolve(res)});
        parent.postMessage({...payload,reqId,role:cfg.roleName,scriptId:cfg.scriptId,blockIdx:cfg.blockIdx},'*');
      });
      const listeners=new Map();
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
      window.eventOnce=(ev,fn)=>{let h;h=window.eventOn(ev,(...a)=>{h.stop();fn(...a)});return h};
      window.eventMakeLast=window.eventOn;
      window.eventMakeFirst=(ev,fn)=>{if(!listeners.has(ev))listeners.set(ev,[]);listeners.get(ev).unshift(fn);return{stop:()=>{}}};
      window.eventEmit=(ev,...args)=>{
        for(const fn of [...(listeners.get(ev)||[])]){try{fn(...args)}catch(e){console.error(e)}}
        if(!ev.startsWith('pt_local_')){
          try{parent.postMessage({type:'pi-tavern-relay-event',eventName:ev,args:JSON.parse(JSON.stringify(args))},'*')}catch{}
        }
      };
      window.eventEmitAndWait=async(ev,...args)=>{
        for(const fn of [...(listeners.get(ev)||[])]){try{await fn(...args)}catch(e){console.error(e)}}
        if(!ev.startsWith('pt_local_')){
          try{parent.postMessage({type:'pi-tavern-relay-event',eventName:ev,args:JSON.parse(JSON.stringify(args))},'*')}catch{}
        }
      };
      window.eventClearAll=()=>listeners.clear();
      window.eventClearEvent=(ev)=>listeners.delete(ev);
      window.eventOnButton=(name,fn)=>window.eventOn(window.getButtonEvent(name),fn);
      window.getButtonEvent=(name)=>\`script_button_\${cfg.scriptId}_\${String(name??'')}\`;
      window.getScriptId=()=>cfg.scriptId||'';
      window.getScriptName=()=>cfg.scriptName||'';
      window.getScriptButtons=()=>structuredClone(window.__ptButtons||[]);
      window.replaceScriptButtons=(buttons)=>{window.__ptButtons=Array.isArray(buttons)?buttons:[];parent.postMessage({type:'pi-tavern-script-buttons',scriptId:cfg.scriptId,buttons:window.__ptButtons},'*')};
      window.updateScriptButtonsWith=(fn)=>{const next=fn(window.getScriptButtons());if(Array.isArray(next))window.replaceScriptButtons(next);return window.getScriptButtons()};
      window.appendInexistentScriptButtons=(btns)=>{const cur=window.getScriptButtons();const add=(Array.isArray(btns)?btns:[]).filter(b=>!cur.some(c=>c.name===b.name));if(add.length)window.replaceScriptButtons([...cur,...add])};
      window.initializeGlobal=(name,val)=>{globals.set(name,val);try{window[name]=val}catch{};const ws=globalResolvers.get(name)||[];globalResolvers.delete(name);ws.forEach(r=>r(val));window.eventEmit('pt_global_initialized_'+name,val)};
      window.waitGlobalInitialized=(name)=>new Promise(resolve=>{if(globals.has(name))return resolve(globals.get(name));if(window[name]!==undefined)return resolve(window[name]);if(!globalResolvers.has(name))globalResolvers.set(name,[]);globalResolvers.get(name).push(resolve)});
      window.getCurrentMessageId=()=>Math.max(0,window.__ptMsgCount-1);
      window.getLastMessageId=()=>Math.max(0,window.__ptMsgCount-1);
      window.substitudeMacros=s=>String(s??'').replace(/\\{\\{user\\}\\}|<user>/gi,window.__ptMeta.user).replace(/\\{\\{char\\}\\}|<char>/gi,window.__ptMeta.char).replace(/\\{\\{lastMessageId\\}\\}/gi,String(window.getLastMessageId()));
      window.substituteMacros=window.substitudeMacros;
      window.getVariables=()=>structuredClone(window.__ptVars||{});
      window.getAllVariables=()=>structuredClone(window.__ptVars||{});
      window.getVariable=(k,o)=>window.getvar(k,o);
      window.replaceVariables=(next)=>{
        if(next&&typeof next==='object'){window.__ptVars=next.stat_data?structuredClone(next):{stat_data:structuredClone(next)}}
        return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>window.__ptVars);
      };
      window.getvar=(k,o)=>{const root=window.__ptVars||{};if(!k||k==='stat_data')return root.stat_data??root??o?.defaults;const parts=String(k).replace(/^stat_data\\./,'').split('.').filter(Boolean);let c=root.stat_data??root;for(const p of parts){if(c==null||typeof c!=='object')return o?.defaults;c=c[p]}return c===undefined?o?.defaults:c};
      window.insertOrAssignVariables=patch=>{Object.assign(window.__ptVars.stat_data||(window.__ptVars.stat_data={}),patch||{});askParent({type:'pi-tavern-vars',vars:window.__ptVars});return window.__ptVars};
      window.insertVariables=patch=>{const target=window.__ptVars.stat_data||(window.__ptVars.stat_data={});for(const[k,v]of Object.entries(patch||{})){if(!(k in target))target[k]=v}askParent({type:'pi-tavern-vars',vars:window.__ptVars});return window.__ptVars};
      window.deleteVariable=key=>{const target=window.__ptVars.stat_data||window.__ptVars;if(target&&typeof key==='string'){const parts=key.replace(/^stat_data\\./,'').split('.').filter(Boolean);let c=target;for(let i=0;i<parts.length-1;i++){if(c==null||typeof c!=='object')return window.__ptVars;c=c[parts[i]]}if(c&&parts.length)delete c[parts[parts.length-1]];askParent({type:'pi-tavern-vars',vars:window.__ptVars})}return window.__ptVars};
      window.registerVariableSchema=()=>true;
      window.updateVariablesWith=fn=>{const next=fn(structuredClone(window.__ptVars||{}));if(next&&typeof next==='object'){window.__ptVars=next;askParent({type:'pi-tavern-vars',vars:window.__ptVars})}return window.__ptVars};
      window.createChatMessages=(msgs,opts)=>{
        const arr=Array.isArray(msgs)?msgs:[msgs];
        window.__ptMsgCount+=arr.length;
        return askParent({type:'pi-tavern-create-msgs',msgs:arr,refresh:opts?.refresh});
      };
      window.setChatMessages=(msgs)=>askParent({type:'pi-tavern-set-msgs',msgs:Array.isArray(msgs)?msgs:[msgs]});
      window.getChatMessages=(range)=>{
        const list=Array.isArray(window.__ptTurns)?window.__ptTurns:[];
        const varsSnap=structuredClone(window.__ptVars||{});
        const mapTurn=(t,i)=>({message_id:i,id:t.id,name:t.role==='user'?window.__ptMeta.user:window.__ptMeta.char,role:t.role,is_user:t.role==='user',message:t.content||'',data:structuredClone(varsSnap),variables:[structuredClone(varsSnap)],swipe_id:0,swipes:[t.content||'']});
        const mapped=list.map(mapTurn);
        if(range===undefined||range===null||range==='')return mapped;
        if(typeof range==='number'){const idx=range<0?mapped.length+range:range;return mapped[idx]?[mapped[idx]]:[]}
        const s=window.substitudeMacros(String(range)).trim();
        if(/^-?\\d+$/.test(s)){const n=Number(s);const idx=n<0?mapped.length+n:n;return mapped[idx]?[mapped[idx]]:[]}
        const rm=/^(-?\\d+)\\s*-\\s*(-?\\d+)$/.exec(s);
        if(rm){let a=Number(rm[1]),b=Number(rm[2]);if(a<0)a=mapped.length+a;if(b<0)b=mapped.length+b;return mapped.slice(Math.max(0,a),b+1)}
        return mapped;
      };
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
        events:{
          VARIABLE_INITIALIZED:'mag_variable_initialized',
          VARIABLE_UPDATE_STARTED:'mag_variable_update_started',
          COMMAND_PARSED:'mag_command_parsed',
          VARIABLE_UPDATE_ENDED:'mag_variable_update_ended',
          BEFORE_MESSAGE_UPDATE:'mag_before_message_update'
        },
        get data(){return window.__ptVars},
        get variables(){return window.__ptVars},
        getMvuData:()=>structuredClone(window.__ptVars||{stat_data:{}}),
        replaceMvuData:(nextData)=>{
          if(nextData&&typeof nextData==='object')window.__ptVars=structuredClone(nextData);
          return askParent({type:'pi-tavern-vars',vars:window.__ptVars}).then(()=>{window.eventEmit('mag_variable_update_ended',window.__ptVars);window.eventEmit('mag_variable_updated',window.__ptVars);return window.__ptVars});
        },
        getMvuVariable:(p,o)=>window.getvar(p,o),
        getVariables:()=>structuredClone(window.__ptVars||{}),
        parseMessage:async(text,oldData)=>{
          const src=String(text??'');
          const m=new RegExp('<UpdateVariable>([\\\\s\\\\S]*?)<\\\\/UpdateVariable>','i').exec(src);
          if(!m)return false;
          const base=structuredClone((oldData&&typeof oldData==='object')?oldData:(window.__ptVars||{stat_data:{}}));
          if(!base.stat_data||typeof base.stat_data!=='object')base.stat_data={};
          const ops=m[1];
          let touched=false;
          const _lib=window._;
          const callRe=/^_\\.(set|add|assign|merge|unset)\\s*\\(([\\s\\S]+)\\)\\s*;?$/i;
          for(const ln of ops.split(/\\r?\\n/)){
            const s=ln.trim();if(!s||s.startsWith('//'))continue;
            const call=callRe.exec(s);
            if(call&&_lib){
              try{
                const fn=new Function('_','stat_data','with(stat_data||{}){ _.'+call[1]+'(stat_data, '+call[2]+'); }');
                fn(_lib,base.stat_data);
                touched=true;
              }catch{}
            }
          }
          if(!touched)return false;
          await window.Mvu.replaceMvuData(base);
          return base;
        },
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
      window.TavernHelper={
        builtin:{},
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
        getLorebooks:()=>[window.__ptMeta.char||'default'],
        getCharWorldbookNames:()=>({primary:window.__ptMeta.char||'default',additional:[]}),
        getCurrentCharPrimaryLorebook:()=>window.__ptMeta.char||'default',
        getGlobalWorldbookNames:()=>[],
        getWorldbook:()=>Promise.resolve(structuredClone(window.__ptLore||[])),
        getLorebookEntries:()=>Promise.resolve(structuredClone(window.__ptLore||[])),
        setLorebookEntries:()=>Promise.resolve(),
        createLorebookEntries:()=>Promise.resolve([]),
        deleteLorebookEntries:()=>Promise.resolve(),
        updateWorldbookWith:()=>Promise.resolve([]),
        updateWorldInfo:()=>Promise.resolve(),
        getPreset:()=>({})
      };
      for(const[k,v]of Object.entries(window.TavernHelper)){
        if(k!=='builtin'&&!(k in window))window[k]=v;
      }
      const stCtxFn=()=>{
        const vw=(window.parent&&window.parent!==window?window.parent.innerWidth:window.innerWidth)||window.innerWidth;
        const mob=vw<=768;
        const msgs=window.getChatMessages();
        const lore=(window.__ptLore||[]).reduce((acc,e,i)=>{acc[String(e.uid??i)]=e;return acc},{});
        return {
          chatId:window.__ptMeta.sessionId,
          getCurrentChatId:()=>window.__ptMeta.sessionId||'',
          name1:window.__ptMeta.user,
          name2:window.__ptMeta.char,
          characterId:0,
          characters:[{name:window.__ptMeta.char,avatar:'char.png',data:{name:window.__ptMeta.char}}],
          chat:msgs,
          chatMetadata:{},
          extensionSettings:{},
          chatCompletionSettings:{},
          getCharacterCardFields:()=>({name:window.__ptMeta.char,description:'',personality:'',scenario:'',first_mes:'',mes_example:''}),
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
          eventSource:{on:(e,fn)=>window.eventOn(e,fn),emit:(e,...a)=>window.eventEmit(e,...a),makeLast:(e,fn)=>window.eventMakeLast(e,fn),makeFirst:(e,fn)=>window.eventMakeFirst(e,fn),removeListener:()=>{}}
        };
      };
      const stBase=stCtxFn();
      window.SillyTavern={
        ...stBase,
        getContext:stCtxFn,
        get chat(){return window.getChatMessages()},
        get name1(){return window.__ptMeta.user},
        get name2(){return window.__ptMeta.char},
        get chatId(){return window.__ptMeta.sessionId},
        reloadCurrentChat:async()=>{}
      };
      window.addEventListener('message',e=>{
        if(e.data?.type==='TH_UPDATE_VIEWPORT_HEIGHT'&&Number.isFinite(e.data.height)){
          document.documentElement?.style?.setProperty('--TH-viewport-height',e.data.height+'px');
        }
      });
      if(cfg.isInline){
        const st=document.createElement('style');
        st.textContent='html,body{height:auto!important;min-height:0!important;background:transparent!important;overflow:hidden!important;}';
        (document.head||document.documentElement).appendChild(st);
        let lastH=0;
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
          h=Math.max(32,Math.min(h,1400));
          if(Math.abs(h-lastH)<=1)return;
          lastH=h;
          parent.postMessage({type:'pi-tavern-inline-height',frameKey:cfg.frameKey,blockIdx:cfg.blockIdx,height:h},'*');
        };
        window.addEventListener('load',reportH);
        if(typeof ResizeObserver!=='undefined'){
          const ro=new ResizeObserver(reportH);
          if(document.body)ro.observe(document.body);
          else window.addEventListener('DOMContentLoaded',()=>{if(document.body)ro.observe(document.body);reportH()});
        }
      }
      window.addEventListener('message',e=>{
        const d=e.data;
        if(d?.type==='pi-tavern-ack'&&d.reqId&&pending.has(d.reqId)){const fn=pending.get(d.reqId);pending.delete(d.reqId);fn(d.result)}
        if(d?.type==='pi-tavern-sync-vars'){
          const prev=window.__ptVars;
          window.__ptVars=d.vars||{stat_data:{}};
          if(Number.isFinite(d.msgCount))window.__ptMsgCount=d.msgCount;
          if(Array.isArray(d.turns))window.__ptTurns=d.turns;
          const emitLocal=(ev,...args)=>{for(const fn of [...(listeners.get(ev)||[])]){try{fn(...args)}catch(err){console.error(err)}}};
          emitLocal('mag_variable_update_ended',window.__ptVars,prev);
          emitLocal('mag_variable_updated',window.__ptVars);
          emitLocal('message_updated',Math.max(0,window.__ptMsgCount-1));
        }
        if(d?.type==='pi-tavern-event'&&d.eventName){
          for(const fn of [...(listeners.get(d.eventName)||[])]){try{fn(...(Array.isArray(d.args)?d.args:[]))}catch(err){console.error(err)}}
        }
      });
      window.toastr=window.toastr||{info:m=>parent.postMessage({type:'pi-tavern-toast',level:'info',message:String(m??'')},'*'),success:m=>parent.postMessage({type:'pi-tavern-toast',level:'success',message:String(m??'')},'*'),warning:m=>parent.postMessage({type:'pi-tavern-toast',level:'warning',message:String(m??'')},'*'),error:m=>parent.postMessage({type:'pi-tavern-toast',level:'error',message:String(m??'')},'*')};
    })();<\/script>`;
    };
    const collapsed = new Set();
    const greetingIndices = new Map();
    let cards = [], sessions = [], presets = [], filtered = [], filter = 'all';
    let active = null, detail = null, worldbookEntries = [], greetings = [], turns = [], greeting = 0;
    let prevVars = {}, currVars = {}, rules = [], settings = null;
    let generation = 0, sending = false, abortCtrl = null, inline = false, inlineFrame = null;
    let canvasItems = [], activeCanvasIdx = 0, inlineLiveFrames = new Map();
    let artifact = null, frameTurn = null, animation = 0, modalOpener = null;
    let scanBusy = false, varsBusy = false, toastTimer = 0, swipeSeq = 0;
    let scriptButtonsMap = new Map();

    function showToast(msg) {
      const bar = $('toastBar');
      if (!bar || !msg) return;
      bar.textContent = msg;
      bar.hidden = false;
      clearTimeout(toastTimer);
      toastTimer = setTimeout(() => { bar.hidden = true; }, 3200);
    }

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
        // Placement 2 = AI_OUTPUT (default when missing/empty), 1 = USER_INPUT
        const places = Array.isArray(rule.placement) && rule.placement.length ? rule.placement : [2];
        try {
          const raw = rule.findRegex;
          const m = raw.startsWith('/') && /^\/([\s\S]*)\/([a-z]*)$/i.exec(raw);
          if (raw.startsWith('/') && !m) continue;
          const tpl = String(rule.replaceString ?? '');
          const trimStrings = Array.isArray(rule.trimStrings) ? rule.trimStrings : [];
          out.push({ name: String(rule.scriptName || ''), re: new RegExp(m ? m[1] : raw, m ? m[2] : ''), tpl, places, trimStrings, minDepth: rule.minDepth, maxDepth: rule.maxDepth });
        } catch { /* Invalid patterns do not invalidate the rest of the card. */ }
      }
      return out;
    }
    function applyMacros(input) {
      return String(input ?? '')
        .replace(/\{\{user\}\}|<user>/gi, () => settings?.userName || 'Player')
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
        if (rule.name && /<(?:!doctype|html|style|div|details)\b/i.test(out)) {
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
    function findBalancedHtmlRanges(src) {
      // Find standalone <style>...</style> + <div/details/section/article>...</...> blocks
      // or standalone <div/details/section>...</...> blocks without swallowing prose between separate blocks!
      const ranges = [];
      const openRe = /<(style|div|details|section|article|table|nav|main|aside)\b[^>]*>/gi;
      let pos = 0;
      while (pos < src.length) {
        openRe.lastIndex = pos;
        const m = openRe.exec(src);
        if (!m) break;
        const start = m.index;
        let cur = m.index + m[0].length;
        const tag0 = m[1].toLowerCase();
        if (tag0 === 'style') {
          const closeStyle = /<\/style\s*>/i.exec(src.slice(cur));
          if (!closeStyle) { pos = cur; continue; }
          cur += closeStyle.index + closeStyle[0].length;
          // Consume trailing whitespace and paired <script> or container tag immediately following <style>
          while (cur < src.length) {
            const ws = /^[ \t\r\n]*/.exec(src.slice(cur));
            const afterWs = cur + (ws ? ws[0].length : 0);
            const nextOpen = /^<(div|details|section|article|table|script)\b[^>]*>/i.exec(src.slice(afterWs));
            if (!nextOpen) break;
            const nTag = nextOpen[1].toLowerCase();
            if (nTag === 'script') {
              const cs = /<\/script\s*>/i.exec(src.slice(afterWs + nextOpen[0].length));
              if (!cs) break;
              cur = afterWs + nextOpen[0].length + cs.index + cs[0].length;
              continue;
            }
            const endPos = matchClosingTagEnd(src, afterWs, nTag);
            if (endPos < 0) break;
            cur = endPos;
          }
          const snippet = src.slice(start, cur);
          if (/<(?:div|details|section|article|table)\b/i.test(snippet)) {
            ranges.push([start, cur, snippet]);
            pos = cur;
            continue;
          }
          pos = cur;
          continue;
        }
        const endPos = matchClosingTagEnd(src, start, tag0);
        if (endPos > start) {
          const snippet = src.slice(start, endPos);
          // Also swallow an immediately adjacent trailing <script>...</script> if present
          const tailWs = /^[ \t\r\n]*<script\b[^>]*>[\s\S]*?<\/script\s*>/i.exec(src.slice(endPos));
          const finalEnd = tailWs ? endPos + tailWs[0].length : endPos;
          const fullSnippet = src.slice(start, finalEnd);
          if (/<style\b|<script\b|style\s*=|class\s*=|data-/i.test(fullSnippet)) {
            ranges.push([start, finalEnd, fullSnippet]);
            pos = finalEnd;
            continue;
          }
          pos = endPos;
          continue;
        }
        pos = cur;
      }
      return ranges;
    }
    function matchClosingTagEnd(src, startIdx, tagName) {
      const tagRe = new RegExp(`<(\\/?)${tagName}\\b[^>]*>`, 'gi');
      tagRe.lastIndex = startIdx;
      let depth = 0;
      let m;
      while ((m = tagRe.exec(src)) !== null) {
        if (m[1] === '/') {
          depth--;
          if (depth === 0) return m.index + m[0].length;
        } else if (!m[0].endsWith('/>')) {
          depth++;
        }
      }
      return -1;
    }
    function sanitizeStaticHtml(html) {
      const tpl = document.createElement('template');
      tpl.innerHTML = html;
      const root = tpl.content;
      root.querySelectorAll('script,iframe,object,embed,link[rel="import"],meta[http-equiv]').forEach(el => el.remove());
      root.querySelectorAll('*').forEach(el => {
        for (const attr of [...el.attributes]) {
          if (/^on/i.test(attr.name) || (/^(href|src|action)$/i.test(attr.name) && /^\s*javascript:/i.test(attr.value))) {
            el.removeAttribute(attr.name);
          }
        }
      });
      return root;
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
          if (!rule.places.includes(targetPlace)) return false;
          if (rule.minDepth != null && depth < rule.minDepth) return false;
          if (rule.maxDepth != null && depth > rule.maxDepth) return false;
          rule.re.lastIndex = 0;
          return rule.re.test('<StatusPlaceHolderImpl/>');
        });
        if (hasStatusRule) text += '\n<StatusPlaceHolderImpl/>';
      }
      for (const rule of rules) {
        if (!rule.places.includes(targetPlace)) continue;
        if (rule.minDepth != null && depth < rule.minDepth) continue;
        if (rule.maxDepth != null && depth > rule.maxDepth) continue;
        text = safeReplace(text, rule);
      }
      // Fallback: strip any raw <UpdateVariable> block that wasn't transformed by card regex_scripts
      text = text.replace(/<UpdateVariables?>[\s\S]*?<\/UpdateVariables?>/gi, '');
      const blocks = [];
      const pushBlock = (rawHtml, isFenced) => {
        const html = String(rawHtml ?? '').trim();
        if (!html) return '\n';
        const isFullDoc = /<!doctype\s+html\b|<html\b/i.test(html);
        const hasScript = /<script\b/i.test(html);
        const rawTitle = extractBlockTitle(html, blocks.length, 'panel');
        const tailWidget = isTailWidget(html, rawTitle);
        const isHeavy = !tailWidget && (isFullDoc || (isFenced && (hasScript || html.length > 3500)) || /class=["'][^"']*phone|yuzi-phone|xiaobaix|data-nvwa-tabs/i.test(html));
        const kind = isHeavy ? 'canvas' : (hasScript || isFullDoc ? 'inline-iframe' : 'inline-shadow');
        const idx = blocks.length;
        blocks.push({ idx, kind, html, title: extractBlockTitle(html, idx, kind === 'canvas' ? 'canvas' : 'inline') });
        return `\n[[PT_BLOCK_${idx}]]\n`;
      };
      // Pass 1: fenced ```html blocks (handles cards that wrap <!doctype html> inside markdown code fences)
      // and standalone full HTML documents <!doctype html>...</html> or <html>...</html>
      const fullPattern = /```html[ \t]*\r?\n?([\s\S]*?)```|(?:<!doctype\s+html\b[^>]*>[\s\S]*?|<html\b[^>]*>)[\s\S]*?<\/html\s*>/gi;
      text = text.replace(fullPattern, (whole, fenced) => pushBlock(fenced ?? whole, !!fenced));

      // Pass 2: segment-by-segment balanced HTML fragments (<style>+<div/details...>) keeping surrounding prose intact
      const fragRanges = findBalancedHtmlRanges(text);
      if (fragRanges.length) {
        let out = '', cursor = 0;
        for (const [s, e, snippet] of fragRanges) {
          out += text.slice(cursor, s);
          out += pushBlock(snippet, false);
          cursor = e;
        }
        out += text.slice(cursor);
        text = out;
      }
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
    function withBridge(html, opts = {}) {
      html = replaceVhInContent(String(html ?? ''));
      const storeSeed = active ? (frameStorageMap.get(active.id) || {}) : {};
      const meta = {
        user: settings?.userName || 'Player',
        char: detail?.summary?.name || 'Character',
        sessionId: active?.id || ''
      };
      const origin = window.location.origin;
      const isDark = shell?.dataset?.theme !== 'light';
      const vendorHead = `<base href="${origin}/"><meta name="color-scheme" content="${isDark ? 'dark' : 'light'}"><style>*,*::before,*::after{box-sizing:border-box;}html{--TH-viewport-height:${window.innerHeight || 800}px;color-scheme:${isDark ? 'dark' : 'light'};}html,body{margin:0;max-width:100%;background:transparent;}</style><script src="${origin}/vendor/lodash.min.js"><\/script><script src="${origin}/vendor/jquery-3.5.1.min.js"><\/script><script src="${origin}/vendor/showdown.min.js"><\/script><script src="${origin}/vendor/vue.global.prod.min.js"><\/script><script src="${origin}/vendor/zod-yaml.min.js"><\/script>`;
      const b = vendorHead + makeBridge(currVars, storeSeed, turns.length, meta, {
        turns,
        worldbookEntries,
        ...opts
      });
      const head = /<head(?:\s[^>]*)?>/i;
      if (head.test(html)) return html.replace(head, m => m + b);
      const root = /<html(?:\s[^>]*)?>/i;
      if (root.test(html)) return html.replace(root, m => `${m}<head>${b}</head>`);
      return html.replace(/^(?:\s*<!doctype[^>]*>)?/i, m => m + b);
    }
    function syncCanvasVars(excludeWin = null) {
      const payload = { type: 'pi-tavern-sync-vars', vars: currVars, msgCount: turns.length, turns };
      const seen = new Set();
      const targets = [inlineFrame, dock, $('scriptHostFrame'), ...inlineLiveFrames.values()];
      for (const f of targets) {
        const win = f?.contentWindow;
        if (!win || win === excludeWin || seen.has(win)) continue;
        if (f.id !== 'scriptHostFrame' && f.hidden) continue;
        seen.add(win);
        try { win.postMessage(payload, '*'); } catch {}
      }
    }
    function renderCanvasTabs() {
      const bar = $('canvasTabBar');
      if (!bar) return;
      if (canvasItems.length <= 1) {
        bar.hidden = true;
        bar.replaceChildren();
        return;
      }
      bar.hidden = false;
      bar.replaceChildren(...canvasItems.map((item, idx) => {
        const btn = button(`canvas-tab-btn${idx === activeCanvasIdx ? ' is-active' : ''}`, item.title || `面板 #${idx + 1}`, () => {
          activeCanvasIdx = idx;
          artifact = canvasItems[idx];
          canvas(true);
        });
        btn.setAttribute('role', 'tab');
        btn.setAttribute('aria-selected', String(idx === activeCanvasIdx));
        return btn;
      }));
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
      $('canvasTitle').textContent = artifact ? `${detail.summary.name} · ${artifact.title || '前端面板'}` : '画布';
      $('btnCanvasInlineToggle').setAttribute('aria-pressed', String(inline));
      $('btnCanvasInlineToggle').textContent = inline ? '停靠到右侧' : '内联显示';
      renderCanvasTabs();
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
      const reqSessionId = active?.id;
      if (!reqSessionId) return;
      const seq = ++swipeSeq;
      const res = await api('turns/swipe', { id: turnId, index: nextIdx });
      if (!res?.turn || !active || active.id !== reqSessionId || seq !== swipeSeq) return;
      const idx = turns.findIndex(x => x.id === turnId);
      if (idx !== -1) turns[idx] = res.turn;
      if (res.session) {
        active = res.session;
        upsert(active);
      }
      await select(reqSessionId, { session: active, turns }, greeting);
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
    function renderBlockInProse(row, block, isRecentTurn, turnKey = 't') {
      if (block.kind === 'canvas') {
        const idx = canvasItems.length;
        const a = { row, html: block.html, title: block.title || `前端面板 #${idx + 1}` };
        canvasItems.push(a);
        activeCanvasIdx = idx;
        artifact = a;
        return button('artifact-chip', `${a.title} · 在右侧画布查看`, () => {
          activeCanvasIdx = idx;
          artifact = a;
          inline = false;
          canvas(true);
        });
      }
      if (block.kind === 'inline-shadow') {
        const host = node('div', 'inline-shadow-host');
        const shadow = host.attachShadow({ mode: 'open' });
        const baseStyle = document.createElement('style');
        baseStyle.textContent = `:host{display:block;color:inherit;font:inherit;line-height:1.6}*{box-sizing:border-box;max-width:100%}`;
        shadow.append(baseStyle, sanitizeStaticHtml(block.html));
        return host;
      }
      // inline-iframe: mount live iframe for the newest 2 turns; older turns collapse into a click-to-wake button
      if (!isRecentTurn) {
        const wakeBtn = button('inline-iframe-sleep', `▸ 唤醒内嵌交互面板 · ${block.title || '点击展开'}`, () => {
          const mounted = mountInlineIframe(block, turnKey);
          wakeBtn.replaceWith(mounted);
        });
        return wakeBtn;
      }
      return mountInlineIframe(block, turnKey);
    }
    function mountInlineIframe(block, turnKey = 't') {
      const wrap = node('div', 'inline-iframe-wrap');
      const frame = node('iframe', 'inline-iframe-embed');
      const frameKey = `${turnKey}:${block.idx}`;
      frame.title = block.title || '内嵌交互面板';
      frame.setAttribute('sandbox', sandbox);
      frame.referrerPolicy = 'no-referrer';
      frame.srcdoc = withBridge(block.html, { isInline: true, blockIdx: block.idx, frameKey });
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
    function mountScriptHost() {
      const host = $('scriptHostFrame');
      if (!host) return;
      host.removeAttribute('srcdoc');
      scriptButtonsMap = new Map();
      const activeScripts = (detail?.tavernScripts || []).filter(s => s.enabled && String(s.content || '').trim());
      if (!activeScripts.length || !active) {
        renderScriptButtonsBar();
        return;
      }
      const chunks = activeScripts.map(s => {
        const cfg = { scriptId: s.id, scriptName: s.name || s.id, buttons: s.buttons || [] };
        const safeCode = String(s.content || '').replace(/<\/script>/gi, '<\\/script>');
        return `<!-- script:${s.id} -->\n<script>(()=>{const _c=${JSON.stringify(cfg).replace(/</g,'\\u003c')};window.getScriptId=()=>_c.scriptId;window.getScriptName=()=>_c.scriptName;window.getButtonEvent=n=>\`script_button_\${_c.scriptId}_\${String(n??'')}\`;window.eventOnButton=(n,fn)=>window.eventOn(window.getButtonEvent(n),fn);window.getScriptButtons=()=>structuredClone(_c.buttons);window.replaceScriptButtons=bs=>{_c.buttons=Array.isArray(bs)?bs:[];parent.postMessage({type:'pi-tavern-script-buttons',scriptId:_c.scriptId,buttons:_c.buttons},'*')};})();<\/script>\n<script type="module">\n${safeCode}\n<\/script>`;
      }).join('\n');
      const hostHtml = `<!doctype html><html><head><meta charset="utf-8"></head><body>${chunks}</body></html>`;
      host.srcdoc = withBridge(hostHtml, { isHost: true });
      renderScriptButtonsBar();
    }
    function renderTurn(t, isLatestAssistant = false, turnDepth = 0) {
      const user = t.role === 'user';
      const row = node('article', `msg-row msg-${user ? 'user' : 'assistant'}`);
      const { text, blocks } = extract(t.content, t.role, turnDepth);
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
      const proseEl = node('div', 'msg-prose');
      const isRecentTurn = turnDepth <= 1;
      const turnKey = String(t.id ?? `d${turnDepth}`);
      const parts = text.split(/(\[\[PT_BLOCK_\d+\]\])/);
      for (const part of parts) {
        const bm = /^\[\[PT_BLOCK_(\d+)\]\]$/.exec(part);
        if (bm) {
          const blk = blocks[Number(bm[1])];
          if (blk) proseEl.append(renderBlockInProse(row, blk, isRecentTurn, turnKey));
        } else if (part) {
          proseEl.append(document.createTextNode(part));
        }
      }
      row.append(proseEl);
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
      return blocks.some(b => b.kind === 'canvas');
    }
    const bottom = () => { $('messageViewport').scrollTop = $('messageViewport').scrollHeight; };

    function objectJSON(raw) {
      const obj = JSON.parse(raw || '{}');
      if (!obj || Array.isArray(obj) || typeof obj !== 'object') throw new Error('变量必须是 JSON 对象');
      return obj;
    }
    function diff(excludeWin = null) {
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
      syncCanvasVars(excludeWin);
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
      worldbookEntries = [];
      canvasItems = [];
      activeCanvasIdx = 0;
      inlineLiveFrames.clear();
      greetings = turns = [];
      prevVars = currVars = {};
      greeting = 0;
      $('messageList').replaceChildren();
      $('composerInput').value = '';
      mountScriptHost();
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
      worldbookEntries = result.worldbookEntries || [];
      turns = data.turns || [];
      greetings = result.greetings || [detail.firstMessage, ...(detail.altGreetings || [])].filter(Boolean);
      greeting = index ?? greetingIndices.get(id) ?? active.greetingIndex ?? greetings.indexOf(turns.find(t => t.role === 'assistant')?.content);
      greeting = Math.max(0, Math.min(greeting, greetings.length - 1));
      greetingIndices.set(id, greeting);
      rules = compile(detail.regexScripts);
      try { currVars = objectJSON(active.varsJson); } catch { currVars = {}; }
      prevVars = {};
      artifact = null;
      canvasItems = [];
      activeCanvasIdx = 0;
      inlineLiveFrames.clear();
      $('messageList').replaceChildren();
      $('composerInput').value = '';
      const lastAssistIdx = turns.findLastIndex(t => t.role === 'assistant');
      turns.forEach((t, idx) => renderTurn(t, idx === lastAssistIdx && idx > 0, turns.length - 1 - idx));
      mountScriptHost();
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
      let optimisticUserRow = null;
      if (!regenerate && !triggerExisting && text) {
        renderTurn({ role: 'user', content: text });
        optimisticUserRow = $('messageList').lastElementChild;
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
              if (optimisticUserRow) {
                optimisticUserRow.remove();
                optimisticUserRow = null;
              }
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
              canvasItems = [];
              activeCanvasIdx = 0;
              artifact = null;
              inlineLiveFrames.clear();
              const lastAssistIdx = turns.findLastIndex(t => t.role === 'assistant');
              turns.forEach((t, idx) => renderTurn(t, idx === lastAssistIdx && idx > 0, turns.length - 1 - idx));
              if (artifact && artifact.html !== prevArtifactHtml) canvas(true);
              else syncCanvasVars();
              const host = $('scriptHostFrame');
              if (host?.contentWindow) {
                try { host.contentWindow.postMessage({ type: 'pi-tavern-event', eventName: 'message_received', args: [turns.length - 1] }, '*'); } catch {}
              }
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
      const hostFrame = $('scriptHostFrame');
      const mainFrame = inline ? inlineFrame : dock;
      const isKnownFrame = (e.origin === 'null' || e.origin === window.location.origin) && (
        (mainFrame && frameTurn === active?.id && e.source === mainFrame.contentWindow) ||
        (hostFrame && e.source === hostFrame.contentWindow) ||
        [...inlineLiveFrames.values()].some(f => f?.contentWindow === e.source)
      );
      if (!active || !isKnownFrame) return;
      const d = e.data;
      const ack = result => {
        if (d?.reqId && e.source) {
          try { e.source.postMessage({ type: 'pi-tavern-ack', reqId: d.reqId, result: result ?? true }, '*'); } catch {}
        }
      };
      if (d?.type === 'pi-tavern-inline-height' && Number.isFinite(d.height)) {
        const f = d.frameKey ? inlineLiveFrames.get(d.frameKey) : inlineLiveFrames.get(d.blockIdx);
        if (f) f.style.height = `${Math.max(32, Math.min(1400, d.height))}px`;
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
        run(async () => {
          const res = await api('agent/generate-raw', {
            sessionId: active.id,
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
        clearTimeout(autoTriggerTimer);
        ack(true);
        run(() => send(d.text));
        return;
      }
      if (d?.type === 'pi-tavern-relay-event' && typeof d.eventName === 'string') {
        const payload = { type: 'pi-tavern-event', eventName: d.eventName, args: Array.isArray(d.args) ? d.args : [] };
        for (const f of [inlineFrame, dock, $('scriptHostFrame'), ...inlineLiveFrames.values()]) {
          const win = f?.contentWindow;
          if (!win || win === e.source) continue;
          if (f.id !== 'scriptHostFrame' && f.hidden) continue;
          try { win.postMessage(payload, '*'); } catch {}
        }
        return;
      }
      if (d?.type === 'pi-tavern-vars' && d.vars && typeof d.vars === 'object') {
        const reqSessionId = active.id;
        const varsJson = JSON.stringify(d.vars);
        active.varsJson = varsJson;
        prevVars = currVars;
        currVars = d.vars;
        diff(e.source);
        run(async () => {
          await api('sessions/vars', { sessionId: reqSessionId, varsJson });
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
              renderTurn(res.turn, false, 0);
              bottom();
              if (role === 'user') addedUser = true;
            }
          }
          ack(true);
          if (addedUser) {
            clearTimeout(autoTriggerTimer);
            autoTriggerTimer = setTimeout(() => {
              if (!sending) run(() => send('', false, false, true));
            }, 400);
          }
        });
        return;
      }
      if (d?.type === 'pi-tavern-set-msgs' && Array.isArray(d.msgs)) {
        run(async () => {
          for (const m of d.msgs) {
            const idx = Number(m?.message_id ?? m?.id);
            const target = Number.isFinite(idx) && turns[idx] ? turns[idx] : turns.find(t => t.id === m?.id);
            const content = String(m?.message ?? m?.content ?? '');
            if (target?.id && content) {
              await fetch('/api/turns', {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ id: target.id, content })
              });
            }
          }
          await select(active.id);
          ack(true);
        });
        return;
      }
      if (d?.type === 'pi-tavern-delete-msgs' && Array.isArray(d.ids)) {
        run(async () => {
          for (const idOrIdx of d.ids) {
            const target = typeof idOrIdx === 'number' ? turns[idOrIdx] : turns.find(t => t.id === idOrIdx);
            if (target?.id) await fetch(`/api/turns?id=${encodeURIComponent(target.id)}`, { method: 'DELETE' });
          }
          await select(active.id);
          ack(true);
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
        const mSend = /^\/(?:send|sendas\s+\S+)\s+([\s\S]+)$/i.exec(cmd);
        if (mSend) {
          clearTimeout(autoTriggerTimer);
          ack(true);
          run(() => send(mSend[1]));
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
          const next = structuredClone(currVars || { stat_data: {} });
          const root = next.stat_data || (next.stat_data = {});
          root[mSetVar[1].replace(/^stat_data\./, '')] = mSetVar[2];
          const varsJson = JSON.stringify(next);
          active.varsJson = varsJson;
          prevVars = currVars;
          currVars = next;
          diff();
          run(async () => {
            await api('sessions/vars', { sessionId: active.id, varsJson });
            ack(mSetVar[2]);
          });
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
