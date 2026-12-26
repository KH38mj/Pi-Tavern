"""Pi-Tavern browser regression against a real built binary and isolated DB.

Windows: python -m pip install websocket-client
          python scripts/browser-regression.py --binary path/to/pi-tavern.exe
Uses installed Edge (or --browser). All model responses are local fixtures.
"""
import argparse
import base64
import http.server
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import threading
import time
import urllib.request
import urllib.error
import zipfile

import websocket


def port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def wait(fn, description, timeout=15):
    end = time.monotonic() + timeout
    last = None
    while time.monotonic() < end:
        try:
            if (last := fn()):
                return last
        except (OSError, urllib.error.URLError):
            pass
        time.sleep(.1)
    raise AssertionError(f'{description}: {last!r}')


class Upstream(http.server.BaseHTTPRequestHandler):
    mode = 'error'
    began = threading.Event()
    release = threading.Event()
    response = 'Saved response marker'

    def log_message(self, *_):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers['Content-Length']))
        if self.mode == 'error':
            self.send_error(503, 'fixture failure')
            return
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.end_headers()
        try:
            for text in [self.response[:20], self.response[20:]]:
                self.wfile.write(('data: ' + json.dumps({'choices': [{'index': 0, 'delta': {'content': text}}]}) + '\n\n').encode())
                self.wfile.flush()
                self.began.set()
                self.release.wait(10)
            self.wfile.write(b'data: [DONE]\n\n')
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass


class Browser:
    def __init__(self, socket_url):
        self.ws = websocket.create_connection(socket_url, timeout=20, suppress_origin=True)
        self.seq = 0

    def call(self, method, **params):
        self.seq += 1
        self.ws.send(json.dumps({'id': self.seq, 'method': method, 'params': params}))
        while True:
            result = json.loads(self.ws.recv())
            if result.get('id') == self.seq:
                if 'error' in result:
                    raise AssertionError(result['error'])
                return result['result']

    def js(self, code):
        result = self.call('Runtime.evaluate', expression=code, returnByValue=True, awaitPromise=True)
        if result.get('exceptionDetails'):
            raise AssertionError(result['exceptionDetails'])
        return result['result'].get('value')

    def until(self, code, description, timeout=15):
        return wait(lambda: self.js(code), description, timeout)


def check_hidden_status(browser):
    # Exercise both ways of hiding status: the whole composer, or just its toolbar.
    for theme in ['cassette', 'sky']:
        browser.js(f"btnAppearance.click(); appearancePanel.querySelector('[data-style={theme}]').click()")
        if theme == 'sky':
            browser.until('skyLobby.open', 'sky lobby')
            browser.js('skyStart.click()')
        else:
            browser.js('tapeFold.click()')
        browser.until('!cacheStatusBadge.getClientRects().length && !skyLobby.open', f'{theme} status hidden')
        browser.js("""(() => {
            cacheStatusBadge.textContent = '';
            const row = [...messageList.querySelectorAll('.msg-row')].find(el => el.textContent.includes('SWIPE_ACTIVE_B'));
            [...row.querySelectorAll('button')].find(el => el.textContent === '‹').click();
        })()""")
        browser.until("cacheStatusBadge.textContent.includes('先从该楼分支')", f'{theme} rejected swipe')
        assert browser.js("""(() => {
            const r = toastBar.getBoundingClientRect();
            return toastBar.innerText === cacheStatusBadge.textContent && r.height > 0 &&
                r.top >= 0 && r.bottom <= innerHeight && r.left >= 0 && r.right <= innerWidth &&
                document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === toastBar &&
                !cacheStatusBadge.getClientRects().length;
        })()"""), f'{theme}: missing visible branch hint while reading'
        browser.until('toastBar.hidden', f'{theme} toast dismissed', 6)
    browser.js("btnAppearance.click(); appearancePanel.querySelector('[data-style=dark]').click()")
    print('PASS historical swipe hint visible above folded cassette and sky reading mode')


def check_theme_through_host(browser, target):
    # A mismatched iframe color-scheme paints an opaque canvas even though
    # computed backgrounds are transparent and the buttons remain clickable.
    browser.js("""window.themeHost = document.querySelector('#scriptHostFrame');
        window.themeHost.addEventListener('load', () => window.themeHostReloaded = true);
        document.querySelector('#btnThemeToggle').click()""")
    browser.until(f"document.querySelector('#appShell').dataset.theme === '{target}'", 'toggle theme')
    browser.js('new Promise(done => requestAnimationFrame(() => requestAnimationFrame(() => done(true))))')
    # The left padding of the sidebar is unobstructed in the desktop fixture.
    clip = dict(x=5, y=440, width=4, height=4, scale=1)
    png = browser.call('Page.captureScreenshot', format='png', clip=clip)['data']
    visible = browser.js("""(async () => {
        const image = new Image(); image.src = 'data:image/png;base64,' + %s;
        await image.decode();
        const ctx = document.createElement('canvas').getContext('2d');
        ctx.drawImage(image, 0, 0);
        ctx.fillStyle = getComputedStyle(document.querySelector('#leftSidebar')).backgroundColor;
        ctx.fillRect(5, 0, 1, 1);
        return [1, 5].map(x => [...ctx.getImageData(x, 0, 1, 1).data]);
    })()""" % json.dumps(png))
    assert visible[0] == visible[1], f'{target} theme obscured: painted vs sidebar {visible}'
    assert browser.js("themeHost === document.querySelector('#scriptHostFrame') && themeHost.srcdoc.length > 0 && !window.themeHostReloaded"), 'theme switch reloaded card scripts'
    print(f'PASS script host stays transparent switching to {target} without reload')


def check_reading(browser, api, append):
    sid = api('sessions', {'cardId': '__scratch__', 'title': 'Reading', 'ephemeral': False})['session']['id']
    append(sid, 'assistant', '海上的灯火亮了。' * 56 + '\n\n第二段。\n\n```html\n<html><head><title>Map</title></head><body>Map</body></html>\n```')
    browser.call('Page.reload')
    browser.until("!!document.querySelector('.msg-prose>p+p') && !!document.querySelector('iframe[title=Map]')", 'reading fixture')
    browser.js('''window.readFrame = document.querySelector('iframe[title=Map]');
        window.measure = el => el.getBoundingClientRect().width;
        window.fit = () => messageViewport.scrollWidth <= messageViewport.clientWidth + 1 &&
            Math.abs(measure(messageList) - measure(composerForm)) < 2;
        window.adjust = (slider, n) => {
            slider.value = n;
            slider.dispatchEvent(new Event('input', {bubbles:true}));
            slider.dispatchEvent(new Event('change', {bubbles:true}));
        }; btnReading.click()''')
    browser.until("readingPanel.matches(':popover-open') && readAuto.ariaPressed === 'true' && fit() && measure(messageList)>720", 'auto width')
    previous = browser.js('measure(messageList)')
    browser.js('btnToggleRight.click()')
    browser.until(f'fit() && measure(messageList)<{previous}', 'adaptive sidebar resize')
    browser.js('btnToggleRight.click()')
    browser.until(f'fit() && measure(messageList)==={previous}', 'restore auto width')
    browser.js('''window.beforeX = readingPanel.getBoundingClientRect().x;
        adjust(readWidth, 40); adjust(readSize, 20); adjust(readLine, 2); adjust(readGap, 26); adjust(readPanelWidth, 100)''')
    browser.until('''fit() && readAuto.ariaPressed === 'false' && readFrame.isConnected &&
        measure(readFrame) > 2.4 * measure(messageList) &&
        getComputedStyle(document.querySelector('.msg-prose p')).lineHeight === '40px' &&
        Math.abs(document.querySelector('.msg-prose>p+p').getBoundingClientRect().top -
            document.querySelector('.msg-prose>p').getBoundingClientRect().bottom - 26) < 1 &&
        readingStatus.textContent.includes('已保存')''', 'live reading controls')
    assert browser.js('readingPanel.getBoundingClientRect().x === beforeX'), 'popover moved while dragging'
    assert api('settings/reading') == dict(width=40, fontSize=20, lineHeight=2, paragraphGap=26, panelWidth=100)
    browser.js('adjust(readWidth, 100); adjust(readPanelWidth, 50)')
    browser.until('fit() && readFrame.isConnected && Math.abs(measure(readFrame) * 2 - measure(messageList)) < 6', 'narrow panel, wide text')
    browser.js('readAuto.click()')
    browser.until(f'measure(messageList)==={previous} && readSize.value==="20"', 'auto retains typography')
    for w, h in [(1024, 768), (390, 844), (320, 480)]:
        browser.call('Emulation.setDeviceMetricsOverride', width=w, height=h, deviceScaleFactor=1, mobile=w < 500)
        browser.until('''fit() && readingPanel.matches(':popover-open') && readingPanel.getBoundingClientRect().left >= 0 &&
            readingPanel.getBoundingClientRect().right <= innerWidth && readingPanel.getBoundingClientRect().bottom <= innerHeight &&
            readingPanel.scrollWidth <= readingPanel.clientWidth && btnReading.getBoundingClientRect().right <= innerWidth''', f'reading layout {w}px')
    browser.js('readReset.click()')
    browser.until("readAuto.ariaPressed === 'true' && readingStatus.textContent.includes('已保存')", 'reading reset')
    assert api('settings/reading') == dict(width=0, fontSize=16, lineHeight=1.78, paragraphGap=16, panelWidth=100)
    for kind in ['keyDown', 'keyUp']:
        browser.call('Input.dispatchKeyEvent', type=kind, key='Escape', code='Escape', windowsVirtualKeyCode=27)
    browser.until("!readingPanel.matches(':popover-open')", 'close reading preferences')
    print('PASS auto/manual reading layout, typography, independent iframe, mobile and reset')


def check_hud(browser, api, append):
    sid = api('sessions', {'cardId': '__scratch__', 'title': 'HUD fixture', 'ephemeral': False})['session']['id']
    append(sid, 'user', 'HUD start')
    api('sessions/vars', {'sessionId': sid, 'varsJson': json.dumps({'place': 'Dock'})})
    append(sid, 'assistant', '''```html
<html><head><title>HUD fixture</title></head><body>
<div id="place"></div><div id="count"></div><pre id="raw"></pre>
<img id="portrait" style="width:360px;height:120px" src="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='180' height='360'%3E%3Crect width='180' height='360' fill='green'/%3E%3C/svg%3E">
<button id="write">write</button><script>
let count = 0;
function show() {
  const place = getVariables().stat_data?.place || 'missing';
  document.querySelector('#place').textContent = place;
  document.querySelector('#raw').textContent = place;
  document.querySelector('#count').textContent = String(++count);
}
show(); eventOn(Mvu.events.VARIABLE_UPDATE_ENDED,show);
window.addEventListener('message',e=>{
  if(e.data?.cmd==='write')document.querySelector('#write').click();
  if(e.data?.cmd==='cover') document.querySelector('#portrait').style.objectFit='cover';
  if(e.data?.cmd==='background') {
    const el=document.querySelector('#place');
    el.style.backgroundImage='url("'+document.querySelector('#portrait').src+'")';
    el.dispatchEvent(new MouseEvent('click',{altKey:true,bubbles:true}));
  }
  if(e.data?.cmd==='zoom') document.querySelector('#portrait').click();
  if(e.data?.cmd==='close') document.querySelector('dialog[open]')?.close();
  if(e.data?.cmd!=='read')return;
  const img=document.querySelector('#portrait');
  parent.postMessage({hud:{place:document.querySelector('#place').textContent,name:SillyTavern.name1,
    raw:document.querySelector('#raw').textContent, fit:getComputedStyle(img).objectFit,
    width:img.clientWidth,height:img.clientHeight,natural:img.naturalWidth,
    preview:document.querySelector('dialog[open] img')?.clientHeight||0}},'*');
});
document.querySelector('#write').onclick=()=>replaceVariables({stat_data:{place:'Harbor'}});
</script></body></html>
```''')
    browser.call('Page.reload')
    browser.until("document.querySelector('iframe[title=\"HUD fixture\"]')?.clientHeight>0", 'mounted HUD')
    browser.js("""window.hudFrame=document.querySelector('iframe[title="HUD fixture"]');
      window.addEventListener('message',e=>{if(e.source===hudFrame.contentWindow && e.data?.hud)window.hud=e.data.hud});
      window.hudCommand=cmd=>hudFrame.contentWindow.postMessage({cmd},'*')""")
    browser.until("(hudCommand('read'), window.hud?.place==='Dock')", 'flat initial vars')
    name = browser.js('hud.name')
    def edit(obj):
        browser.js('varsEditor.value=' + json.dumps(json.dumps(obj)) + ';btnApplyVars.click()')
        wait(lambda: json.loads(api('sessions/detail?id=' + sid)['session']['varsJson']) == obj, 'saved HUD data')
    edit({'place': 'Station'})
    browser.until("(hudCommand('read'), hud.place==='Station')", 'live flat variable in HUD', 3)
    raw = '{{user}} / {{ USER }}'
    edit({'stat_data': {'place': raw}})
    browser.until("(hudCommand('read'), hud.place===" + json.dumps(name+' / '+name) + ")", 'HUD resolves player in dynamic text', 3)
    assert browser.js('hud.raw') == raw
    assert json.loads(api('sessions/detail?id=' + sid)['session']['varsJson'])['stat_data']['place'] == raw
    browser.js("hudCommand('write')")
    browser.until("(hudCommand('read'), hud.place==='Harbor')", 'writing widget got its own update', 3)
    wait(lambda: json.loads(api('sessions/detail?id=' + sid)['session']['varsJson'])['stat_data']['place'] == 'Harbor', 'widget persisted')
    print('PASS live HUD: flat, MVU, literal source, display macros and self-write')
    assert browser.js("hud.natural===180 && hud.fit==='contain'"), browser.js('hud')
    height = browser.js('hudFrame.clientHeight')
    browser.js("hudCommand('zoom')")
    browser.until("(hudCommand('read'), hud.preview>hud.height && hudFrame.clientHeight>"+str(height)+")", 'expanded image')
    browser.js("hudCommand('close')")
    browser.until("(hudCommand('read'), !hud.preview && hudFrame.clientHeight==="+str(height)+")", 'restore panel height')
    assert browser.js("hud.place==='Harbor'")
    browser.js("hudCommand('cover')")
    browser.until("(hudCommand('read'), hud.fit==='cover')", 'explicit card fit still wins')
    browser.js("hudCommand('background')")
    browser.until("hudFrame.clientHeight>"+str(height), 'background preview')
    browser.js("hudCommand('close')")
    browser.until("hudFrame.clientHeight==="+str(height), 'restore after background preview')
    print('PASS portrait aspect, image preview and panel restoration')


