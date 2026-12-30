"""Browser regression for endpoint credential scoping and live model probing.

Runs a real built Pi-Tavern binary with isolated --data-dir and local synthetic
upstreams only (no real network/model/key). Covers:
  * direct mode: A -> fetch/save/send, B address change clears stale form key,
    blank-key fetch to B never receives A key, refill B key, save, restart, send.
  * managed Pi mode when --runtime points at an assembled runtime directory.

Usage:
  python scripts/browser-settings-models-regression.py --binary build/pi-tavern.exe \
      --runtime dist/runtime/windows-x64/pi-1.3.0-node-22.21.0
"""
import argparse
import base64
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

import websocket


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def wait(fn, description, timeout=20):
    end = time.monotonic() + timeout
    last = None
    while time.monotonic() < end:
        try:
            if (last := fn()):
                return last
        except (OSError, urllib.error.URLError, KeyError, json.JSONDecodeError):
            pass
        time.sleep(.1)
    raise AssertionError(f'{description}: {last!r}')


class Upstream(http.server.BaseHTTPRequestHandler):
    lock = threading.Lock()
    records = {'a_models': [], 'b_models': [], 'a_chat': [], 'b_chat': [], 'a_chat_models': [], 'b_chat_models': []}

    def log_message(self, *_):
        pass

    def _json(self, code, payload):
        raw = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _record_request(self, method, endpoint):
        parsed = urllib.parse.urlsplit(self.path)
        q = urllib.parse.parse_qs(parsed.query)
        rec = {
            'method': method,
            'endpoint': endpoint,
            'path': parsed.path,
            'authorization': self.headers.get('Authorization', ''),
            'x_api_key': self.headers.get('x-api-key', ''),
            'query_key': (q.get('key') or [''])[0],
        }
        with self.lock:
            Upstream.records.setdefault('all_requests', []).append(rec)
        return parsed.path

    def do_POST(self):
        size = int(self.headers.get('Content-Length', '0'))
        payload = self.rfile.read(size)
        endpoint = 'p4a' if self.path.startswith('/p4a/') else ('p4b' if self.path.startswith('/p4b/') else ('a' if self.path.startswith('/a/') else ('b' if self.path.startswith('/b/') else '')))
        clean_path = self._record_request('POST', endpoint)
        auth = self.headers.get('Authorization', '')
        with self.lock:
            Upstream.records.setdefault(endpoint + '_chat', []).append(auth)
        if clean_path.endswith('/chat/completions'):
            reply = 'A_REPLY_OK' if endpoint in ('a', 'p4a') else 'B_REPLY_OK'
            try:
                request_json = json.loads(payload or b'{}')
            except json.JSONDecodeError:
                request_json = {}
            with self.lock:
                Upstream.records.setdefault(endpoint + '_chat_models', []).append(request_json.get('model'))
                Upstream.records.setdefault('efforts', []).append(request_json.get('reasoning_effort', 'omitted'))
            if request_json.get('stream'):
                self.send_response(200)
                self.send_header('Content-Type', 'text/event-stream')
                self.end_headers()
                chunks = [
                    {'id': 'chatcmpl-fixture', 'object': 'chat.completion.chunk', 'model': 'fixture',
                     'choices': [{'index': 0, 'delta': {'role': 'assistant', 'content': reply}, 'finish_reason': None}]},
                    {'id': 'chatcmpl-fixture', 'object': 'chat.completion.chunk', 'model': 'fixture',
                     'choices': [{'index': 0, 'delta': {}, 'finish_reason': 'stop'}],
                     'usage': {'prompt_tokens': 3, 'completion_tokens': 1, 'total_tokens': 4}},
                ]
                for ch in chunks:
                    self.wfile.write(('data: ' + json.dumps(ch) + '\n\n').encode())
                    self.wfile.flush()
                self.wfile.write(b'data: [DONE]\n\n')
                self.wfile.flush()
                return
            self._json(200, {
                'id': 'chatcmpl-fixture', 'object': 'chat.completion', 'model': 'fixture',
                'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': reply}, 'finish_reason': 'stop'}],
                'usage': {'prompt_tokens': 3, 'completion_tokens': 1, 'total_tokens': 4},
            })
            return
        self._json(200, {'choices': [{'message': {'role': 'assistant', 'content': 'fixture'}, 'finish_reason': 'stop'}]})

    def do_GET(self):
        endpoint = 'p4a' if self.path.startswith('/p4a/') else ('p4b' if self.path.startswith('/p4b/') else ('a' if self.path.startswith('/a/') else ('b' if self.path.startswith('/b/') else '')))
        clean_path = self._record_request('GET', endpoint)
        auth = self.headers.get('Authorization', '')
        if clean_path.endswith('/models'):
            with self.lock:
                Upstream.records.setdefault(endpoint + '_models', []).append(auth)
            if endpoint in ('p4a', 'p4b'):
                models = ['shared/model-x', 'team-qa/model-a'] if endpoint == 'p4a' else ['shared/model-x', 'model-b']
            else:
                models = ['team-qa/model-a', 'z-other/ns/model-b'] if endpoint == 'a' else ['model-b']
            self._json(200, {'object': 'list', 'data': [{'id': m, 'object': 'model'} for m in models], 'models': [{'name': 'models/' + m} for m in models]})
            return
        self._json(404, {'error': 'not found'})


class Browser:
    def __init__(self, ws_url):
        self.ws = websocket.create_connection(ws_url, timeout=30, suppress_origin=True)
        self.seq = 0

    def call(self, method, **params):
        self.seq += 1
        self.ws.send(json.dumps({'id': self.seq, 'method': method, 'params': params}))
        while True:
            msg = json.loads(self.ws.recv())
            if msg.get('id') == self.seq:
                if 'error' in msg:
                    raise AssertionError(msg['error'])
                return msg['result']

    def js(self, code):
        res = self.call('Runtime.evaluate', expression=code, returnByValue=True, awaitPromise=True)
        if res.get('exceptionDetails'):
            raise AssertionError(res['exceptionDetails'])
        return res['result'].get('value')

    def until(self, code, desc, timeout=25):
        return wait(lambda: self.js(f'!!({code})'), desc, timeout)


