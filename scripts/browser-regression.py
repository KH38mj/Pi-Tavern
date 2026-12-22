"""Pi-Tavern browser regression against a real built binary and isolated DB.

Windows: python -m pip install websocket-client
          python scripts/browser-regression.py --binary path/to/pi-tavern.exe
Uses installed Edge (or --browser). All model responses are local fixtures.
"""
import argparse
import http.server
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time
import urllib.request
import urllib.error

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


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', required=True, type=Path)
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
        with (root / 'server.log').open('wb') as log:
            try:
                processes.append(subprocess.Popen([str(args.binary.resolve()), '--web', f'127.0.0.1:{ui_port}', '--data-dir', str(root / 'data')], stdout=log, stderr=log))

                def api(path, data=None, headers=None):
                    body = json.dumps(data).encode() if data is not None else None
                    req = urllib.request.Request(base + '/api/' + path, body, headers={'Content-Type': 'application/json', **(headers or {})})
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
                    req = urllib.request.Request(base + '/api/chat/stream', payload, headers={'Content-Type': 'application/json'})
                    with urllib.request.urlopen(req, timeout=20) as res:
                        return res.read().decode('utf-8')
                append(b, 'assistant', 'SESSION_B_ONLY')
                three_block = '''```html
<html><head><title>Three 探针</title>
<script src="https://cdnjs.cloudflare.com/ajax/libs/three.js/r128/three.min.js"></script>
<script src="https://unpkg.com/three@0.128.0/examples/js/controls/OrbitControls.js"></script>
</head><body><div id="three-probe">pending</div><script>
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
                browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
                browser.call('Page.navigate', url=base)
                browser.until("document.querySelector('#messageList')?.textContent.includes('Original reply marker')", 'initial session A')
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
                browser.js("[...document.activeElement.parentElement.querySelectorAll('button')].find(b=>b.textContent==='取消').click();document.querySelector('#messageViewport').scrollTop=document.querySelector('#messageViewport').scrollHeight")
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
                # Delay A's completion refresh after a persisted SSE done event; then select B.
                browser.js(f'''(()=>{{const real=window.fetch;window.fetch=async (url,opts)=>{{const res=await real(url,opts);if(window.holdA&&String(url).includes('sessions/detail?id={a}')){{window.holdA=false;window.refreshHeld=true;await new Promise(resolve=>window.releaseRefresh=resolve)}}return res}};window.holdA=true}})()''')
                Upstream.response = 'OLD_SESSION_RACE_MARKER'
                browser.js("document.querySelector('#composerInput').value='Race message';document.querySelector('#btnSend').click()")
                browser.until('window.refreshHeld === true', 'completion refresh delayed')
                browser.js("[...document.querySelectorAll('.thread-title')].find(b=>b.textContent==='Regression B').click()")
                browser.until("document.querySelector('#messageList').textContent.includes('SESSION_B_ONLY')", 'select B during A refresh')
                browser.js('window.releaseRefresh()')
                time.sleep(.4)
                assert browser.js("document.querySelector('#messageList').textContent.includes('SESSION_B_ONLY') && !document.querySelector('#messageList').textContent.includes('OLD_SESSION_RACE_MARKER')")
                print('PASS completion cannot overwrite another session')
                three_srcdoc = browser.until("(()=>{const f=document.querySelector('iframe.inline-iframe-embed[title=\"Three 探针\"]');return f?f.srcdoc:null})()", 'three probe frame mounted')
                assert '/vendor/three.r128.min.js' in three_srcdoc and '/vendor/three.r128.OrbitControls.js' in three_srcdoc, 'three.js CDN URLs not rewritten to local vendor'
                assert 'src="https://' not in three_srcdoc and "src='https://" not in three_srcdoc, 'three.js still references external CDN'
                print('PASS three.js r128 + OrbitControls rewritten to local vendor')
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
                fixture_dir = root / 'fixture-cards'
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
                check_reading(browser, api, append)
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