def check_statusbar(browser, api, stream_chat, root, base):
    """Synthetic coffee-shop card: message/chat variable scopes, views, geometry and late writes."""
    land_svg = "data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='160' height='80'%3E%3Crect width='160' height='80' fill='%23e8b26b'/%3E%3Cpath d='M0 80 L80 0 L160 80 Z' fill='%236b4b2a'/%3E%3C/svg%3E"
    port_svg = "data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='80' height='160'%3E%3Crect width='80' height='160' fill='%2373b9a4'/%3E%3Ccircle cx='40' cy='80' r='28' fill='%232e6657'/%3E%3C/svg%3E"
    status_html = r'''<html><head><title>咖啡店状态栏</title>
<style>
html,body{margin:0;background:transparent;font:13px/1.4 sans-serif;color:#333;}
#app{position:relative;min-height:190px;padding:46px 8px 8px;display:flex;flex-direction:column;gap:6px;}
#sell{position:absolute;left:8px;top:8px;width:150px;height:30px;}
.row{display:flex;gap:10px;align-items:flex-end;}
.pattern{outline:1px solid #666;}
#zoomImg{display:block;}
</style></head><body>
<div id="app">
  <button id="sell" @click="sell">卖出一杯</button>
  <div><b id="title">{{ state.shop }}</b> <span id="owner">{{ state.owner }}</span> <span id="inspected">{{ state.inspected }}</span></div>
  <div>会话:<span id="chatCoins">{{ state.chatCoins }}</span> 本楼:<span id="floorCoins">{{ state.floorCoins }}</span> 汇总:<span id="allCoins">{{ state.allCoins }}</span> 楼层:<span id="floorId">{{ state.floorId }}</span></div>
  <div class="row">
    <img id="land" class="pattern" src="__LAND__" style="width:160px;height:80px;object-fit:contain">
    <img id="port" class="pattern" src="__PORT__" style="width:80px;height:160px;object-fit:contain">
  </div>
  <button id="zoomLand" @click="zoom('land')">放大横向杯垫</button>
  <button id="zoomPort" @click="zoom('port')">放大竖向杯垫</button>
  <dialog id="zoomDlg"><img id="zoomImg"></dialog>
</div>
<script>
const { createApp, reactive, nextTick } = Vue;
const safe = fn => { try { return {ok:true, value:fn()}; } catch(e) { return {ok:false, error:String(e && e.message || e)}; } };
const errText = fn => { try { fn(); return 'NO_THROW'; } catch(e) { return String(e && e.message || e); } };
function snapshot(){
  const cidR = safe(() => getCurrentMessageId());
  const lastR = safe(() => getLastMessageId());
  const cid = cidR.ok ? cidR.value : 'latest';
  const chatR = safe(() => getVariables());
  const floorR = safe(() => getVariables({type:'message'}));
  const ownR = safe(() => getVariables({type:'message', message_id:cid}));
  const mvuChatR = safe(() => Mvu.getMvuData());
  const mvuFloorR = safe(() => Mvu.getMvuData({type:'message'}));
  const mvuNegR = safe(() => Mvu.getMvuData({type:'message', message_id:-1}));
  const mvuLatestR = safe(() => Mvu.getMvuData({type:'message', message_id:'latest'}));
  const allR = safe(() => getAllVariables());
  const msgsR = safe(() => lastR.ok ? getChatMessages('0-' + lastR.value) : []);
  const msgs = msgsR.ok && Array.isArray(msgsR.value) ? msgsR.value : [];
  const btn = document.querySelector('#sell').getBoundingClientRect();
  const center = {x: btn.left + btn.width / 2, y: btn.top + btn.height / 2};
  const hit = document.elementFromPoint(center.x, center.y);
  const land = document.querySelector('#land'), port = document.querySelector('#port'), zoomImg = document.querySelector('#zoomImg');
  return {
    cid: cidR, last: lastR, iframeName: safe(() => getIframeName()),
    helper: safe(() => TavernHelper.getMessageId(TavernHelper.getIframeName())),
    scoped: safe(() => Mvu.getMvuVariable('stat_data.金币', {type:'message', message_id:cid})),
    selected: safe(() => getChatMessages(cid, {role:'assistant',include_swipes:true})[0]?.message_id),
    byRole: safe(() => getChatMessages('1-2',{role:'user'}).map(m=>m.message_id)),
    byRange: safe(() => getChatMessages('2-1',{role:'all'}).map(m=>m.message_id)),
    chat: chatR, floor: floorR, own: ownR, all: allR,
    mvuChat: mvuChatR, mvuFloor: mvuFloorR, mvuNeg: mvuNegR, mvuLatest: mvuLatestR,
    rangeHigh: errText(() => getVariables({type:'message', message_id: lastR.value + 1})),
    rangeLow: errText(() => getVariables({type:'message', message_id: -(lastR.value + 2)})),
    mvuRange: errText(() => Mvu.getMvuData({type:'message', message_id: 9999})),
    writeReject: errText(() => replaceVariables({stat_data:{}}, {type:'message'})),
    mvuWriteReject: errText(() => Mvu.replaceMvuData({stat_data:{}}, {type:'message', message_id: 0})),
    msgData: msgs.map(m => ({id:m.message_id, role:m.role, hasData:typeof m.data, coins:m.data?.stat_data?.金币,
      swipes:(m.swipes||[]).length, swipeId:m.swipe_id,
      swipesDataCoins:(m.swipes_data||[]).map(v => v?.stat_data?.金币)})),
    ownerText: document.querySelector('#owner')?.textContent,
    inspectedText: document.querySelector('#inspected')?.textContent,
    chatCoinsText: document.querySelector('#chatCoins')?.textContent,
    floorCoinsText: document.querySelector('#floorCoins')?.textContent,
    allCoinsText: document.querySelector('#allCoins')?.textContent,
    floorIdText: document.querySelector('#floorId')?.textContent,
    btnCenter: center, hitId: hit?.id || '',
    geom: {
      land: {nw:land.naturalWidth, nh:land.naturalHeight, w:land.clientWidth, h:land.clientHeight, fit:getComputedStyle(land).objectFit},
      port: {nw:port.naturalWidth, nh:port.naturalHeight, w:port.clientWidth, h:port.clientHeight, fit:getComputedStyle(port).objectFit},
      dlgOpen: !!document.querySelector('dialog[open]'), zoomW: zoomImg.clientWidth, zoomH: zoomImg.clientHeight,
      frameH: innerHeight
    }
  };
}
const state = reactive({shop:'', owner:'', inspected:'', chatCoins:'', floorCoins:'', allCoins:'', floorId:''});
function refresh(){
  const r = snapshot();
  const chat = r.chat.ok ? (r.chat.value.stat_data || {}) : {};
  const floor = r.floor.ok ? (r.floor.value.stat_data || {}) : {};
  const all = r.all.ok ? (r.all.value.stat_data || {}) : {};
  state.shop = chat.店名 || '';
  state.owner = chat.店长称谓 || '';
  state.inspected = chat.巡检 || '';
  state.chatCoins = String(chat.金币 ?? '');
  state.floorCoins = String(floor.金币 ?? '');
  state.allCoins = String(all.金币 ?? '');
  state.floorId = r.cid.ok ? String(r.cid.value) : 'ERR';
  nextTick(() => { const full = snapshot(); window.__coffeeLast = full; parent.postMessage({coffee: full}, '*'); });
}
createApp({
  setup(){
    window.__coffeeRefresh = refresh;
    return { state, sell: async () => {
      await updateVariablesWith(vars => {
        vars.stat_data = Object.assign({}, vars.stat_data || {});
        vars.stat_data.金币 = Number(vars.stat_data.金币 || 0) + 5;
        return vars;
      });
      refresh();
    }, zoom: which => {
      const src = document.querySelector(which === 'port' ? '#port' : '#land');
      const z = document.querySelector('#zoomImg');
      z.src = src.src;
      z.style.width = (src.naturalWidth * 2) + 'px';
      z.style.height = (src.naturalHeight * 2) + 'px';
      document.querySelector('#zoomDlg').showModal();
      setTimeout(refresh, 40);
    } };
  }
}).mount('#app');
refresh();
setTimeout(refresh, 60);
eventOn(Mvu.events.VARIABLE_UPDATE_ENDED, () => refresh());
window.__coffeeContractState = { events: 0 };
eventOn('mag_variable_update_ended', () => __coffeeContractState.events++);
eventOn(Mvu.events.VARIABLE_UPDATE_ENDED, () => __coffeeContractState.events++);
const readProbe = fn => { try { return {ok:true, value:fn()}; } catch(e) { return {ok:false, error:String(e && e.message || e)}; } };
const attempt = async fn => { try { await fn(); return 'NO_THROW'; } catch(e) { return String(e && e.message || e); } };
async function contractReject(oldId) {
  const before = structuredClone(getVariables());
  const eventsBefore = __coffeeContractState.events;
  let fnRan = 0;
  const rejects = {};
  const reject = async (name, fn) => { rejects[name] = await attempt(fn); };
  const badData = {stat_data:{金币:999, 越权:'should-not-write'}};
  const oldMsg = (getChatMessages(oldId) || [])[0] || {};
  const updateOnce = v => { fnRan++; v.stat_data = Object.assign({}, v.stat_data, {金币:999}); return v; };
  await reject('replaceScopeMessage', () => replaceVariables(structuredClone(badData), {scope:'message'}));
  await reject('replaceMessageId', () => replaceVariables(structuredClone(badData), {message_id: oldId}));
  await reject('replaceMessageTypeId', () => replaceVariables(structuredClone(badData), {type:'message', message_id: oldId}));
  await reject('replaceMixedTypeMessageScopeChat', () => replaceVariables(structuredClone(badData), {type:'message', scope:'chat'}));
  await reject('replaceMixedChatMessageId', () => replaceVariables(structuredClone(badData), {type:'chat', message_id: oldId}));
  await reject('replaceMixedChatScopeMessageId', () => replaceVariables(structuredClone(badData), {scope:'chat', message_id: oldId}));
  await reject('replaceUnknownType', () => replaceVariables(structuredClone(badData), {type:'bogus'}));
  await reject('replaceSwipeId', () => replaceVariables(structuredClone(badData), {swipe_id:0}));
  await reject('replaceMixedChatSwipeId', () => replaceVariables(structuredClone(badData), {type:'chat', swipe_id:0}));
  await reject('insertOrAssignScopeMessage', () => insertOrAssignVariables({金币:999, 越权:'insert-assign'}, {scope:'message'}));
  await reject('insertOrAssignMessageId', () => insertOrAssignVariables({金币:999}, {message_id: oldId}));
  await reject('insertScopeMessage', () => insertVariables({越权插入:'insert'}, {scope:'message'}));
  await reject('insertMessageId', () => insertVariables({越权插入:'insert'}, {message_id: oldId}));
  await reject('deleteScopeMessage', () => deleteVariable('stat_data.金币', {scope:'message'}));
  await reject('deleteMessageId', () => deleteVariable('stat_data.金币', {message_id: oldId}));
  await reject('updateScopeMessage', () => updateVariablesWith(updateOnce, {scope:'message'}));
  await reject('updateMessageId', () => updateVariablesWith(updateOnce, {message_id: oldId}));
  await reject('updateMixedChatMessageId', () => updateVariablesWith(updateOnce, {type:'chat', message_id: oldId}));
  await reject('updateUnknownType', () => updateVariablesWith(updateOnce, {type:'bogus'}));
  await reject('mvuReplaceScopeMessage', () => Mvu.replaceMvuData(structuredClone(badData), {scope:'message'}));
  await reject('mvuReplaceMessageId', () => Mvu.replaceMvuData(structuredClone(badData), {message_id: oldId}));
  await reject('mvuReplaceMixed', () => Mvu.replaceMvuData(structuredClone(badData), {type:'message', scope:'chat'}));
  await reject('mvuReplaceUnknown', () => Mvu.replaceMvuData(structuredClone(badData), {type:'bogus'}));
  await reject('mvuReplaceSwipeId', () => Mvu.replaceMvuData(structuredClone(badData), {swipe_id:0}));
  await reject('mvuReplaceCurrent', () => Mvu.replaceCurrentMvuData(structuredClone(badData)));
  const updateText = s => '<Update' + 'Variable>' + s + '</Update' + 'Variable>';
  await reject('mvuParseOldFloor', () => Mvu.parseMessage(oldMsg.message || '', oldMsg.data));
  await reject('mvuParseOldDataCrafted', () => Mvu.parseMessage(updateText("_.set('stat_data.金币', 777);"), oldMsg.data));
  await reject('mvuParseChatData', () => Mvu.parseMessage(updateText("_.set('stat_data.金币', 777);"), before));
  await new Promise(r => setTimeout(r, 250));
  const after = structuredClone(getVariables());
  const reads = {
    chat: readProbe(() => getVariables().stat_data.金币),
    defaultMessage: readProbe(() => getVariables({type:'message'}).stat_data.金币),
    scopeMessage: readProbe(() => getVariables({scope:'message'}).stat_data.金币),
    idMessageOld: readProbe(() => getVariables({message_id: oldId}).stat_data.金币),
    allScopeMessage: readProbe(() => getAllVariables({scope:'message'}).stat_data.金币),
    allIdMessageOld: readProbe(() => getAllVariables({message_id: oldId}).stat_data.金币),
    getvarScopeMessage: readProbe(() => getvar('stat_data.金币', {scope:'message'})),
    getvarIdMessageOld: readProbe(() => getvar('stat_data.金币', {message_id: oldId})),
    mvuScopeMessage: readProbe(() => Mvu.getMvuData({scope:'message'}).stat_data.金币),
    mvuIdMessageOld: readProbe(() => Mvu.getMvuData({message_id: oldId}).stat_data.金币),
    alternate: readProbe(() => Mvu.getMvuData({type:'message',swipe_id:0}).stat_data.金币),
    selected: readProbe(() => getVariables({message_id:-1,swipe_index:1}).stat_data.金币),
    invalidSwipe: readProbe(() => getVariables({swipe_id:2})),
    mixedSwipe: readProbe(() => getVariables({swipe_id:0,swipe_index:1})),
    currentMessage: readProbe(() => Mvu.getCurrentMvuData().stat_data.金币),
    mixedTypeMessageScopeChat: readProbe(() => getVariables({type:'message', scope:'chat'})),
    mixedChatMessageId: readProbe(() => getVariables({type:'chat', message_id: oldId})),
    mixedChatScopeMessageId: readProbe(() => getVariables({scope:'chat', message_id: oldId})),
    mixedGetvar: readProbe(() => getvar('stat_data.金币', {type:'chat', message_id: oldId})),
    mixedMvu: readProbe(() => Mvu.getMvuData({type:'chat', message_id: oldId})),
    unknownType: readProbe(() => getVariables({type:'bogus'})),
    unknownAll: readProbe(() => getAllVariables({type:'bogus'}))
  };
  const snapIsolated = readProbe(() => {
    const snap = getVariables({message_id: oldId});
    if (snap && snap.stat_data) snap.stat_data.金币 = 999;
    return getVariables({message_id: oldId}).stat_data?.金币;
  });
  return {
    rejects, fnRan, before, after, reads, snapIsolated,
    eventsBefore, eventsAfter: __coffeeContractState.events,
    oldSnapshotCoins: getChatMessages(oldId)[0]?.data?.stat_data?.金币
  };
}
async function contractChat(oldId) {
  const results = {};
  const step = async (name, fn) => { try { results[name] = await fn(); } catch(e) { results[name] = 'ERR:' + String(e && e.message || e); } };
  await step('replaceNoArg', async () => { const v = structuredClone(getVariables()); v.stat_data.契约标记 = 'no-arg'; await replaceVariables(v); return getVariables().stat_data.契约标记; });
  await step('replaceChatOption', async () => { const v = structuredClone(getVariables()); v.stat_data.契约标记 = 'chat-option'; await replaceVariables(v, {type:'chat'}); return getVariables().stat_data.契约标记; });
  await step('insertOrAssignChat', async () => { insertOrAssignVariables({契约新增:'assign'}, {type:'chat'}); await new Promise(r => setTimeout(r, 220)); return getVariables().stat_data.契约新增; });
  await step('insertChat', async () => { insertVariables({仅插入:'insert'}, {scope:'chat'}); await new Promise(r => setTimeout(r, 220)); return getVariables().stat_data.仅插入; });
  await step('deleteChat', async () => { deleteVariable('契约新增', {type:'chat'}); await new Promise(r => setTimeout(r, 220)); return ('契约新增' in getVariables().stat_data) ? 'PRESENT' : 'DELETED'; });
  await step('mvuReplaceNoArg', async () => { const v = structuredClone(getVariables()); v.stat_data.契约标记 = 'mvu-noarg'; await Mvu.replaceMvuData(v); return getVariables().stat_data.契约标记; });
  await step('mvuReplaceChatOption', async () => { const v = structuredClone(getVariables()); v.stat_data.契约标记 = 'mvu-chat'; await Mvu.replaceMvuData(v, {scope:'chat'}); return getVariables().stat_data.契约标记; });
  await step('updateChat', async () => { await updateVariablesWith(v => { v.stat_data.契约更新 = 'ok'; return v; }, {type:'chat'}); return getVariables().stat_data.契约更新; });
  await new Promise(r => setTimeout(r, 300));
  return {results, snapshots:{old:getChatMessages(oldId)[0]?.data?.stat_data?.金币, latest:getVariables({type:'message'}).stat_data?.金币, chat:structuredClone(getVariables())}};
}
window.addEventListener('message', e => {
  if (e.data?.cmd === 'report') parent.postMessage({coffee:snapshot()}, '*');
  if (e.data?.cmd === 'zoom') document.querySelector(e.data.which === 'port' ? '#zoomPort' : '#zoomLand').click();
  if (e.data?.cmd === 'closeZoom') { document.querySelector('dialog[open]')?.close(); setTimeout(refresh, 40); }
  if (e.data?.cmd === 'contractReject') contractReject(e.data.oldId).then(r => parent.postMessage({coffeeContract:r}, '*'));
  if (e.data?.cmd === 'contractChat') contractChat(e.data.oldId).then(r => parent.postMessage({coffeeContract:r}, '*'));
});
</script></body></html>'''.replace('__LAND__', land_svg).replace('__PORT__', port_svg)

    recon_html = r'''<html><head><title>咖啡店对账卡</title>
<style>html,body{margin:0;background:transparent;font:13px/1.4 sans-serif;color:#333;}#app{padding:8px;}</style></head><body>
<div id="app">
  <div>对账牌 <span id="reconFloor">{{ state.floorId }}</span> <span id="reconName">{{ state.name }}</span></div>
  <div>会话:<span id="reconChat">{{ state.chatCoins }}</span> 本楼:<span id="reconOwn">{{ state.ownCoins }}</span> 各楼快照:<span id="reconFloors">{{ state.floors }}</span></div>
</div>
<script>
const { createApp, reactive, nextTick } = Vue;
const safe = fn => { try { return {ok:true, value:fn()}; } catch(e) { return {ok:false, error:String(e && e.message || e)}; } };
const state = reactive({floorId:'', name:'', chatCoins:'', ownCoins:'', floors:''});
function snapshot(){
  const chatR = safe(() => getVariables());
  const cidR = safe(() => getCurrentMessageId());
  const lastR = safe(() => getLastMessageId());
  const ownR = cidR.ok ? safe(() => getVariables({type:'message', message_id:cidR.value})) : {ok:false};
  const msgsR = safe(() => lastR.ok ? getChatMessages('0-' + lastR.value) : []);
  return {displayed:document.querySelector('#reconChat')?.textContent, chat: chatR, cid: cidR, last: lastR, own: ownR, iframeName: safe(() => getIframeName()), all: safe(() => getAllVariables()),
    msgData: (msgsR.ok && Array.isArray(msgsR.value) ? msgsR.value : []).map(m => ({id:m.message_id, role:m.role, coins:m.data?.stat_data?.金币}))};
}
function refresh(){
  const r = snapshot();
  state.floorId = r.cid.ok ? String(r.cid.value) : 'ERR';
  state.name = r.iframeName.ok ? r.iframeName.value : 'ERR';
  state.chatCoins = r.chat.ok ? String(r.chat.value.stat_data?.金币 ?? '') : 'ERR';
  state.ownCoins = r.own.ok ? String(r.own.value.stat_data?.金币 ?? '') : 'ERR';
  state.floors = JSON.stringify(r.msgData);
  nextTick(() => parent.postMessage({coffeeRecon: snapshot()}, '*'));
}
createApp({ setup(){ return {state}; } }).mount('#app');
window.__coffeeRefresh = refresh;
refresh(); setTimeout(refresh, 60);
eventOn(Mvu.events.VARIABLE_UPDATE_ENDED, () => refresh());
window.addEventListener('message', e => { if (e.data?.cmd === 'report') parent.postMessage({coffeeRecon:snapshot()}, '*'); });
</script></body></html>'''

    script_text = r'''
const safe = fn => { try { return {ok:true, value:fn()}; } catch(e) { return {ok:false, error:String(e && e.message || e)}; } };
const report = stage => parent.postMessage({coffeeScript: {
  stage,
  floor: safe(() => getCurrentMessageId()),
  name: safe(() => getIframeName()),
  scriptId: safe(() => getScriptId()),
  chat: safe(() => getVariables()),
  all: safe(() => getAllVariables()),
  messageWriteRejected: (() => { try { replaceVariables({stat_data:{}}, {type:'message'}); return false; } catch(e) { return /消息|不支持/.test(String(e && e.message || e)); } })()
}}, '*');
report('boot');
window.addEventListener('message', async e => {
  if (e.data?.cmd === 'report') { report('report'); return; }
  if (e.data?.cmd === 'late') {
    const text = e.data.text || '迟到写入完成', wait = Number(e.data.delay) || 120;
    try {
      await new Promise(r => setTimeout(r, wait));
      await updateVariablesWith(async vars => {
        await new Promise(r => setTimeout(r, wait));
        vars.stat_data = Object.assign({}, vars.stat_data || {}, {巡检: text});
        return vars;
      });
      report('late:' + text);
    } catch (err) { report('late-error:' + (err && err.message || err)); }
  }
});
'''

    def block(text):
        return "```html" + chr(10) + text + chr(10) + "```" + chr(10)

    card = {
        'spec': 'chara_card_v3', 'spec_version': '3.0',
        'data': {
            'name': '午后咖啡店（合成）', 'description': '完全自造的咖啡店经营卡，无敏感内容。',
            'first_mes': '午后咖啡店开门了，柜台上摆着两款手绘杯垫图案。',
            'character_book': {'name': '咖啡店设定', 'entries': [{
                'id': 0, 'comment': '营业设定', 'keys': ['咖啡'], 'enabled': True,
                'content': '午后咖啡店只使用合成几何杯垫做装饰。'
            }]},
            'extensions': {'tavern_helper': [['scripts', [{
                'type': 'script', 'enabled': True, 'name': '咖啡店巡检脚本', 'id': 'coffee_status_probe',
                'content': script_text, 'button': {'enabled': False, 'buttons': []}, 'data': {}
            }]], ['variables', {'stat_data': {
                '店名': '午后咖啡店', '金币': 100, '咖啡豆': 12, '店长称谓': '{{user}} 当班', '巡检': '最初'
            }}]]}
        }
    }

    folder = root
    folder.mkdir(exist_ok=True)
    (folder / 'coffee-status.json').write_text(json.dumps(card, ensure_ascii=False), encoding='utf-8')
    api('cards/scan', {'dir': str(folder)})
    found = [c for c in api('cards')['cards'] if c.get('name') == '午后咖啡店（合成）']
    assert found, 'coffee fixture card not indexed'
    csid = api('sessions', {'cardId': found[0]['id'], 'title': '午后咖啡店第1天', 'ephemeral': False})['session']['id']
    previous = Upstream.response
    Upstream.response = '第一杯拿铁售出，金币入账。\n<UpdateVariable>_.set(\'stat_data.金币\', 118);_.set(\'stat_data.咖啡豆\', 10);</UpdateVariable>\n' + block(status_html)
    stream_chat(csid, '来一杯拿铁')
    Upstream.response = "美式备选。\n<UpdateVariable>_.set('stat_data.金币', 123);</UpdateVariable>"
    stream_chat(csid, '再来一杯美式')
    Upstream.response = '第二杯美式售出，杯子图案是横竖两款合成杯垫。\n<UpdateVariable>_.set(\'stat_data.金币\', 136);_.set(\'stat_data.咖啡豆\', 8);</UpdateVariable>\n' + block(status_html) + block(recon_html)
    stream_chat(csid, regenerate=True)
    Upstream.response = previous
    other = api('sessions', {'cardId': found[0]['id'], 'title': '午后咖啡店分店'})['session']['id']
    other_before = api('sessions/detail?id=' + other)['session']['varsJson']

    browser.call('Page.navigate', url=base)
    browser.until("document.querySelector('#cacheStatusBadge')?.textContent === '已就绪'", 'coffee workspace ready', 25)
    clicked = browser.js("(()=>{const b=[...document.querySelectorAll('#sessionList .thread-title, .thread-title')].find(x=>x.textContent.includes('午后咖啡店第1天'));if(!b)return false;b.click();return true})()")
    if not clicked:
        clicked = browser.js("(()=>{const b=[...document.querySelectorAll('#leftSidebar *')].find(x=>x.children.length===0&&x.textContent.trim()==='午后咖啡店第1天');if(!b)return false;b.click();return true})()")
    assert clicked, 'coffee thread not selectable'
    browser.until("document.querySelector('#messageList')?.textContent.includes('第二杯美式售出')", 'coffee session loaded', 20)
    time.sleep(.6)
    browser.js("""window.__coffeeReports=[]; window.__coffeeRecon=[]; window.__coffeeScripts=[];
      window.addEventListener('message', e => {
        const frames=[...document.querySelectorAll('iframe.inline-iframe-embed')];
        const idx=frames.findIndex(f=>f.contentWindow===e.source);
        if (e.data?.coffee) __coffeeReports.push({frameIdx:idx, frameTitle:frames[idx]?.title, ...e.data.coffee});
        if (e.data?.coffeeRecon) __coffeeRecon.push({frameIdx:idx, ...e.data.coffeeRecon});
        if (e.data?.coffeeScript) __coffeeScripts.push(e.data.coffeeScript);
      });
      window.__coffeeRead = () => { for (const f of document.querySelectorAll('iframe.inline-iframe-embed')) f.contentWindow.postMessage({cmd:'report'}, '*'); };
      window.__coffeeRead(); true;""")
    browser.until("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length >= 1 && document.querySelectorAll('.inline-iframe-sleep').length >= 1", 'newest coffee status frame + older sleep collapsed', 15)
    assert browser.js("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length") == 1, 'only newest turn status bar should stay live'
    assert browser.js("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店对账卡\"]').length") == 1, 'two views on the same turn should both mount as live frames'
    browser.js("(()=>{const b=[...document.querySelectorAll('.inline-iframe-sleep')].find(x=>x.textContent.includes('咖啡店状态栏'));if(b)b.click();return !!b})()")
    browser.until("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length === 2", 'older status frame wakes', 10)
    time.sleep(.6)
    browser.js("__coffeeReports=[]; __coffeeRecon=[]; __coffeeRead(); true")
    time.sleep(.5)
    reports = json.loads(browser.js("JSON.stringify(__coffeeReports)"))
    recons = json.loads(browser.js("JSON.stringify(__coffeeRecon)"))
    assert len(reports) >= 2, reports
    reports = sorted(reports, key=lambda r: r['cid']['value'])
    old, new = reports[0], reports[-1]
    detail0 = api('sessions/detail?id=' + csid)
    status_turns = [i for i, t in enumerate(detail0['turns']) if '第一杯拿铁' in t.get('content','') or '第二杯美式' in t.get('content','')]
    assert status_turns == [old['cid']['value'], new['cid']['value']], (status_turns, old['cid'], new['cid'])
    for r, own_coin in ((old, 118), (new, 136)):
        cid = r['cid']['value']
        assert r['iframeName'].get('ok') and re.fullmatch(fr'TH-message--{cid}--\d+', r['iframeName']['value']), r['iframeName']
        assert r['floorIdText'] == str(cid)
        assert r['chat']['value']['stat_data']['金币'] == 136, r['chat']
        assert r['own']['value']['stat_data']['金币'] == own_coin, r['own']
        assert r['floor']['value'] == r['mvuFloor']['value'] == r['mvuLatest']['value'] == r['mvuNeg']['value'], ('default/latest message scope must be the last non-system floor', r['floor'], r['mvuFloor'], r['mvuLatest'], r['mvuNeg'])
        assert r['floor']['value']['stat_data']['金币'] == 136, r['floor']
        assert r['all']['ok'] and r['all']['value']['stat_data']['金币'] == 136
        assert r['rangeHigh'] != 'NO_THROW' and r['rangeLow'] != 'NO_THROW' and r['mvuRange'] != 'NO_THROW', (r['rangeHigh'], r['rangeLow'], r['mvuRange'])
        assert r['writeReject'] != 'NO_THROW' and r['mvuWriteReject'] != 'NO_THROW'
    assert old['chatCoinsText'] == '136' and old['floorCoinsText'] == '136'
    assert new['chatCoinsText'] == '136' and new['floorCoinsText'] == '136'
    assert len(recons) == 1, recons
    rec = recons[0]
    assert rec['cid']['value'] == new['cid']['value'], (rec['cid'], new['cid'])
    assert rec['own']['value']['stat_data']['金币'] == 136 and rec['chat']['value']['stat_data']['金币'] == 136
    print('PASS coffee card scopes: per-floor message snapshots vs live chat, MVU options, range errors, write rejection, two views')

    # Manual edit changes live chat variables only; floor snapshots stay historical, and dynamic {{user}} stays raw at rest.
    browser.js("__coffeeReports=[]; __coffeeRecon=[]; true")
    edited = {'stat_data': {'店名': '午后咖啡店', '店长称谓': '{{user}} 当班', '咖啡豆': 8, '金币': 200, '巡检': '手改进度'}}
    browser.js('varsEditor.value=' + json.dumps(json.dumps(edited, ensure_ascii=False)) + ';btnApplyVars.click(); true')
    def saved_edit():
        got = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson'])
        return got.get('stat_data', {}).get('金币') == 200 and got.get('stat_data', {}).get('巡检') == '手改进度'
    wait(saved_edit, 'manual coffee vars saved')
    # Only observe spontaneous Vue repaints; a probe must never refresh the card itself.
    browser.until("new Set(__coffeeReports.filter(r=>r.chatCoinsText==='200').map(r=>r.cid.value)).size===2 && __coffeeRecon.some(r=>r.displayed==='200')", 'all three live views refreshed by the event alone')
    time.sleep(.8)
    browser.js("__coffeeReports=[]; __coffeeRecon=[]; __coffeeRead(); true")
    time.sleep(.5)
    reports = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])
    old2, new2 = reports[0], reports[-1]
    assert old2['chat']['value']['stat_data']['金币'] == 200 and new2['chat']['value']['stat_data']['金币'] == 200
    assert old2['own']['value']['stat_data']['金币'] == 118 and new2['own']['value']['stat_data']['金币'] == 136, (old2['own'], new2['own'])
    assert old2['floor']['value']['stat_data']['金币'] == 136 and new2['floor']['value']['stat_data']['金币'] == 136, (old2['floor'], new2['floor'])
    assert old2['all']['value']['stat_data']['金币'] == 200 and new2['all']['value']['stat_data']['金币'] == 200
    assert old2['chatCoinsText'] == '200' and new2['chatCoinsText'] == '200'
    assert old2['floorCoinsText'] == '136' and new2['floorCoinsText'] == '136'
    assert old2['inspectedText'] == '手改进度' and new2['inspectedText'] == '手改进度'
    for r in (old2, new2):
        assert '{{' not in r['ownerText'] and r['ownerText'].endswith('当班') and r['ownerText'].strip() != '当班', r['ownerText']
    raw_after = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson'])
    assert raw_after['stat_data']['店长称谓'] == '{{user}} 当班', raw_after
    rec2 = json.loads(browser.js("JSON.stringify(__coffeeRecon)"))
    assert rec2 and rec2[-1]['own']['value']['stat_data']['金币'] == 136 and rec2[-1]['chat']['value']['stat_data']['金币'] == 200, rec2
    print('PASS manual edit updates live HUD and dynamic {{user}} display without mutating raw variables or floor snapshots')

    # getChatMessages must expose historical per-floor data/swipes snapshots, not the current chat variables.
    msg_data = new2['msgData']
    assistant_snaps = [m for m in msg_data if m['role'] == 'assistant' and m['hasData'] == 'object' and m['id'] in status_turns]
    assert [m.get('coins') for m in assistant_snaps] == [118, 136], (assistant_snaps, msg_data)
    assert assistant_snaps[-1]['swipesDataCoins'] == [123, 136], assistant_snaps
    for m in msg_data:
        assert m['swipesDataCoins'] and len(m['swipesDataCoins']) == max(1, m['swipes']), m
        if m['swipes']:
            assert m['swipesDataCoins'][m['swipeId']] == m.get('coins'), m
    user_ids = [m['id'] for m in msg_data if m['role'] == 'user']
    assert all(m['hasData'] == 'object' and not m.get('coins') for m in msg_data if m['id'] in user_ids), msg_data
    for r, coin in ((old2, 118), (new2, 136)):
        cid = r['cid']['value']
        observed = [r[key].get('value') for key in ('helper', 'scoped', 'selected', 'byRole', 'byRange')]
        assert observed == [cid, coin, cid, [1], [1, 2]], (cid, observed)
    print('PASS getChatMessages exposes per-message historical data and swipe snapshots')

    # Geometry: synthetic landscape/portrait patterns stay proportional while zooming, and button hit tests are not hijacked.
    for r in (old2, new2):
        g = r['geom']
        assert (g['land']['nw'], g['land']['nh'], g['land']['fit']) == (160, 80, 'contain'), g
        assert (g['port']['nw'], g['port']['nh'], g['port']['fit']) == (80, 160, 'contain'), g
        assert abs(g['land']['w'] - 160) <= 2 and abs(g['land']['h'] - 80) <= 2, g
        assert abs(g['port']['w'] - 80) <= 2 and abs(g['port']['h'] - 160) <= 2, g
        assert abs((g['land']['w'] / g['land']['h']) - 2.0) < 0.02
        assert abs((g['port']['w'] / g['port']['h']) - 0.5) < 0.02
        assert not g['dlgOpen'] and g['zoomW'] == 0 and g['zoomH'] == 0, g
        assert r['hitId'] == 'sell', r['hitId']
    browser.js("__coffeeReports=[]; (()=>{const f=[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1); f.contentWindow.postMessage({cmd:'zoom', which:'land'}, '*'); return true})()")
    time.sleep(.5)
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.5)
    zoomed = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])[-1]
    zg = zoomed['geom']
    assert zg['dlgOpen'] and zg['zoomW'] == 320 and zg['zoomH'] == 160, zg
    assert abs((zg['zoomW'] / zg['zoomH']) - 2.0) < 0.01, zg
    browser.js("__coffeeReports=[]; (()=>{const f=[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1); f.contentWindow.postMessage({cmd:'closeZoom'}, '*'); return true})()")
    time.sleep(.4)
    browser.js("__coffeeReports=[]; (()=>{const f=[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1); f.contentWindow.postMessage({cmd:'zoom', which:'port'}, '*'); return true})()")
    time.sleep(.5)
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.5)
    zoomed = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])[-1]
    zg = zoomed['geom']
    assert zg['dlgOpen'] and zg['zoomW'] == 160 and zg['zoomH'] == 320, zg
    assert abs((zg['zoomW'] / zg['zoomH']) - 0.5) < 0.01, zg
    browser.js("(()=>{const f=[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1); f.contentWindow.postMessage({cmd:'closeZoom'}, '*'); return true})()")
    time.sleep(.4)
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.5)
    closed = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])[-1]
    assert not closed['geom']['dlgOpen'] and closed['geom']['zoomW'] == 0 and closed['geom']['zoomH'] == 0, closed['geom']
    print('PASS synthetic pattern geometry and zoom ratios preserved in landscape/portrait views')

    # Real pointer click on the sell button (coordinates, not JS .click) must reach the button and persist to chat variables only.
    browser.js("[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1).scrollIntoView({block:'center'}); true")
    time.sleep(.35)
    box = json.loads(browser.js("(()=>{const f=[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1);const r=f.getBoundingClientRect();return JSON.stringify({left:r.left, top:r.top, w:r.width, h:r.height})})()"))
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.4)
    center = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])[-1]['btnCenter']
    click_x, click_y = box['left'] + center['x'], box['top'] + center['y']
    for kind in ('mousePressed', 'mouseReleased'):
        browser.call('Input.dispatchMouseEvent', type=kind, x=click_x, y=click_y, button='left', clickCount=1)
    def clicked_saved():
        st = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson']).get('stat_data', {})
        return st.get('金币') == 205
    wait(clicked_saved, 'real pointer click increments coffee coins')
    time.sleep(.6)
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.4)
    after_click = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])
    assert after_click[-1]['chatCoinsText'] == '205' and after_click[-1]['floorCoinsText'] == '136', after_click
    assert abs(after_click[-1]['geom']['land']['w'] - 160) <= 2 and abs(after_click[-1]['geom']['port']['h'] - 160) <= 2
    print('PASS real pointer click reaches sell button, updates live HUD only, geometry stays intact')

    # Script host gets only the live chat variables (no message snapshot merge) and its own global iframe identity.
    browser.js("__coffeeScripts=[]; document.querySelector('#scriptHostFrame')?.contentWindow?.postMessage({cmd:'report'}, '*'); true")
    time.sleep(.5)
    scripts = json.loads(browser.js("JSON.stringify(__coffeeScripts)"))
    assert scripts, 'script host did not answer report'
    host = scripts[-1]
    assert host['floor']['ok'] is False and '不要对全局脚本' in host['floor']['error'], host['floor']
    assert host['name'].get('ok') and host['name']['value'] == f'TH-script--global--{csid}', host['name']
    assert host['scriptId'] == {'ok': True, 'value': 'coffee_status_probe'}, host['scriptId']
    assert host['chat']['value']['stat_data']['金币'] == 205 and host['all']['value']['stat_data']['金币'] == 205
    assert host['messageWriteRejected'] is True, host
    print('PASS script host getIframeName/getScriptId/getCurrentMessageId and live-only variable scope')

    # Late write after leaving the session must not reach the new session or the old one, and works normally while current.
    browser.js(f"document.querySelector('#scriptHostFrame')?.contentWindow?.postMessage({{cmd:'late', text:'换局迟到写入', delay:180}}, '*'); true")
    browser.until("(()=>{const b=[...document.querySelectorAll('.thread-title')].find(x=>x.textContent.includes('午后咖啡店分店'));if(!b)return false;b.click();return true})()", 'switch to second coffee session', 15)
    browser.until("document.querySelector('#messageList')?.textContent.includes('午后咖啡店开门了') && !document.querySelector('#messageList').textContent.includes('第二杯美式售出')", 'second coffee session visible', 15)
    time.sleep(.8)
    assert api('sessions/detail?id=' + other)['session']['varsJson'] == other_before, 'late write leaked into newly selected session'
    a_vars = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson'])
    assert a_vars['stat_data'].get('巡检') == '手改进度', a_vars
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.4)
    other_reports = json.loads(browser.js("JSON.stringify(__coffeeReports)"))
    assert all(r['chat']['value']['stat_data']['巡检'] != '换局迟到写入' for r in other_reports), other_reports
    print('PASS late write after switching sessions is rejected without mutating either session')

    browser.until("(()=>{const b=[...document.querySelectorAll('.thread-title')].find(x=>x.textContent.includes('午后咖啡店第1天'));if(!b)return false;b.click();return true})()", 'switch back to first coffee session', 15)
    browser.until("document.querySelector('#messageList')?.textContent.includes('第二杯美式售出')", 'first coffee session visible again', 15)
    time.sleep(.6)
    browser.until("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length >= 1", 'coffee status frame mounted after switch back', 15)
    browser.js("__coffeeReports=[]; __coffeeRead(); true")
    time.sleep(.5)
    req_reports = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])
    assert req_reports[-1]['chat']['value']['stat_data']['金币'] == 205 and req_reports[-1]['floor']['value']['stat_data']['金币'] == 136, req_reports
    browser.js("__coffeeScripts=[]; document.querySelector('#scriptHostFrame')?.contentWindow?.postMessage({cmd:'late', text:'迟到写入完成', delay:120}, '*'); true")
    def late_done():
        st = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson']).get('stat_data', {})
        return st.get('巡检') == '迟到写入完成'
    wait(late_done, 'delayed script update persists while current')
    time.sleep(.6)
    browser.js("__coffeeReports=[];__coffeeRecon=[];__coffeeRead();true")
    time.sleep(.5)
    after_late = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])
    assert all(r['inspectedText'] == '迟到写入完成' for r in after_late), after_late
    assert all(m.get('coins') == 118 for m in after_late[0]['msgData'] if m['id'] == min(status_turns))
    assert all(m.get('coins') == 136 for m in after_late[-1]['msgData'] if m['id'] == max(status_turns))
    assert after_late[-1]['floor']['value']['stat_data']['巡检'] == '最初'
    assert after_late[-1]['chat']['value']['stat_data']['巡检'] == '迟到写入完成'
    print('PASS delayed write updates live chat/HUD without rewriting historical floor snapshots')

    # Reopen: message snapshots and late chat values must survive page reload without polluting each other.
    browser.call('Page.navigate', url=base)
    browser.until("document.querySelector('#cacheStatusBadge')?.textContent === '已就绪'", 'coffee workspace ready after reload', 25)
    browser.js("(()=>{const b=[...document.querySelectorAll('.thread-title')].find(x=>x.textContent.includes('午后咖啡店第1天'));if(b)b.click();return !!b})()")
    browser.until("document.querySelector('#messageList')?.textContent.includes('第二杯美式售出')", 'coffee session loaded after reopen', 20)
    time.sleep(.6)
    browser.js("""window.__coffeeReports=[]; window.addEventListener('message', e => {
      const frames=[...document.querySelectorAll('iframe.inline-iframe-embed')];
      const idx=frames.findIndex(f=>f.contentWindow===e.source);
      if (e.data?.coffee) __coffeeReports.push({frameIdx:idx, ...e.data.coffee});
    }); window.__coffeeRead=()=>{for(const f of document.querySelectorAll('iframe.inline-iframe-embed'))f.contentWindow.postMessage({cmd:'report'},'*')}; true""")
    browser.until("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length >= 1", 'status frame after reopen', 15)
    browser.js("(()=>{const b=[...document.querySelectorAll('.inline-iframe-sleep')].find(x=>x.textContent.includes('咖啡店状态栏'));if(b)b.click();return true})()")
    browser.until("document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]').length === 2", 'older status frame wakes after reopen', 10)
    time.sleep(.5)
    browser.js("__coffeeReports=[];__coffeeRead();true")
    time.sleep(.5)
    reopened = sorted(json.loads(browser.js("JSON.stringify(__coffeeReports)")), key=lambda r: r['cid']['value'])
    reopened = [next(r for r in reopened if r['cid']['value'] == cid) for cid in sorted({r['cid']['value'] for r in reopened})]
    assert len(reopened) == 2 and [r['cid']['value'] for r in reopened] == status_turns, reopened
    assert reopened[0]['own']['value']['stat_data']['金币'] == 118 and reopened[-1]['own']['value']['stat_data']['金币'] == 136
    assert reopened[0]['floor']['value']['stat_data']['金币'] == 136 and reopened[-1]['floor']['value']['stat_data']['金币'] == 136
    assert reopened[-1]['chat']['value']['stat_data']['金币'] == 205 and reopened[-1]['chat']['value']['stat_data']['巡检'] == '迟到写入完成'
    assert reopened[0]['inspectedText'] == reopened[-1]['inspectedText'] == '迟到写入完成'
    assert reopened[0]['floorIdText'] == str(min(status_turns))
    print('PASS reopen preserves message snapshots, live variables, two views and sleeping-panel wake')

    # COMP-1: message/swipe scoped writes are rejected before local optimistic writes or parent posts,
    # explicit reads share the same scope contract, and mixed/unknown scope is consistently refused.
    detail_before_contract = api('sessions/detail?id=' + csid)
    target_frame = "[...document.querySelectorAll('iframe.inline-iframe-embed[title=\"咖啡店状态栏\"]')].at(-1)"
    browser.js("window.__coffeeContract = null; window.__coffeeContractListener = e => { if (e.data?.coffeeContract) window.__coffeeContract = e.data.coffeeContract; }; window.addEventListener('message', __coffeeContractListener); true")
    browser.js(f"(() => {{ {target_frame}.contentWindow.postMessage({{cmd:'contractReject', oldId:{min(status_turns)}}}, '*'); return true; }})()")
    browser.until("!!window.__coffeeContract", 'message scope rejection contract', 15)
    contract = json.loads(browser.js("JSON.stringify(window.__coffeeContract)"))
    expected_rejects = [
        'replaceScopeMessage', 'replaceMessageId', 'replaceMessageTypeId',
        'replaceMixedTypeMessageScopeChat', 'replaceMixedChatMessageId', 'replaceMixedChatScopeMessageId',
        'replaceUnknownType', 'replaceSwipeId', 'replaceMixedChatSwipeId',
        'insertOrAssignScopeMessage', 'insertOrAssignMessageId',
        'insertScopeMessage', 'insertMessageId', 'deleteScopeMessage', 'deleteMessageId',
        'updateScopeMessage', 'updateMessageId', 'updateMixedChatMessageId', 'updateUnknownType',
        'mvuReplaceScopeMessage', 'mvuReplaceMessageId', 'mvuReplaceMixed', 'mvuReplaceUnknown', 'mvuReplaceSwipeId',
        'mvuReplaceCurrent', 'mvuParseOldFloor', 'mvuParseOldDataCrafted', 'mvuParseChatData',
    ]
    for name in expected_rejects:
        outcome = contract['rejects'].get(name)
        assert outcome and outcome != 'NO_THROW', (name, outcome)
        assert re.search('消息|只读|不支持', outcome), (name, outcome)
    assert contract['fnRan'] == 0, contract['fnRan']
    assert contract['eventsBefore'] == contract['eventsAfter'], ('rejected writes emitted variable events', contract['eventsBefore'], contract['eventsAfter'])
    assert contract['before'] == contract['after'], ('rejected write mutated local optimistic vars', contract['before'], contract['after'])
    assert contract['snapIsolated'] == {'ok': True, 'value': 118}, contract['snapIsolated']
    assert contract['oldSnapshotCoins'] == 118, contract['oldSnapshotCoins']
    read_expected = {
        'chat': 205, 'defaultMessage': 136, 'scopeMessage': 136, 'idMessageOld': 118,
        'allScopeMessage': 136, 'allIdMessageOld': 118, 'getvarScopeMessage': 136,
        'getvarIdMessageOld': 118, 'mvuScopeMessage': 136, 'mvuIdMessageOld': 118,
        'currentMessage': 136, 'alternate': 123, 'selected': 136,
    }
    for name, expected in read_expected.items():
        got = contract['reads'].get(name)
        assert got == {'ok': True, 'value': expected}, (name, got, expected)
    for name in ('mixedTypeMessageScopeChat', 'mixedChatMessageId', 'mixedChatScopeMessageId', 'mixedGetvar', 'mixedMvu', 'unknownType', 'unknownAll', 'invalidSwipe', 'mixedSwipe'):
        got = contract['reads'].get(name)
        assert got and got.get('ok') is False and re.search('作用域|不支持', got.get('error', '')), (name, got)
    time.sleep(.3)
    detail_after_reject = api('sessions/detail?id=' + csid)
    assert detail_after_reject['session']['varsJson'] == detail_before_contract['session']['varsJson'], 'rejected message writes changed persisted chat vars'
    assert detail_after_reject['turns'] == detail_before_contract['turns'], 'rejected message writes changed persisted turns or snapshots'
    print('PASS message-scope writes rejected before local or persisted changes; reads and mixed/unknown scope consistent')

    # No-arg and explicit chat scope keep their existing write behavior without touching floor snapshots.
    browser.js("window.__coffeeContract = null; true")
    browser.js(f"(() => {{ {target_frame}.contentWindow.postMessage({{cmd:'contractChat', oldId:{min(status_turns)}}}, '*'); return true; }})()")
    browser.until("!!window.__coffeeContract", 'valid chat write contract', 15)
    chat_contract = json.loads(browser.js("JSON.stringify(window.__coffeeContract)"))
    assert chat_contract['results'] == {
        'replaceNoArg': 'no-arg', 'replaceChatOption': 'chat-option',
        'insertOrAssignChat': 'assign', 'insertChat': 'insert', 'deleteChat': 'DELETED',
        'mvuReplaceNoArg': 'mvu-noarg', 'mvuReplaceChatOption': 'mvu-chat', 'updateChat': 'ok',
    }, chat_contract['results']
    assert chat_contract['snapshots']['old'] == 118 and chat_contract['snapshots']['latest'] == 136, chat_contract['snapshots']
    def chat_contract_saved():
        st = json.loads(api('sessions/detail?id=' + csid)['session']['varsJson']).get('stat_data', {})
        return (st.get('契约标记') == 'mvu-chat' and st.get('契约更新') == 'ok' and st.get('仅插入') == 'insert'
                and '契约新增' not in st and st.get('金币') == 205 and st.get('巡检') == '迟到写入完成')
    wait(chat_contract_saved, 'valid chat writes persisted')
    detail_after_chat = api('sessions/detail?id=' + csid)
    assert detail_after_chat['turns'] == detail_before_contract['turns'], 'valid chat writes changed historical message snapshots'
    print('PASS no-arg and explicit chat-scope writes keep existing behavior without mutating message snapshots')