class App:
    def __init__(self, binary, root, env=None):
        self.binary = Path(binary).resolve()
        self.root = Path(root)
        self.env = dict(env or {})
        self.root.mkdir(parents=True, exist_ok=True)
        self.ui_port = free_port()
        self.base = f'http://127.0.0.1:{self.ui_port}'
        self.log = open(self.root / f'server-{self.ui_port}.log', 'wb')
        full_env = os.environ.copy()
        full_env.update(self.env)
        self.proc = subprocess.Popen(
            [str(self.binary), '--web', f'127.0.0.1:{self.ui_port}', '--data-dir', str(self.root / 'data'), '--allow-loopback-upstream'],
            stdout=self.log, stderr=self.log, env=full_env)
        wait(self.health, 'server health', 60)

    def health(self):
        with urllib.request.urlopen(self.base + '/api/health', timeout=2) as r:
            return r.status == 200

    def api(self, path, data=None):
        body = json.dumps(data).encode() if data is not None else None
        req = urllib.request.Request(self.base + '/api/' + path, body, {'Content-Type': 'application/json'})
        with urllib.request.urlopen(req, timeout=15) as r:
            return json.load(r)

    def close(self):
        try:
            if os.name == 'nt':
                subprocess.run(['taskkill', '/PID', str(self.proc.pid), '/T', '/F'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            else:
                self.proc.terminate()
            self.proc.wait(timeout=10)
        except Exception:
            pass
        try:
            self.log.close()
        except Exception:
            pass


def set_value(browser, selector, value, event='input'):
    browser.js(f"(()=>{{const el=document.querySelector({json.dumps(selector)});if(!el)throw new Error('missing '+{json.dumps(selector)});el.value={json.dumps(value)};el.dispatchEvent(new Event({json.dumps(event)},{{bubbles:true}}));el.dispatchEvent(new Event('change',{{bubbles:true}}));}})()")


def options(browser, selector):
    return browser.js(f"[...document.querySelector({json.dumps(selector)}).options].map(o=>o.value)")


def press_escape(browser):
    browser.call('Input.dispatchKeyEvent', type='keyDown', key='Escape', code='Escape', windowsVirtualKeyCode=27)
    browser.call('Input.dispatchKeyEvent', type='keyUp', key='Escape', code='Escape', windowsVirtualKeyCode=27)


def open_settings(browser):
    browser.js("document.querySelector('#btnOpenSettings').click()")
    browser.until(
        "!document.querySelector('#settingsModal').hidden"
        " && document.querySelector('#settingsModal').open === true"
        " && document.querySelector('#cfgBaseUrl')"
        " && !document.querySelector('#btnSaveSettings').disabled",
        'settings open and ready',
    )


def save_settings(browser):
    browser.js("document.querySelector('#btnSaveSettings').click()")
    browser.until("document.querySelector('#settingsModal').hidden", 'settings saved/closed', 30)
    browser.until("document.querySelector('#btnSend')?.disabled === false && !document.querySelector('#composerInput').disabled", 'composer ready after settings save', 30)


def send_message(browser, text, expected):
    browser.until("document.querySelector('#btnSend')?.disabled === false && !document.querySelector('#composerInput').disabled", 'session restored and composer ready')
    set_value(browser, '#composerInput', text)
    browser.js("document.querySelector('#btnSend').click()")
    browser.until(f"document.querySelector('#messageList').textContent.includes({json.dumps(expected)})", f'reply {expected}', 45)


DELIVERY_GATE_SCRIPT = r"""
(() => {
  const nativeFetch = window.fetch.bind(window);
  const gate = {
    target: __TARGET__,
    entries: [],
    hold(fragment) { this.target = fragment; },
    release() {
      this.target = null;
      const released = this.entries.splice(0);
      released.forEach(entry => entry.resolve());
      return released.map(entry => entry.url);
    },
    pending(fragment) {
      return this.entries.filter(entry => entry.url.includes(fragment)).length;
    }
  };
  window.__deliveryGate = gate;
  window.fetch = async (...args) => {
    const input = args[0];
    const url = typeof input === 'string' ? input : (input && input.url) || '';
    const response = await nativeFetch(...args);
    if (gate.target && url.includes(gate.target)) {
      await new Promise(resolve => gate.entries.push({url, resolve}));
    }
    return response;
  };
})();
"""


def install_delivery_gate(browser, initial_target=None):
    source = DELIVERY_GATE_SCRIPT.replace('__TARGET__', json.dumps(initial_target))
    result = browser.call('Page.addScriptToEvaluateOnNewDocument', source=source)
    return result.get('identifier')


def remove_delivery_gate(browser, identifier):
    if identifier:
        browser.call('Page.removeScriptToEvaluateOnNewDocument', identifier=identifier)


def default_browser_path():
    if os.name == 'nt':
        return Path(os.environ.get('ProgramFiles(x86)', 'C:/Program Files (x86)')) / 'Microsoft/Edge/Application/msedge.exe'
    for candidate in ('google-chrome', 'chromium', 'chromium-browser', 'microsoft-edge'):
        found = shutil.which(candidate)
        if found:
            return Path(found)
    return Path('/usr/bin/google-chrome')


def launch_browser(browser_path, profile):
    cdp = free_port()
    cmd = [str(browser_path), '--headless=new', '--disable-gpu', '--no-first-run',
           '--no-default-browser-check', f'--remote-debugging-port={cdp}',
           f'--user-data-dir={profile}', 'about:blank']
    if os.name != 'nt':
        cmd.insert(1, '--no-sandbox')
    proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    def target():
        with urllib.request.urlopen(f'http://127.0.0.1:{cdp}/json', timeout=2) as r:
            return next((x['webSocketDebuggerUrl'] for x in json.load(r) if x['type'] == 'page'), None)
    browser = Browser(wait(target, 'Browser CDP'))
    browser.call('Page.enable')
    return proc, browser


def capture_screenshot(browser, screenshot_dir, filename):
    if not screenshot_dir:
        return
    screenshot_dir.mkdir(parents=True, exist_ok=True)
    res = browser.call('Page.captureScreenshot', format='png')
    data = base64.b64decode(res['data'])
    (screenshot_dir / filename).write_bytes(data)


def check_thinking(app, browser):
    # Exercise a namespaced alias on the same running process, including the
    # explicit switch back to provider defaults despite a saved preference.
    open_settings(browser)
    set_value(browser, '#cfgThinkingLevel', 'xhigh')
    save_settings(browser)
    browser.until("chatThinking.value==='xhigh'", 'saved level in composer')
    for level, expected in [('xhigh', 'xhigh'), ('low', 'low'), ('high', 'high'), ('off', 'none'),
                            ('minimal', 'minimal'), ('medium', 'medium'), ('max', 'max'), ('', 'omitted')]:
        if level != 'xhigh':
            set_value(browser, '#chatThinking', level)
        count = len(Upstream.records['efforts'])
        send_message(browser, 'effort ' + expected, 'A_REPLY_OK')
        wait(lambda: len(Upstream.records['efforts']) > count, 'new request sent')
        browser.until("btnSend.textContent.includes('发送') && !btnSend.disabled", 'thinking turn complete', 30)
        assert Upstream.records['efforts'][count:] == [expected], Upstream.records['efforts']
    assert app.api('settings')['settings']['thinkingLevel'] == 'xhigh'
    browser.js("window.__beforeReload = true")
    browser.call('Page.reload')
    browser.until("!window.__beforeReload && document.querySelector('#chatThinking')?.value==='xhigh' && !document.querySelector('#composerInput')?.disabled", 'restored saved level after reload')
    print('PASS thinking controls, upstream effort, reset and reload')


def run_direct(app, browser, upstream_url):
    app.api('sessions', {'cardId': '__scratch__', 'title': 'Credential Scope', 'ephemeral': False})
    has_pi = app.api('settings').get('effectiveRuntimeMode') == 'pi_rpc'
    gate_id = install_delivery_gate(browser, '/api/pi/models') if has_pi else None
    browser.call('Page.navigate', url=app.base)
    browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && document.querySelector('#settingsModal')?.hidden === true && !document.querySelector('#composerInput').disabled", 'direct UI ready')
    if has_pi:
        browser.until("window.__deliveryGate && __deliveryGate.pending('/api/pi/models') >= 1", 'startup Pi models request held at delivery')
    open_settings(browser)
    if has_pi:
        browser.until("__deliveryGate.pending('/api/pi/models') >= 2", 'open-settings Pi models request held at delivery')
    browser.js("document.querySelector('#btnModeDirect').click()")
    set_value(browser, '#cfgProviderType', 'openai', 'change')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/a/v1')
    set_value(browser, '#cfgApiKey', 'SYNTH-A')
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 2 个模型')", 'A fetched')
    assert options(browser, '#cfgDefaultModel') == ['team-qa/model-a', 'z-other/ns/model-b'], options(browser, '#cfgDefaultModel')
    assert Upstream.records['a_models'][-1] == 'Bearer SYNTH-A', Upstream.records
    if has_pi:
        released = browser.js("__deliveryGate.release()")
        assert len(released) >= 2 and all('/api/pi/models' in url for url in released), released
        time.sleep(.2)
        assert browser.js("document.querySelector('#cfgBaseUrl').value") == upstream_url + '/a/v1', 'late Pi sync reset draft endpoint'
        assert browser.js("document.querySelector('#cfgApiKey').value") == 'SYNTH-A', 'late Pi sync reset draft key'
        assert options(browser, '#cfgDefaultModel') == ['team-qa/model-a', 'z-other/ns/model-b'], f'late Pi sync overwrote draft models: {options(browser, "#cfgDefaultModel")}'
        assert browser.js("document.querySelector('#modelSelect').value") == 'gemini-4-carbon', 'late Pi sync polluted active chat model'
    save_settings(browser)
    send_message(browser, 'direct A', 'A_REPLY_OK')
    assert Upstream.records['a_chat'][-1] == 'Bearer SYNTH-A'
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    check_thinking(app, browser)
    open_settings(browser)
    time.sleep(.3)
    assert browser.js("document.querySelector('#cfgApiKey').value") == ''
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    assert browser.js("document.querySelector('#cfgApiKey').value") == '', 'address change left residual key'
    assert '重新输入密钥' in browser.js("document.querySelector('#cfgKeyHint').textContent")
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'B fetched')
    assert options(browser, '#cfgDefaultModel') == ['model-b'], options(browser, '#cfgDefaultModel')
    assert Upstream.records['b_models'][-1] == '', f"B blank pull got {Upstream.records['b_models'][-1]!r}"
    set_value(browser, '#cfgApiKey', 'SYNTH-B')
    save_settings(browser)
    app.close()
    restarted = App(app.binary, app.root, app.env)
    try:
        browser.call('Page.navigate', url=restarted.base)
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && document.querySelector('#settingsModal')?.hidden === true && !document.querySelector('#composerInput').disabled", 'restarted UI ready')
        send_message(browser, 'direct B after restart', 'B_REPLY_OK')
        assert Upstream.records['b_chat'][-1] == 'Bearer SYNTH-B'
        assert Upstream.records['b_chat_models'][-1] == 'model-b', Upstream.records['b_chat_models']
        saved = restarted.api('settings')['settings']
        assert saved['baseUrl'].endswith('/b/v1') and saved['models'] == ['model-b'] and saved['defaultModel'] == 'model-b', saved
    finally:
        restarted.close()
        remove_delivery_gate(browser, gate_id)


def run_slow_start(app, browser):
    gate_id = install_delivery_gate(browser, '/api/settings?startup=1')
    try:
        browser.call('Page.navigate', url=app.base)
        browser.until("window.__deliveryGate && __deliveryGate.pending('/api/settings')", 'startup settings held')
        assert browser.js("!!document.querySelector('#startupStatus')?.getClientRects().length"), 'no startup feedback'
        assert browser.js("document.querySelector('#emptyWorkspace').hidden && document.querySelector('#composerInput').disabled"), 'premature empty state or editable composer'
        browser.js('__deliveryGate.release()')
        browser.until("document.querySelector('#startupStatus').hidden && !document.querySelector('#emptyWorkspace').hidden", 'startup recovered')
    finally:
        remove_delivery_gate(browser, gate_id)


def run_late_load_settings(app, browser, upstream_url):
    app.api('sessions', {'cardId': '__scratch__', 'title': 'Late Load Draft', 'ephemeral': False})
    gate_id = install_delivery_gate(browser, None)
    try:
        browser.call('Page.navigate', url=app.base)
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput')", 'late-load UI ready')
        browser.js("__deliveryGate.hold('/api/settings')")
        browser.js("document.querySelector('#btnOpenSettings').click()")
        browser.until("!document.querySelector('#settingsModal').hidden && document.querySelector('#cfgBaseUrl')", 'late-load settings open')
        browser.until("__deliveryGate.pending('/api/settings') >= 1", 'settings response held at delivery')
        browser.js("document.querySelector('#btnModeDirect').click()")
        set_value(browser, '#cfgBaseUrl', upstream_url + '/late/v1')
        set_value(browser, '#cfgApiKey', 'SYNTH-LATE')
        set_value(browser, '#cfgUserName', 'LateUser')
        released = browser.js("__deliveryGate.release()")
        assert released and any('/api/settings' in url for url in released), released
        time.sleep(.25)
        assert browser.js("document.querySelector('#cfgBaseUrl').value") == upstream_url + '/late/v1', 'late loadSettings reset draft endpoint'
        assert browser.js("document.querySelector('#cfgApiKey').value") == 'SYNTH-LATE', 'late loadSettings reset draft key'
        assert browser.js("document.querySelector('#cfgUserName').value") == 'LateUser', 'late loadSettings reset draft user name'
        assert browser.js("document.querySelector('#btnModeDirect').classList.contains('is-active')"), 'late loadSettings reset draft mode'
        press_escape(browser)
        browser.until("document.querySelector('#settingsModal').hidden", 'late-load settings closed')
    finally:
        remove_delivery_gate(browser, gate_id)


def run_pi(app, browser, upstream_url):
    sess = app.api('sessions', {'cardId': '__scratch__', 'title': 'Managed Pi Scope', 'ephemeral': False})['session']
    session_id = sess['id']
    browser.call('Page.navigate', url=app.base)
    browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && !document.querySelector('#composerInput').disabled", 'pi UI ready')
    open_settings(browser)
    browser.js("document.querySelector('#btnModePiRpc').click()")
    set_value(browser, '#cfgRuntimeSource', 'bundled', 'change')
    set_value(browser, '#cfgProviderType', 'openai', 'change')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/a/v1')
    set_value(browser, '#cfgApiKey', 'SYNTH-A')
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 2 个模型')", 'pi A fetched')
    assert options(browser, '#cfgDefaultModel') == ['team-qa/model-a', 'z-other/ns/model-b'], options(browser, '#cfgDefaultModel')
    save_settings(browser)
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a'
    send_message(browser, 'pi A', 'A_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'pi A turn finished', 30)
    assert Upstream.records['a_chat'][-1] == 'Bearer SYNTH-A'
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    db_a = app.api(f'sessions/detail?id={session_id}')
    assert any(t.get('role') == 'assistant' and 'A_REPLY_OK' in (t.get('content') or '') for t in db_a.get('turns', [])), db_a
    managed_a = (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    assert 'SYNTH-A' in managed_a and 'team-qa/model-a' in managed_a and 'z-other/ns/model-b' in managed_a, managed_a
    assert 'tavern/team-qa' not in managed_a and 'tavern/z-other/ns' not in managed_a, managed_a
    # Re-save from the settings UI must preserve opaque namespace IDs and full IDs.
    open_settings(browser)
    browser.until("document.querySelector('#cfgBaseUrl').value.endsWith('/a/v1')", 'pi A settings loaded for resave')
    save_settings(browser)
    send_message(browser, 'pi A resave', 'A_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'pi A resave turn finished', 30)
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    managed_resave = (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    assert 'tavern/team-qa' not in managed_resave and 'tavern/z-other/ns' not in managed_resave, managed_resave
    check_thinking(app, browser)
    # Fetching B models is an unsaved draft: Escape/overlay close must not alter chat model/mode.
    open_settings(browser)
    browser.until("document.querySelector('#cfgBaseUrl').value.endsWith('/a/v1')", 'pi A settings loaded before draft B')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    assert browser.js("document.querySelector('#cfgApiKey').value") == ''
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'pi B draft fetched')
    assert options(browser, '#cfgDefaultModel') == ['model-b'], options(browser, '#cfgDefaultModel')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'draft fetch polluted chat model'
    press_escape(browser)
    browser.until("document.querySelector('#settingsModal').hidden", 'escape closes settings')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'escape close polluted chat model'
    assert browser.js("document.querySelector('#btnModePiRpc').classList.contains('is-active')"), 'escape close polluted draft mode'
    send_message(browser, 'pi A after draft close', 'A_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'pi A after draft close finished', 30)
    assert Upstream.records['a_chat'][-1] == 'Bearer SYNTH-A'
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    assert 'SYNTH-B' not in (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    # Overlay close also discards the draft model list.
    open_settings(browser)
    browser.until("document.querySelector('#cfgBaseUrl').value.endsWith('/a/v1')", 'pi A settings loaded before overlay draft')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'pi B overlay draft fetched')
    browser.js("document.querySelector('#settingsModal').click()")
    browser.until("document.querySelector('#settingsModal').hidden", 'overlay closes settings')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'overlay close polluted chat model'
    # Now actually configure B (blank key fetch must not receive A credentials).
    open_settings(browser)
    browser.until("document.querySelector('#cfgBaseUrl').value.endsWith('/a/v1')", 'pi A settings loaded before switch B')
    assert browser.js("document.querySelector('#cfgBaseUrl').value").endswith('/a/v1')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    assert browser.js("document.querySelector('#cfgApiKey').value") == ''
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'pi B fetched')
    assert options(browser, '#cfgDefaultModel') == ['model-b'], options(browser, '#cfgDefaultModel')
    assert Upstream.records['b_models'][-1] == '', f"Pi B blank pull got {Upstream.records['b_models'][-1]!r}"
    set_value(browser, '#cfgApiKey', 'SYNTH-B')
    save_settings(browser)
    managed = (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    assert 'SYNTH-B' in managed and 'SYNTH-A' not in managed and '/b/v1' in managed and 'model-b' in managed, managed
    send_message(browser, 'pi B', 'B_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'pi B turn finished', 30)
    assert Upstream.records['b_chat'][-1] == 'Bearer SYNTH-B'
    assert Upstream.records['b_chat_models'][-1] == 'model-b', Upstream.records['b_chat_models']
    db_b = app.api(f'sessions/detail?id={session_id}')
    assert any(t.get('role') == 'assistant' and 'B_REPLY_OK' in (t.get('content') or '') for t in db_b.get('turns', [])), db_b
    app.close()
    restarted = App(app.binary, app.root, app.env)
    try:
        browser.call('Page.navigate', url=restarted.base)
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && !document.querySelector('#composerInput').disabled", 'restarted Pi UI ready')
        send_message(browser, 'pi B after restart', 'B_REPLY_OK')
        browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'pi B restart turn finished', 30)
        assert Upstream.records['b_chat'][-1] == 'Bearer SYNTH-B'
        assert Upstream.records['b_chat_models'][-1] == 'model-b', Upstream.records['b_chat_models']
        db_b_restart = restarted.api(f'sessions/detail?id={session_id}')
        assert sum(1 for t in db_b_restart.get('turns', []) if t.get('role') == 'assistant' and 'B_REPLY_OK' in (t.get('content') or '')) >= 2, db_b_restart
    finally:
        restarted.close()


def run_p4_multi_route(app, browser, upstream_url, screenshot_dir=None):
    sess = app.api('sessions', {'cardId': '__scratch__', 'title': 'P4 Multi-Route', 'ephemeral': False})['session']
    session_id = sess['id']
    browser.call('Page.navigate', url=app.base)
    browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && document.querySelector('#settingsModal')?.hidden === true && !document.querySelector('#composerInput').disabled", 'p4 UI ready')

    # Open settings and switch to direct mode, then persist & verify effectiveRuntimeMode == 'direct'.
    open_settings(browser)
    browser.js("document.querySelector('#btnModeDirect').click()")
    save_settings(browser)
    assert app.api('settings').get('effectiveRuntimeMode') == 'direct', app.api('settings')
    open_settings(browser)

    # 0. Verify draft credential scope isolation (Item 1):
    # 0a. Custom route URL change A -> B clears draft key; probe to B sends 0 requests with A's key.
    browser.js("document.querySelector('#btnAddCustomRoute').click()")
    browser.until("!document.querySelector('#routeEditorPanel').hidden", 'route editor open for draft scope check')
    set_value(browser, '#routeEdDisplayName', 'Draft Scope Guard')
    set_value(browser, '#routeEdApi', 'openai-completions', 'change')
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4a/v1')
    set_value(browser, '#routeEdApiKey', 'SYNTH-DRAFT-LEAK-A')
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4b/v1')
    assert browser.js("document.querySelector('#routeEdApiKey').value") == '', 'changing draft baseUrl left stale apiKey'
    assert browser.js("!document.querySelector('#routeEdApiKeyHint').hidden"), 'expected draft key cleared hint on URL change'
    req_idx_before_b = len(Upstream.records.get('all_requests', []))
    browser.js("document.querySelector('#btnRouteDraftProbe').click()")
    browser.until("!document.querySelector('#routeEdError').hidden", 'draft probe B rejected without re-entered key')
    b_reqs = [r for r in Upstream.records.get('all_requests', [])[req_idx_before_b:] if r['endpoint'] == 'p4b']
    assert len(b_reqs) == 0, f'expected 0 requests to B without re-entered key, got: {b_reqs}'
    assert all('SYNTH-DRAFT-LEAK-A' not in (r['authorization'] + r['x_api_key'] + r['query_key']) for r in Upstream.records.get('all_requests', [])[req_idx_before_b:]), f'LEAKED A key: {Upstream.records.get("all_requests", [])[req_idx_before_b:]}'

    # 0b. Custom route protocol (api) change clears draft key; probe sends 0 requests with old key.
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4a/v1')
    set_value(browser, '#routeEdApiKey', 'SYNTH-DRAFT-LEAK-PROTO')
    set_value(browser, '#routeEdApi', 'google-generative-ai', 'change')
    assert browser.js("document.querySelector('#routeEdApiKey').value") == '', 'changing draft api protocol left stale apiKey'
    req_idx_before_proto = len(Upstream.records.get('all_requests', []))
    browser.js("document.querySelector('#btnRouteDraftProbe').click()")
    browser.until("!document.querySelector('#routeEdError').hidden || document.querySelector('#routesActionStatus').textContent.includes('草稿探活')", 'draft probe after protocol change completed')
    proto_reqs = Upstream.records.get('all_requests', [])[req_idx_before_proto:]
    assert all('SYNTH-DRAFT-LEAK-PROTO' not in (r['authorization'] + r['x_api_key'] + r['query_key']) for r in proto_reqs), f'LEAKED key across protocol change: {proto_reqs}'
    browser.js("document.querySelector('#btnCloseRouteEditor').click()")
    browser.until("document.querySelector('#routeEditorPanel').hidden", 'closed custom draft scope editor')

    # 0c. Native route provider / URL / protocol change clears draft key.
    browser.js("document.querySelector('#btnAddNativeRoute').click()")
    browser.until("!document.querySelector('#routeEditorPanel').hidden", 'native route editor open for scope check')
    set_value(browser, '#routeEdNativeProvider', 'deepseek')
    set_value(browser, '#routeEdApiKey', 'SYNTH-NATIVE-LEAK-A')
    set_value(browser, '#routeEdNativeProvider', 'openai')
    assert browser.js("document.querySelector('#routeEdApiKey').value") == '', 'changing nativeProvider left stale apiKey'
    set_value(browser, '#routeEdApiKey', 'SYNTH-NATIVE-LEAK-B')
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4b/v1')
    assert browser.js("document.querySelector('#routeEdApiKey').value") == '', 'changing native baseUrl left stale apiKey'
    set_value(browser, '#routeEdApiKey', 'SYNTH-NATIVE-LEAK-C')
    set_value(browser, '#routeEdApi', 'openai-completions', 'change')
    assert browser.js("document.querySelector('#routeEdApiKey').value") == '', 'changing native api left stale apiKey'
    browser.js("document.querySelector('#btnCloseRouteEditor').click()")
    browser.until("document.querySelector('#routeEditorPanel').hidden", 'closed native draft scope editor')

    # 1. Create Route A (custom openai-completions) with draft probe first.
    browser.js("document.querySelector('#btnAddCustomRoute').click()")
    browser.until("!document.querySelector('#routeEditorPanel').hidden", 'route editor open for A')
    set_value(browser, '#routeEdDisplayName', 'Route Alpha')
    set_value(browser, '#routeEdApi', 'openai-completions', 'change')
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4a/v1')
    set_value(browser, '#routeEdApiKey', 'SYNTH-P4-A')
    a_models_before = len(Upstream.records.get('p4a_models', []))
    browser.js("document.querySelector('#btnRouteDraftProbe').click()")
    browser.until("document.querySelector('#routesActionStatus').textContent.includes('草稿探活成功')", 'draft probe A succeeded')
    assert Upstream.records.get('p4a_models', [])[a_models_before:] == ['Bearer SYNTH-P4-A'], Upstream.records
    set_value(browser, '#routeEdDefaultModel', 'shared/model-x')
    browser.js("document.querySelector('#btnSubmitRouteEditor').click()")
    browser.until("document.querySelector('#routeEditorPanel').hidden && document.querySelector('#routesList').textContent.includes('Route Alpha')", 'Route Alpha created')

    # Activate Route A via its card button.
    browser.js("""(() => {
      const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Alpha'));
      const btn = card.querySelector('[data-route-action="select"]');
      if (!btn) throw new Error('missing activate button for Alpha');
      btn.click();
    })()""")
    browser.until("document.querySelector('#routesActionStatus').textContent.includes('已切换当前线路：Route Alpha')", 'Route Alpha activated')

    # Close settings and send a message on A with shared/model-x.
    browser.js("document.querySelector('#settingsCloseBtn').click()")
    browser.until("document.querySelector('#settingsModal').hidden", 'settings closed after A')
    a_chat_before = len(Upstream.records.get('p4a_chat', []))
    b_chat_before = len(Upstream.records.get('p4b_chat', []))
    send_message(browser, 'p4 route A message', 'A_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'turn A finished', 30)
    assert Upstream.records.get('p4a_chat', [])[a_chat_before:] == ['Bearer SYNTH-P4-A'], Upstream.records
    assert Upstream.records.get('p4a_chat_models', [])[-1] == 'shared/model-x', Upstream.records
    assert len(Upstream.records.get('p4b_chat', [])) == b_chat_before, 'Route B should not receive traffic during Route A turn'
    db_after_a = app.api(f'sessions/detail?id={session_id}')
    assert any('A_REPLY_OK' in (t.get('content') or '') for t in db_after_a.get('turns', [])), db_after_a

    # 2. Create Route B with the EXACT SAME model name `shared/model-x` on receiver B.
    open_settings(browser)
    browser.js("document.querySelector('#btnAddCustomRoute').click()")
    browser.until("!document.querySelector('#routeEditorPanel').hidden", 'route editor open for B')
    set_value(browser, '#routeEdDisplayName', 'Route Beta')
    set_value(browser, '#routeEdApi', 'openai-completions', 'change')
    set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4b/v1')
    set_value(browser, '#routeEdApiKey', 'SYNTH-P4-B')
    browser.js("document.querySelector('#btnAddCustomModelRow').click()")
    browser.js("""(() => {
      const rows = [...document.querySelectorAll('.route-model-row')];
      const r = rows[rows.length - 1];
      r.querySelector('.rm-id').value = 'shared/model-x';
      r.querySelector('.rm-name').value = 'Shared Model X (Beta)';
      r.querySelector('.rm-window').value = '65536';
      r.querySelector('.rm-maxout').value = '8192';
    })()""")
    set_value(browser, '#routeEdDefaultModel', 'shared/model-x')
    browser.js("document.querySelector('#btnSubmitRouteEditor').click()")
    browser.until("document.querySelector('#routeEditorPanel').hidden && document.querySelector('#routesList').textContent.includes('Route Beta')", 'Route Beta created')

    # Verify stored probe on Route Beta hits receiver B with stored Bearer SYNTH-P4-B.
    b_models_before = len(Upstream.records.get('p4b_models', []))
    browser.js("""(() => {
      const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Beta'));
      card.querySelector('[data-route-action="probe"]').click();
    })()""")
    browser.until("document.querySelector('#routesActionStatus').textContent.includes('探活成功')", 'stored probe B succeeded')
    assert Upstream.records.get('p4b_models', [])[b_models_before:] == ['Bearer SYNTH-P4-B'], Upstream.records

    # Verify failed draft preserves non-sensitive user inputs (displayName, baseUrl, api, models, compat).
    browser.js("document.querySelector('#btnAddCustomRoute').click()")
    browser.until("!document.querySelector('#routeEditorPanel').hidden", 'route editor open for failed draft')
    set_value(browser, '#routeEdDisplayName', 'Broken Draft Route')
    set_value(browser, '#routeEdApi', 'openai-responses', 'change')
    set_value(browser, '#routeEdBaseUrl', 'http://127.0.0.1:1/unreachable/v1')
    browser.js("document.querySelector('#btnAddCustomModelRow').click()")
    browser.js("""(() => {
      const rows = [...document.querySelectorAll('.route-model-row')];
      rows[rows.length - 1].querySelector('.rm-id').value = 'draft/kept-model';
      const devSel = document.querySelector('#routeEdCompatGrid select[data-compat-key="supportsDeveloperRole"]');
      if (devSel) devSel.value = 'false';
    })()""")
    browser.js("document.querySelector('#btnRouteDraftProbe').click()")
    browser.until("!document.querySelector('#routeEdError').hidden", 'failed draft error shown')
    assert browser.js("document.querySelector('#routeEdDisplayName').value") == 'Broken Draft Route', 'failed draft wiped name'
    assert browser.js("document.querySelector('#routeEdBaseUrl').value") == 'http://127.0.0.1:1/unreachable/v1', 'failed draft wiped url'
    assert browser.js("document.querySelector('#routeEdApi').value") == 'openai-responses', 'failed draft wiped api'
    assert browser.js("document.querySelector('.route-model-row .rm-id')?.value") == 'draft/kept-model', 'failed draft wiped models'
    assert browser.js("document.querySelector('#routeEdCompatGrid select[data-compat-key=\"supportsDeveloperRole\"]')?.value") == 'false', 'failed draft wiped compat'
    browser.js("document.querySelector('#btnCloseRouteEditor').click()")
    browser.until("document.querySelector('#routeEditorPanel').hidden", 'closed failed draft editor')

    # Verify credential rotate on Route Alpha.
    browser.js("""(() => {
      const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Alpha'));
      card.querySelector('[data-route-action="cred"]').click();
    })()""")
    browser.until("!document.querySelector('#routeCredentialPanel').hidden", 'cred panel open for Alpha')
    set_value(browser, '#routeCredApiKey', 'SYNTH-P4-A2')
    browser.js("document.querySelector('#btnSaveRouteCred').click()")
    browser.until("document.querySelector('#routeCredentialPanel').hidden && document.querySelector('#routesActionStatus').textContent.includes('凭证')", 'Alpha key rotated')
    a_models_before2 = len(Upstream.records.get('p4a_models', []))
    browser.js("""(() => {
      const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Alpha'));
      card.querySelector('[data-route-action="probe"]').click();
    })()""")
    browser.until("document.querySelector('#routesActionStatus').textContent.includes('探活成功')", 'stored probe Alpha after rotate')
    assert Upstream.records.get('p4a_models', [])[a_models_before2:] == ['Bearer SYNTH-P4-A2'], Upstream.records

    # Capture dark-mode settings workbench screenshot with both routes visible.
    capture_screenshot(browser, screenshot_dir, 'p4-settings-routes-dark.png')

    # Verify mobile narrow viewport (390x844) layout, DOM bounding boxes, and capture screenshots.
    browser.call('Emulation.setDeviceMetricsOverride', width=390, height=844, deviceScaleFactor=2, mobile=True)
    time.sleep(0.2)
    overflow_px = browser.js("document.documentElement.scrollWidth - window.innerWidth")
    assert overflow_px <= 2, f'mobile viewport horizontal overflow: {overflow_px}px'

    # Check Pi runtime sync bar layout at 390x844 (no 1-char vertical columns, compact long IDs).
    browser.js("""(() => {
      document.querySelector('#piRpcPanel').hidden = false;
      document.querySelector('#piRpcDetailText').textContent = '随包 Pi 1.3.0 · Node v22.21.0 · 扩展 0 · Skills 0 · 模板 0 · MCP 未配置 · 当前默认：pt-rt-rt_1234567890abcdef1234567890abcdef/shared/model-x · 共 12 个模型';
      document.querySelector('#piModelsConfigBadge').textContent = '托管 Pi 配置已同步';
    })()""")
    time.sleep(0.15)
    pi_metrics = browser.js("""(() => {
      const btn = document.querySelector('#btnSyncPiModels').getBoundingClientRect();
      const badge = document.querySelector('#piModelsConfigBadge').getBoundingClientRect();
      const detail = document.querySelector('#piRpcDetailText').getBoundingClientRect();
      return {
        btnW: Math.round(btn.width), btnH: Math.round(btn.height),
        badgeW: Math.round(badge.width), badgeH: Math.round(badge.height),
        detailH: Math.round(detail.height),
        overflow: document.documentElement.scrollWidth - window.innerWidth
      };
    })()""")
    assert pi_metrics['overflow'] <= 2, f'390x844 Pi bar overflow: {pi_metrics}'
    assert pi_metrics['btnW'] >= 90 and pi_metrics['btnH'] <= 48, f'390x844 sync button collapsed vertically: {pi_metrics}'
    assert pi_metrics['badgeW'] >= 60 and pi_metrics['badgeH'] <= 40, f'390x844 status badge collapsed vertically: {pi_metrics}'
    assert pi_metrics['detailH'] <= 90, f'390x844 long runtime ID consumed excessive height: {pi_metrics}'
    capture_screenshot(browser, screenshot_dir, 'p4-settings-mobile-pi.png')
    browser.js("document.querySelector('#piRpcPanel').hidden = true;")
    time.sleep(0.1)

    # Check Routes Workbench buttons & cards at 390x844.
    wb_metrics = browser.js("""(() => {
      const btns = [...document.querySelectorAll('#routesWorkbench button')].filter(b => b.offsetParent !== null);
      return btns.map(b => {
        const r = b.getBoundingClientRect();
        return { text: b.textContent.trim(), w: Math.round(r.width), h: Math.round(r.height) };
      });
    })()""")
    assert wb_metrics and all(m['w'] >= 32 and m['h'] <= 44 for m in wb_metrics), f'390x844 workbench button squeezed: {wb_metrics}'
    capture_screenshot(browser, screenshot_dir, 'p4-settings-mobile.png')
    browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
    time.sleep(0.15)

    # Verify all 5 themes render without error while workbench is open.
    for theme in ('light', 'cassette', 'crimson', 'sky', 'dark'):
        browser.js(f"document.documentElement.dataset.theme = {json.dumps(theme)};")
        assert browser.js("!document.querySelector('#routesWorkbench').hidden"), f'workbench hidden in theme {theme}'

    # Verify keyboard navigation (Tab/Escape inside settings modal closes modal cleanly).
    browser.js("document.querySelector('#settingsCloseBtn')?.focus()")
    press_escape(browser)
    browser.until("document.querySelector('#settingsModal').hidden", 'Escape closed settings modal')
    beta_id = browser.js("""(() => {
      const opt = [...document.querySelector('#routeSelect').options].find(o => o.textContent.includes('Route Beta'));
      if (!opt) throw new Error('Route Beta missing in #routeSelect');
      return opt.value;
    })()""")
    set_value(browser, '#routeSelect', beta_id, 'change')
    browser.until("document.querySelector('#composerRouteMeta').textContent.includes('Route Beta')", 'composer switched to Route Beta')
    a_chat_before2 = len(Upstream.records.get('p4a_chat', []))
    b_chat_before2 = len(Upstream.records.get('p4b_chat', []))
    send_message(browser, 'p4 route B message', 'B_REPLY_OK')
    browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'turn B finished', 30)
    assert Upstream.records.get('p4b_chat', [])[b_chat_before2:] == ['Bearer SYNTH-P4-B'], Upstream.records
    assert Upstream.records.get('p4b_chat_models', [])[-1] == 'shared/model-x', Upstream.records
    assert len(Upstream.records.get('p4a_chat', [])) == a_chat_before2, 'Route A should not receive traffic during Route B turn'
    db_after_b = app.api(f'sessions/detail?id={session_id}')
    assert any('B_REPLY_OK' in (t.get('content') or '') for t in db_after_b.get('turns', [])), db_after_b
    capture_screenshot(browser, screenshot_dir, 'p4-composer-route-bar.png')

    # 3. Restart server and verify Route B + shared/model-x survives restart cleanly.
    app.close()
    restarted = App(app.binary, app.root, app.env)
    try:
        browser.call('Page.navigate', url=restarted.base)
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput') && document.querySelector('#settingsModal')?.hidden === true && !document.querySelector('#composerInput').disabled", 'p4 restarted UI ready')
        browser.until("document.querySelector('#composerRouteMeta').textContent.includes('Route Beta')", 'Route Beta restored after restart')
        b_chat_before3 = len(Upstream.records.get('p4b_chat', []))
        send_message(browser, 'p4 route B after restart', 'B_REPLY_OK')
        browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'turn B after restart finished', 30)
        assert Upstream.records.get('p4b_chat', [])[b_chat_before3:] == ['Bearer SYNTH-P4-B'], Upstream.records
        assert Upstream.records.get('p4b_chat_models', [])[-1] == 'shared/model-x', Upstream.records
        db_after_restart = restarted.api(f'sessions/detail?id={session_id}')
        assert sum(1 for t in db_after_restart.get('turns', []) if 'B_REPLY_OK' in (t.get('content') or '')) >= 2, db_after_restart

        # 4. Delete active Route B -> confirm no silent fallback to A.
        open_settings(browser)
        browser.js("""(() => {
          const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Beta'));
          card.querySelector('[data-route-action="delete"]').click();
        })()""")
        browser.until("!document.querySelector('#appPromptDialog').hidden", 'confirm delete dialog open')
        browser.js("document.querySelector('#appPromptDialog .prompt-btn-confirm').click()")
        browser.until("!document.querySelector('#routesList').textContent.includes('Route Beta')", 'Route Beta deleted')
        routes_after_del = restarted.api('routes')
        assert routes_after_del['activeSelection']['routeId'] == '', f"deleting active B silently fell back: {routes_after_del['activeSelection']}"

        # 5. Recreate Route B with new key SYNTH-P4-B2 and same model shared/model-x, activate, and send.
        browser.js("document.querySelector('#btnAddCustomRoute').click()")
        browser.until("!document.querySelector('#routeEditorPanel').hidden", 'route editor open for recreated B')
        set_value(browser, '#routeEdDisplayName', 'Route Beta Reborn')
        set_value(browser, '#routeEdApi', 'openai-completions', 'change')
        set_value(browser, '#routeEdBaseUrl', upstream_url + '/p4b/v1')
        set_value(browser, '#routeEdApiKey', 'SYNTH-P4-B2')
        browser.js("document.querySelector('#btnAddCustomModelRow').click()")
        browser.js("""(() => {
          const rows = [...document.querySelectorAll('.route-model-row')];
          const r = rows[rows.length - 1];
          r.querySelector('.rm-id').value = 'shared/model-x';
          r.querySelector('.rm-name').value = 'Shared Model X (Reborn)';
        })()""")
        set_value(browser, '#routeEdDefaultModel', 'shared/model-x')
        browser.js("document.querySelector('#btnSubmitRouteEditor').click()")
        browser.until("document.querySelector('#routeEditorPanel').hidden && document.querySelector('#routesList').textContent.includes('Route Beta Reborn')", 'Route Beta Reborn created')
        browser.js("""(() => {
          const card = [...document.querySelectorAll('.route-card')].find(c => c.textContent.includes('Route Beta Reborn'));
          card.querySelector('[data-route-action="select"]').click();
        })()""")
        browser.until("document.querySelector('#routesActionStatus').textContent.includes('已切换当前线路：Route Beta Reborn')", 'Route Beta Reborn activated')
        browser.js("document.querySelector('#settingsCloseBtn').click()")
        browser.until("document.querySelector('#settingsModal').hidden", 'settings closed after recreate B')
        b_chat_before4 = len(Upstream.records.get('p4b_chat', []))
        send_message(browser, 'p4 route B reborn', 'B_REPLY_OK')
        browser.until("document.querySelector('#btnSend').textContent.includes('发送') && !document.querySelector('#btnSend').disabled", 'turn B reborn finished', 30)
        assert Upstream.records.get('p4b_chat', [])[b_chat_before4:] == ['Bearer SYNTH-P4-B2'], Upstream.records
        assert Upstream.records.get('p4b_chat_models', [])[-1] == 'shared/model-x', Upstream.records
        db_after_reborn = restarted.api(f'sessions/detail?id={session_id}')
        assert sum(1 for t in db_after_reborn.get('turns', []) if 'B_REPLY_OK' in (t.get('content') or '')) >= 3, db_after_reborn
    finally:
        restarted.close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', required=True, type=Path)
    parser.add_argument('--runtime', type=Path, default=Path(os.environ['PI_TAVERN_PI_RUNTIME']) if os.environ.get('PI_TAVERN_PI_RUNTIME') else None)
    parser.add_argument('--browser', type=Path, default=default_browser_path())
    parser.add_argument('--screenshots-dir', type=Path, default=None)
    args = parser.parse_args()
    upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    upstream_url = f'http://127.0.0.1:{upstream.server_port}'
    root = Path(tempfile.mkdtemp(prefix='pi-tavern-settings-regression-'))
    browser_proc, browser = launch_browser(args.browser, root / 'browser-profile')
    browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
    try:
        direct = App(args.binary, root / 'direct')
        try:
            run_direct(direct, browser, upstream_url)
        finally:
            direct.close()
        print('PASS direct endpoint credential/model scope + restart send')
        p4_app = App(args.binary, root / 'p4-multi-route')
        try:
            run_p4_multi_route(p4_app, browser, upstream_url, screenshot_dir=args.screenshots_dir)
        finally:
            p4_app.close()
        print('PASS P4 multi-route A->B(same model)->restart->delete B->recreate B + probes + credentials + responsive')
        late_load = App(args.binary, root / 'late-load')
        try:
            run_slow_start(late_load, browser)
            print('PASS slow startup shows progress before empty workspace')
            run_late_load_settings(late_load, browser, upstream_url)
        finally:
            late_load.close()
        print('PASS late settings load cannot overwrite newer draft')
        if args.runtime:
            env = {'PI_TAVERN_PI_RUNTIME': str(args.runtime.resolve())}
            pi_app = App(args.binary, root / 'pi', env=env)
            try:
                run_pi(pi_app, browser, upstream_url)
            finally:
                pi_app.close()
            print('PASS managed Pi endpoint credential/model scope + restart send')
        else:
            print('SKIP managed Pi (--runtime not provided)')
    finally:
        browser_proc.terminate()
        try:
            browser_proc.wait(timeout=5)
        except Exception:
            browser_proc.kill()


if __name__ == '__main__':
    try:
        main()
    except Exception as exc:
        import traceback
        traceback.print_exc()
        print('FAIL', exc)
        sys.exit(1)
