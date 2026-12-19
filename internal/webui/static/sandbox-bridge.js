/* Sandboxed TavernHelper/SillyTavern host bridge document builder. */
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
        const vw=Number(window.__ptMeta.viewportWidth)||window.innerWidth;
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
        if(e.source!==parent)return;
        if(e.data?.type==='TH_UPDATE_VIEWPORT_HEIGHT'&&Number.isFinite(e.data.height)){
          document.documentElement?.style?.setProperty('--TH-viewport-height',e.data.height+'px');
        }
      });
      if(cfg.isInline){
        const st=document.createElement('style');
        st.textContent='html{font-size:clamp(14px,calc(12px + 0.75vw),18px)}html,body{height:auto!important;min-height:0!important;width:100%!important;max-width:100%!important;min-width:0!important;background:transparent!important;overflow:hidden!important}body>:not(script):not(style){max-width:100%!important;min-width:0!important}:where(img,video,canvas,svg,iframe){max-width:100%;height:auto}';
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
        if(e.source!==parent)return;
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