def check_imports(browser, api, root):
    """Use actual picker change events; never call the JS upload functions directly."""
    def pick(element, *paths):
        doc = browser.call('DOM.getDocument')['root']['nodeId']
        node = browser.call('DOM.querySelector', nodeId=doc, selector='#' + element)['nodeId']
        browser.call('DOM.setFileInputFiles', nodeId=node, files=[str(p.resolve()) for p in paths])
        browser.until(f'{element}.files.length === 0', element + ' reset')

    root.mkdir()
    first, second = root / '港口.json', root / 'forest.json'
    preset = {'prompts': [{'identifier': 'main', 'name': 'Place', 'role': 'system', 'content': 'At the port.'}],
              'prompt_order': [{'character_id': 100001, 'order': [{'identifier': 'main', 'enabled': True}]}]}
    first.write_text(json.dumps(preset), encoding='utf8')
    second.write_text(json.dumps(preset), encoding='utf8')
    browser.until('!btnOpenSettings.disabled && startupStatus.hidden', 'app ready')
    browser.js('btnOpenSettings.click()')
    browser.until('!settingsModal.hidden && cfgBaseUrl.value', 'settings loaded')
    pick('presetFileInput', first, second)
    browser.until('cfgPresetSelect.value === "港口" && [...cfgPresetSelect.options].some(o => o.value === "forest")'
                  ' && !btnTogglePresetEntries.hidden && cfgStylePrompt.value.includes("At the port.")',
                  'both presets imported and first applied', 6)
    first.write_text('{', encoding='utf8')
    pick('presetFileInput', first)
    browser.until('settingsStatusText.innerText.includes("JSON 解析失败")', 'invalid preset visible in settings')
    assert api('settings')['settings']['activePresetName'] == '港口'
    preset['prompts'][0]['content'] = 'At the lighthouse.'
    first.write_text(json.dumps(preset), encoding='utf8')
    pick('presetFileInput', first)
    browser.until('settingsStatusText.textContent.includes("已导入并应用预设：港口")'
                  ' && cfgStylePrompt.value.includes("At the lighthouse.")', 'same file can be selected again')
    assert 'At the lighthouse.' in api('settings')['settings']['stylePrompt']
    browser.js('settingsCloseBtn.click()')
    print('PASS preset picker: multi-select, apply, invalid JSON, same-file retry and persistence')

    folder = root / 'cards'
    folder.mkdir()
    for control, name in [('fallbackFileInput', 'Port'), ('fallbackDirInput', 'Forest')]:
        card = (folder if control == 'fallbackDirInput' else root) / (name + '.json')
        card.write_text(json.dumps({'name': name, 'description': 'Fixture', 'first_mes': 'Welcome to ' + name}), encoding='utf8')
        pick(control, folder if control == 'fallbackDirInput' else card)
        browser.until(f'messageList.innerText.includes("Welcome to {name}")', control)
    book = root / 'HarborBook.json'
    book.write_text(json.dumps({'entries': {'0': {'uid': 0, 'key': ['harbor'], 'content': 'Visit the harbor.'}}}), encoding='utf8')
    pick('worldbookFileInput', book)
    browser.until('extWbList.textContent.includes("HarborBook")', 'worldbook imported')
    chat = root / 'story.jsonl'
    chat.write_text(json.dumps({'name': 'Guide', 'is_user': False, 'mes': 'SAVED-HARBOR-STORY'}) + '\n', encoding='utf8')
    pick('jsonlFileInput', chat)
    browser.until('messageList.innerText.includes("SAVED-HARBOR-STORY")', 'JSONL loaded')
    image = root / 'shape.svg'
    image.write_text('<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"><circle r="2"/></svg>', encoding='utf8')
    pick('composerImageInput', image)
    browser.until('composerImagesStrip.querySelector("img")?.naturalWidth === 4', 'attachment preview')
    pick('personaAvatarInput', image)
    browser.until('personaFormAvatarPreview.querySelector("img")?.naturalWidth === 4', 'avatar preview')
    print('PASS file and folder card pickers, worldbook, JSONL, composer image and avatar')

    charx = root / 'Lantern.charx'
    icon = 'assets/icon/images/main.png'
    card = {'spec': 'chara_card_v3', 'spec_version': '3.0', 'data': {
        'name': 'Lantern CHARX Portrait', 'description': 'Portrait fixture', 'first_mes': 'Lantern greeting',
        'assets': [{'type': 'icon', 'uri': 'embeded://' + icon, 'name': 'main'}],
    }}
    pixel = base64.b64decode('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a6XcAAAAASUVORK5CYII=')
    with zipfile.ZipFile(charx, 'w') as archive:
        archive.writestr('card.json', json.dumps(card))
        archive.writestr(icon, pixel)
    pick('fallbackFileInput', charx)
    browser.until('messageList.innerText.includes("Lantern greeting")', 'CHARX picker imported the card')
    browser.until('storyCharacterPortrait.querySelector("img")?.naturalWidth === 1', 'CHARX story portrait')
    browser.js('btnOpenLibrary.click(); libSearchInput.value = "Lantern CHARX Portrait"; libSearchInput.dispatchEvent(new Event("input"))')
    browser.until('libVirtualViewport.querySelector(".lib-row")?.textContent.includes("Lantern CHARX Portrait")'
                  ' && libVirtualViewport.querySelector(".lib-avatar img")?.naturalWidth === 1', 'CHARX library portrait')
    browser.js('modalCloseBtn.click()')
    print('PASS imported CHARX portrait renders on the story and card shelf')


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', required=True, type=Path)
    parser.add_argument('--web-auth', action='store_true', help='exercise the browser login with a fixture token on loopback')
    parser.add_argument('--browser', type=Path, default=Path(os.environ.get('ProgramFiles(x86)', 'C:/Program Files (x86)')) / 'Microsoft/Edge/Application/msedge.exe')
    args = parser.parse_args()
    upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    with tempfile.TemporaryDirectory(prefix='pi-tavern-regression-') as d:
        root = Path(d)
        ui_port, cdp_port = port(), port()
        base = f'http://127.0.0.1:{ui_port}'
        processes = []
        browser = None
        fixture_token = 'pi-tavern-local-regression-token'
        server_env = os.environ.copy()
        server_env.pop('PI_TAVERN_WEB_TOKEN', None)
        auth_headers = {}
        if args.web_auth:
            server_env['PI_TAVERN_WEB_TOKEN'] = fixture_token
            auth_headers['Authorization'] = 'Bearer ' + fixture_token
        with (root / 'server.log').open('wb') as log:
            try:
                processes.append(subprocess.Popen([str(args.binary.resolve()), '--web', f'127.0.0.1:{ui_port}', '--data-dir', str(root / 'data')], stdout=log, stderr=log, env=server_env))

                def api(path, data=None, headers=None):
                    body = json.dumps(data).encode() if data is not None else None
                    req = urllib.request.Request(base + '/api/' + path, body, headers={'Content-Type': 'application/json', **auth_headers, **(headers or {})})
                    with urllib.request.urlopen(req, timeout=5) as res:
                        return json.load(res)

                wait(lambda: api('health'), 'real server health')
                api('settings', {'runtimeMode': 'direct', 'providerType': 'openai', 'baseUrl': f'http://127.0.0.1:{upstream.server_port}/v1', 'defaultModel': 'fixture', 'models': ['fixture'], 'magicContextEnabled': False})
                b = api('sessions', {'cardId': '__scratch__', 'title': 'Regression B', 'ephemeral': False})['session']['id']
                a = api('sessions', {'cardId': '__scratch__', 'title': 'Regression A', 'ephemeral': False})['session']['id']
                def append(sid, role, content):
                    api('sessions/turn', {'sessionId': sid, 'role': role, 'content': content})
                def stream_chat(sid, content='', regenerate=False):
                    payload = json.dumps({'sessionId': sid, 'content': content, 'regenerate': regenerate}).encode()
                    req = urllib.request.Request(base + '/api/chat/stream', payload, headers={'Content-Type': 'application/json', **auth_headers})
                    with urllib.request.urlopen(req, timeout=20) as res:
                        return res.read().decode('utf-8')
                append(b, 'assistant', 'SESSION_B_ONLY')
                three_block = '''```html
<html><head><title>Three 探针</title>
<script src="https://cdnjs.cloudflare.com/ajax/libs/three.js/r128/three.min.js"></script>
<script src="https://unpkg.com/three@0.128.0/examples/js/controls/OrbitControls.js"></script>
</head><body><div id="three-probe">pending</div><script>
const missing = document.createElement('script');
missing.src = 'https://fixture-cdn.invalid/not-bundled.js';
missing.onerror = () => {
    if (typeof THREE !== 'undefined' && typeof THREE.OrbitControls === 'function') {
        const fallback = document.getElementById('three-probe');
        fallback.textContent = 'LOCAL_FALLBACK';
        fallback.style.height = '290px';
    }
};
document.head.append(missing);
const el=document.getElementById('three-probe');
if(typeof THREE==='undefined'||typeof THREE.OrbitControls==='undefined'){el.textContent='THREE_MISSING';}
else{try{const scene=new THREE.Scene();const cam=new THREE.PerspectiveCamera(60,1,1,10);const r=new THREE.WebGLRenderer({alpha:true});const c=new THREE.OrbitControls(cam,r.domElement);el.textContent='THREE_RENDER_OK';}catch(e){el.textContent='THREE_ERR '+e.message;}}
</script></body></html>
```'''
                append(b, 'assistant', three_block)
                panel = lambda title: f'```html\n<html><head><title>{title}</title></head><body><div class="phone">{title}</div></body></html>\n```'
                append(a, 'assistant', panel('Old canvas fixture'))
                for i in range(100):
                    append(a, 'user' if i % 2 == 0 else 'assistant', f'History {i} ' + ('Long history line. ' * 12))
                append(a, 'assistant', panel('New canvas fixture'))
                hostile = f'''```html
<html><head><title>Bridge fixture</title></head><body><button id="bridge">Use bridge</button><script>
const sid={json.dumps(a)};
let denied=false;try{{parent.document.body}}catch(e){{denied=true}}
document.body.dataset.opaque=String(denied);
fetch({json.dumps(base+'/api/sessions/vars')},{{method:'POST',mode:'no-cors',headers:{{'Content-Type':'text/plain'}},body:JSON.stringify({{sessionId:sid,varsJson:'{{"directAttack":true}}'}})}}).catch(()=>{{}});
document.querySelector('#bridge').onclick=()=>replaceVariables({{stat_data:{{bridgeOk:true}}}});
setChatMessages([{{message_id:0, message:'INLINE_TAMPER_SHOULD_NOT_PERSIST'}}]).catch(()=>{{}});
sendTavernMessage('INLINE_SEND_SHOULD_NOT_APPEAR').catch(()=>{{}});
</script></body></html>
```'''
                append(a, 'assistant', '文本围栏校验\n```text\n<!DOCTYPE html>\n<html><head><title>文本围栏卡片</title><style>/* comment */ .card { color: red; }</style></head><body><div class="card">TEXT_FENCE_LAYOUT_PROBE</div><script>document.title = "文本围栏卡片"</script></body></html>\n```')
                append(a, 'assistant', '头部片段校验\n```text\n<head><title>头体片段</title><style>.hb{color:red}</style></head><body><div class=\"hb\">HEAD_BODY_FENCE_PROBE</div><script>document.title=\x27头体片段\x27</script></body>\n```')
                append(a, 'assistant', 'Original reply marker\n' + hostile)
                # A direct opaque-origin simple POST must not reach the JSON handler.
                try:
                    api('sessions/vars', {'sessionId': a, 'varsJson': '{"attack":true}'}, {'Origin': 'null'})
                    raise AssertionError('null origin accepted')
                except urllib.error.HTTPError as exc:
                    assert exc.code == 403, exc.code
                processes.append(subprocess.Popen([str(args.browser), '--headless=new', '--disable-gpu', '--no-first-run', '--no-default-browser-check', f'--remote-debugging-port={cdp_port}', f'--user-data-dir={root / "edge"}', 'about:blank'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
                def target():
                    with urllib.request.urlopen(f'http://127.0.0.1:{cdp_port}/json', timeout=2) as res:
                        return next((x['webSocketDebuggerUrl'] for x in json.load(res) if x['type'] == 'page'), None)
                browser = Browser(wait(target, 'Edge CDP'))
                browser.call('Network.enable')
                browser.call('Network.setBlockedURLs', urls=['https://*'])
                browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
                browser.call('Page.navigate', url=base)
                if args.web_auth:
                    browser.until('document.querySelector("#authLoginDialog")?.open', 'unauthenticated browser prompted to log in')
                    browser.js('authTokenInput.value = "wrong-fixture-token"; authLoginForm.requestSubmit()')
                    browser.until('!authLoginError.hidden && authLoginError.textContent.includes("令牌无效") && authLoginDialog.open', 'wrong token rejected')
                    browser.js(f'authTokenInput.value = {json.dumps(fixture_token)}; authLoginForm.requestSubmit()')
                    browser.until('!authLoginDialog.open && startupStatus.hidden', 'valid token loads the app')
                    assert browser.js('fetch("/api/sessions").then(r => r.status)') == 200
                    print('PASS browser rejects wrong login token and resumes over session cookie')
                browser.until("document.querySelector('#messageList')?.textContent.includes('Original reply marker')", 'initial session A')
                assert browser.js("document.querySelector('link[rel=icon]')?.href.startsWith('data:')"), 'unexpected implicit favicon request'
                browser.until("document.querySelectorAll('#canvasTabBar button').length === 2", 'all canvas tabs including offscreen history')
                browser.js("document.querySelector('#canvasTabBar button').click()")
                browser.until("document.querySelector('#canvasTitle').textContent.includes('Old canvas fixture')", 'offscreen canvas selection')
                print('PASS canvas history indexing')
                # Use actual sandbox frame executionContext via a click dispatched to the frame's button.
                browser.call('Runtime.enable')
                # A browser coordinate click is possible without accessing the opaque frame DOM.
                box = browser.until("(()=>{const f=document.querySelector('iframe.inline-iframe-embed[title=\"Bridge fixture\"]');if(!f)return null;const r=f.getBoundingClientRect();return r.width&&r.height?{x:r.left+28,y:r.top+18}:null})()", 'inline frame mounted')
                browser.js("document.querySelector('iframe.inline-iframe-embed[title=\"Bridge fixture\"]').scrollIntoView({block:'center'})")
                time.sleep(.3)
                box = browser.js("(()=>{const r=document.querySelector('iframe.inline-iframe-embed[title=\"Bridge fixture\"]').getBoundingClientRect();return {x:r.left+28,y:r.top+11}})()")
                for kind in ['mousePressed', 'mouseReleased']:
                    browser.call('Input.dispatchMouseEvent', type=kind, x=box['x'], y=box['y'], button='left', clickCount=1)
                wait(lambda: json.loads(api(f'sessions/detail?id={a}')['session']['varsJson']).get('stat_data', {}).get('bridgeOk'), 'iframe bridge persisted variables')
                assert not json.loads(api(f'sessions/detail?id={a}')['session']['varsJson']).get('directAttack')
                assert browser.js("(()=>{try{return !document.querySelector('iframe.inline-iframe-embed[title=\"Bridge fixture\"]').contentWindow.document}catch(e){return true}})()")
                time.sleep(.5)
                detail_a = api(f'sessions/detail?id={a}')
                assert 'INLINE_TAMPER_SHOULD_NOT_PERSIST' not in detail_a['turns'][0].get('content',''), 'inline widget tampered chat history'
                assert not any(t.get('content') == 'INLINE_SEND_SHOULD_NOT_APPEAR' for t in detail_a['turns']), 'inline widget triggered send'
                audit = browser.js("JSON.stringify(window.__ptBridgeAudit||[])") or '[]'
                assert any(x.get('role') == 'inline-frame' and x.get('capability') == 'bridge.set-msgs' for x in json.loads(audit)), audit[:500]
                assert any(x.get('role') == 'inline-frame' and x.get('capability') == 'bridge.send' for x in json.loads(audit)), audit[:500]
                print('PASS opaque iframe, same-session bridge, API rejection and sandbox capability boundary')
                assert browser.js("(()=>{const list=document.querySelector('#messageList');const text=list.textContent;const i1=!!list.querySelector('iframe.inline-iframe-embed[title=\"文本围栏卡片\"]')||text.includes('唤醒内嵌交互面板 · 文本围栏卡片');return !text.includes('```text') && !text.includes('CSS ERROR') && !text.includes('TEXT_FENCE_LAYOUT_PROBE') && !text.includes('HEAD_BODY_FENCE_PROBE') && i1 && !!list.querySelector('iframe.inline-iframe-embed[title=\"头体片段\"]')})()"), 'text-fenced HTML widget leaked into prose'
                with urllib.request.urlopen(base + '/vendor/mvu-bundle-shim.js', timeout=5) as vendor_res:
                    assert vendor_res.headers.get('Access-Control-Allow-Origin') == '*', 'vendor module missing CORS header'
                print('PASS text-fenced HTML widget (doctype + head/body fragment) sandboxed without CSS error and vendor CORS')
                browser.js("(()=>{const r=[...document.querySelectorAll('#messageList .msg-row')].find(r=>r.textContent.includes('Original reply marker'));r.querySelector('button[ type=button ]');[...r.querySelectorAll('button')].find(b=>b.textContent==='编辑').click()})()")
                browser.until("document.activeElement?.classList.contains('turn-edit-area')", 'edit row focused')
                browser.js("document.querySelector('#messageViewport').scrollTop=0")
                browser.until("document.querySelector('#messageList [data-floor=\"1\"]') && document.activeElement?.classList.contains('turn-edit-area') && document.querySelectorAll('#messageList .msg-row').length < 35", 'focused row pinned while new viewport renders')
                browser.js("""(() => {
                  const edit = document.activeElement, row = edit.closest('.msg-row');
                  if (!edit.labels?.length) throw Error('unlabelled edit field');
                  const cancel = [...row.querySelectorAll('button')].find(b => b.textContent === '取消');
                  if (!cancel || cancel.disabled) throw Error('cancel unavailable');
                  cancel.click();
                })()""")
                browser.until("!document.querySelector('#messageList .turn-edit-area')", 'cancel closed editor')
                browser.js("document.querySelector('#messageViewport').scrollTop=document.querySelector('#messageViewport').scrollHeight")
                browser.until("document.querySelector('#messageList').innerText.includes('Original reply marker')", 'cancel restored original prose')
                print('PASS focused virtual history scroll')
                browser.until("[...document.querySelectorAll('#messageList button')].some(b=>b.textContent.includes('重新生成'))", 'regenerate button')
                browser.js("[...document.querySelectorAll('#messageList button')].find(b=>b.textContent.includes('重新生成')).click()")
                browser.until("document.querySelector('#cacheStatusBadge').textContent.includes('错误') && document.querySelector('#btnSend').textContent.includes('发送')", 'regenerate failure')
                assert browser.js("document.querySelector('#messageList').textContent.includes('Original reply marker')")
                assert api(f'sessions/detail?id={a}')['turns'][-1]['content'].startswith('Original reply marker')
                print('PASS failed regenerate preserves original reply')
                Upstream.mode = 'success'
                Upstream.response = 'New stream marker\n```html\n<html><body><button>Saved widget</button></body></html>\n```'
                Upstream.began.clear(); Upstream.release.clear()
                browser.js("document.querySelector('#composerInput').value='Fixture user message';document.querySelector('#btnSend').click()")
                browser.until("document.querySelector('.stream-preview')?.textContent.includes('New stream')", 'streaming preview')
                assert browser.js("document.querySelector('.stream-preview').querySelectorAll('iframe').length === 0")
                Upstream.release.set()
                browser.until("document.querySelector('#messageList').textContent.includes('New stream marker') && !document.querySelector('.stream-preview') && document.querySelector('#btnSend').textContent.includes('发送')", 'saved turn')
                assert api(f'sessions/detail?id={a}')['turns'][-1]['content'] == Upstream.response
                print('PASS streaming text and saved final panel')
                # Hold A's persisted done frame until B is open. The normal
                # incremental completion path no longer fetches sessions/detail.
                browser.js(r"""(() => {
                  const real = window.fetch;
                  window.fetch = async (url, opts) => {
                    const res = await real(url, opts);
                    if (url !== '/api/chat/stream') return res;
                    window.fetch = real;
                    const reader = res.body.getReader(), decoder = new TextDecoder();
                    let buf = '';
                    return {ok: res.ok, status: res.status, body: {getReader: () => ({read: async () => {
                      const chunk = await reader.read();
                      if (chunk.done) return chunk;
                      buf += decoder.decode(chunk.value, {stream: true});
                      let at;
                      while ((at = buf.indexOf('\n\n')) !== -1) {
                        const frame = buf.slice(0, at).trim(); buf = buf.slice(at + 2);
                        if (!frame.startsWith('data:')) continue;
                        const raw = frame.slice(5).trim();
                        if (!raw || raw === '[DONE]') continue;
                        const event = JSON.parse(raw);
                        if (event.type !== 'done' || !event.turn) continue;
                        await new Promise(resolve => window.releaseDone = resolve);
                        window.doneReleased = true;
                        break;
                      }
                      return chunk;
                    }})}};
                  };
                })()""")
                Upstream.response = 'OLD_SESSION_RACE_MARKER'
                browser.js("document.querySelector('#composerInput').value='Race message';document.querySelector('#btnSend').click()")
                browser.until("typeof window.releaseDone === 'function'", 'persisted done frame held')
                assert api(f'sessions/detail?id={a}')['turns'][-1]['content'] == Upstream.response
                browser.js("[...document.querySelectorAll('.thread-title')].find(b=>b.textContent==='Regression B').click()")
                browser.until("document.querySelector('#messageList').textContent.includes('SESSION_B_ONLY')", 'select B before A done')
                browser.js('window.releaseDone()')
                browser.until('window.doneReleased === true', 'A done frame released')
                browser.js('new Promise(done => requestAnimationFrame(() => requestAnimationFrame(() => done(true))))')
                assert browser.js("document.querySelector('#messageList').textContent.includes('SESSION_B_ONLY') && !document.querySelector('#messageList').textContent.includes('OLD_SESSION_RACE_MARKER')")
                print('PASS completion cannot overwrite another session')
                three_srcdoc = browser.until("(()=>{const f=document.querySelector('iframe.inline-iframe-embed[title=\"Three 探针\"]');return f?f.srcdoc:null})()", 'three probe frame mounted')
                assert '/vendor/three.r128.min.js' in three_srcdoc and '/vendor/three.r128.OrbitControls.js' in three_srcdoc, 'three.js CDN URLs not rewritten to local vendor'
                assert 'src="https://' not in three_srcdoc and "src='https://" not in three_srcdoc, 'three.js still references external CDN'
                print('PASS three.js r128 + OrbitControls rewritten to local vendor')
                browser.until("document.querySelector('iframe.inline-iframe-embed[title=\"Three 探针\"]')?.getBoundingClientRect().height >= 290", 'unavailable external script must leave local dependencies and panel usable')
                print('PASS CDN unavailable: missing script reports error, local OrbitControls and inline panel remain available')
                for width, height in [(1024, 768), (390, 844)]:
                    browser.call('Emulation.setDeviceMetricsOverride', width=width, height=height, deviceScaleFactor=1, mobile=width<500)
                    browser.until("document.querySelector('#messageViewport').clientWidth > 150 && document.documentElement.scrollWidth <= innerWidth+1 && document.querySelector('#composerInput').getBoundingClientRect().width > 100", f'{width}px layout')
                print('PASS desktop/tablet/mobile browser geometry')
                # Script-host parent facade + sandboxed host capabilities on a synthetic card.
                fixture_script = """window.parent.worldbookScriptHeartbeat = 4242;
const d = window.parent.document;
const el = d.createElement('div'); el.id = 'pt-facade-probe'; el.textContent = 'FACADE_OK'; d.body.appendChild(el);
if (typeof VueRouter === 'undefined') console.error('VueRouter missing');
updateVariablesWith(async vars => { vars.stat_data = Object.assign({}, vars.stat_data || {}, {asyncVarsOk: true}); return vars; }).then(() => probeChat()).catch(e => console.error('async vars probe', e));
try { setLorebookEntries([{uid: 0, content: 'HOST_SCRIPT_UPDATE'}]).catch(e => console.error('lore probe', e)); } catch (e) { console.error('lore probe', e); }
createChatMessages([{role: 'assistant', message: 'HOST_SCRIPT_MSG'}]).catch(e => console.error('chat probe', e));
let removedFired = false;
const probeCb = () => { removedFired = true; };
eventOn('pt_probe_evt', probeCb);
if (typeof eventRemoveListener === 'function') eventRemoveListener('pt_probe_evt', probeCb);
eventEmit('pt_probe_evt');
const probeChat = (tries = 0) => {
  const stChat = Array.isArray(SillyTavern.chat) ? SillyTavern.chat : [];
  const ctxChat = Array.isArray(SillyTavern.getContext().chat) ? SillyTavern.getContext().chat : [];
  if ((!stChat.length || !ctxChat.length) && tries < 60) { setTimeout(() => probeChat(tries + 1), 100); return; }
  updateVariablesWith(vars => { vars.stat_data = Object.assign({}, vars.stat_data || {}, {
    stChatHasMes: typeof stChat[0]?.mes === 'string',
    stChatGreeting: stChat.some(m => String(m.mes || '').includes('Facade fixture opening')),
    ctxChatHasMes: typeof ctxChat[0]?.mes === 'string',
    removeListenerOk: typeof eventRemoveListener === 'function' && !removedFired,
    removeListenerApi: typeof TavernHelper.eventRemoveListener === 'function'
  }); return vars; });
};
"""
                fixture_card = {
                    'spec': 'chara_card_v3', 'spec_version': '3.0',
                    'data': {
                        'name': 'Facade Probe Card', 'description': 'fixture', 'first_mes': 'Facade fixture opening',
                        'character_book': {'name': 'Facade Probe Card', 'entries': [{'id': 0, 'comment': 'Probe Entry', 'keys': ['probe'], 'content': 'original entry', 'enabled': True}]},
                        'extensions': {'tavern_helper': [['scripts', [{
                            'type': 'script', 'enabled': True, 'name': 'Facade Probe', 'id': 'facade_probe',
                            'content': fixture_script, 'button': {'enabled': False, 'buttons': []}, 'data': {}
                        }]]]}
                    }
                }
                fixture_dir = root / 'data' / 'cards'
                fixture_dir.mkdir(exist_ok=True)
                (fixture_dir / 'facade-probe.json').write_text(json.dumps(fixture_card, ensure_ascii=False), encoding='utf-8')
                api('cards/scan', {'dir': str(fixture_dir)})
                fixture_cards = [c for c in api('cards')['cards'] if c.get('name') == 'Facade Probe Card']
                assert fixture_cards, 'fixture card not indexed'
                fsid = api('sessions', {'cardId': fixture_cards[0]['id'], 'title': 'Facade Session'})['session']['id']
                browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
                browser.call('Page.navigate', url=base)
                browser.until("document.querySelector('#messageList')?.textContent.includes('HOST_SCRIPT_MSG')", 'host script bridge ran (parent facade + createChatMessages)', 25)
                time.sleep(.5)
                fdt = api(f'sessions/detail?id={fsid}')
                assert any(t.get('content') == 'HOST_SCRIPT_MSG' for t in fdt['turns']), 'host script chat message missing'
                ov = json.loads(fdt['session'].get('loreOverridesJson') or '{}')
                assert any(v.get('content') == 'HOST_SCRIPT_UPDATE' for v in ov.values()), ov
                assert not any(x.get('role') == 'script-host' for x in json.loads(browser.js("JSON.stringify(window.__ptBridgeAudit||[])") or '[]')), 'sandboxed host script was blocked'
                wait(lambda: json.loads(api(f'sessions/detail?id={fsid}')['session']['varsJson']).get('stat_data', {}).get('asyncVarsOk'), 'async updateVariablesWith persisted')
                wait(lambda: json.loads(api(f'sessions/detail?id={fsid}')['session']['varsJson']).get('stat_data', {}).get('stChatHasMes'), 'SillyTavern.chat exposes ST mes field')
                sd = json.loads(api(f'sessions/detail?id={fsid}')['session']['varsJson']).get('stat_data', {})
                assert sd.get('stChatGreeting') and sd.get('ctxChatHasMes'), sd
                assert sd.get('removeListenerOk') and sd.get('removeListenerApi'), sd
                print('PASS script host parent facade, VueRouter global, async variables, lore override and message bridge in sandboxed policy')
                print('PASS SillyTavern.chat / getContext().chat expose ST mes+is_user shape and eventRemoveListener works')
                check_theme_through_host(browser, 'light')
                # Historical stateful swipe rejection: both turns/swipe and turns/swipes must show an
                # actionable Chinese branch hint without leaking HTTP codes or mutating the story.
                swipe_script = """let sent = false, triggered = false;
window.addEventListener('message', e => {
  if (e.data && e.data.type === 'swipe-probe-run') triggered = true;
  if (e.data && e.data.type === 'swipe-probe-stop') triggered = false;
});
const poll = () => {
  try {
    const chat = typeof SillyTavern !== 'undefined' && Array.isArray(SillyTavern.chat) ? SillyTavern.chat : [];
    if (triggered && !sent && chat.some(m => String(m.mes || '').includes('SWIPE_ACTIVE_B'))) {
      sent = true;
      const idx = chat.findIndex(m => String(m.mes || '').includes('SWIPE_ACTIVE_B'));
      setChatMessages([{message_id: idx, swipes: ['SWIPE_CURRENT_B', 'SWIPE_ACTIVE_B_REPLACED'], swipe_id: 0}]).catch(() => {});
    }
  } catch (e) {}
  setTimeout(poll, 100);
};
poll();
"""
                swipe_card = {
                    'spec': 'chara_card_v3', 'spec_version': '3.0',
                    'data': {
                        'name': 'Swipe Probe Card', 'description': 'fixture', 'first_mes': 'Swipe probe opening',
                        'extensions': {'tavern_helper': [['scripts', [{
                            'type': 'script', 'enabled': True, 'name': 'Swipe Probe', 'id': 'swipe_probe',
                            'content': swipe_script, 'button': {'enabled': False, 'buttons': []}, 'data': {}
                        }]]]}
                    }
                }
                (fixture_dir / 'swipe-probe.json').write_text(json.dumps(swipe_card, ensure_ascii=False), encoding='utf-8')
                api('cards/scan', {'dir': str(fixture_dir)})
                swipe_cards = [c for c in api('cards')['cards'] if c.get('name') == 'Swipe Probe Card']
                assert swipe_cards, 'swipe probe card not indexed'
                sw = api('sessions', {'cardId': swipe_cards[0]['id'], 'title': 'Swipe Probe Session'})['session']['id']
                Upstream.mode = 'success'
                Upstream.release.set()
                Upstream.response = 'SWIPE_CURRENT_B'
                stream_chat(sw, 'swipe first')
                Upstream.response = 'SWIPE_ACTIVE_B'
                stream_chat(sw, regenerate=True)
                Upstream.response = 'SWIPE_LATER_C'
                stream_chat(sw, 'swipe later')
                sw_detail = api(f'sessions/detail?id={sw}')
                sw_contents = [t['content'] for t in sw_detail['turns']]
                assert 'SWIPE_ACTIVE_B' in sw_contents and 'SWIPE_LATER_C' in sw_contents, sw_contents
                sw_target = next(t for t in sw_detail['turns'] if t['content'] == 'SWIPE_ACTIVE_B')
                sw_swipes_before = [c['content'] for c in json.loads(sw_target['stateJson'])['swipes']]
                browser.call('Page.navigate', url=base)
                browser.until("document.querySelector('#messageList')?.textContent.includes('SWIPE_ACTIVE_B') && document.querySelector('#messageList').textContent.includes('SWIPE_LATER_C') && document.querySelector('#cacheStatusBadge').textContent === '已就绪'", 'swipe probe session loaded')
                browser.js("document.querySelector('#cacheStatusBadge').textContent=''")
                clicked = browser.js("(()=>{const row=[...document.querySelectorAll('#messageList .msg-row')].find(r=>r.textContent.includes('SWIPE_ACTIVE_B'));if(!row)return 'NO_ROW';const btn=[...row.querySelectorAll('button')].find(b=>b.textContent==='‹');if(!btn)return 'NO_BTN';btn.click();return 'CLICKED'})()")
                assert clicked == 'CLICKED', clicked
                browser.until("document.querySelector('#cacheStatusBadge').textContent.includes('先从该楼分支')", 'historical swipe branch hint')
                hint = browser.js("document.querySelector('#cacheStatusBadge').textContent")
                assert 'HTTP 409' not in hint and 'turns/swipe' not in hint, hint
                assert browser.js("document.querySelector('#messageList').textContent.includes('SWIPE_ACTIVE_B') && !document.querySelector('#messageList').textContent.includes('SWIPE_CURRENT_B') && document.querySelector('#messageList').textContent.includes('SWIPE_LATER_C')"), 'historical swipe rejection changed story'
                assert [t['content'] for t in api(f'sessions/detail?id={sw}')['turns']] == sw_contents, 'historical swipe rejection persisted changes'
                print('PASS historical swipe click rejected with branch hint and preserves story')
                browser.js("document.querySelector('#cacheStatusBadge').textContent='';true")
                browser.until("(()=>{const b=document.querySelector('#cacheStatusBadge').textContent;if(b.includes('先从该楼分支'))return true;document.querySelector('#scriptHostFrame')?.contentWindow?.postMessage({type:'swipe-probe-run'},'*');return false})()", 'turns/swipes rejection branch hint', 15)
                hint = browser.js("document.querySelector('#cacheStatusBadge').textContent")
                assert 'HTTP 409' not in hint and 'turns/swipes' not in hint, hint
                browser.js("document.querySelector('#scriptHostFrame')?.contentWindow?.postMessage({type:'swipe-probe-stop'},'*')")
                assert browser.js("document.querySelector('#messageList').textContent.includes('SWIPE_ACTIVE_B') && !document.querySelector('#messageList').textContent.includes('SWIPE_ACTIVE_B_REPLACED')"), 'turns/swipes rejection changed story'
                sw_after = api(f'sessions/detail?id={sw}')
                assert [t['content'] for t in sw_after['turns']] == sw_contents, 'turns/swipes rejection persisted content changes'
                sw_target_after = next(t for t in sw_after['turns'] if t['content'] == 'SWIPE_ACTIVE_B')
                assert [c['content'] for c in json.loads(sw_target_after['stateJson'])['swipes']] == sw_swipes_before, 'turns/swipes rejection persisted swipe changes'
                print('PASS turns/swipes rejection rejected with branch hint and preserves story')
                check_theme_through_host(browser, 'dark')
                check_hidden_status(browser)
                assert api(f'sessions/detail?id={sw}')['turns'] == sw_after['turns'], 'theme swipe changed story'
                check_hud(browser, api, append)
                check_statusbar(browser, api, stream_chat, fixture_dir, base)
                check_reading(browser, api, append)
                check_imports(browser, api, root / 'pickers')
            finally:
                Upstream.release.set()
                if browser:
                    try: browser.call('Browser.close')
                    except Exception: pass
                    browser.ws.close()
                for process in reversed(processes):
                    if process.poll() is None:
                        process.terminate()
                        try: process.wait(5)
                        except subprocess.TimeoutExpired: process.kill(); process.wait()
    upstream.shutdown()


if __name__ == '__main__':
    main()
