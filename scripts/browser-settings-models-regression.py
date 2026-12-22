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
import http.server
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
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

    def do_POST(self):
        size = int(self.headers.get('Content-Length', '0'))
        payload = self.rfile.read(size)
        endpoint = 'a' if self.path.startswith('/a/') else ('b' if self.path.startswith('/b/') else '')
        auth = self.headers.get('Authorization', '')
        with self.lock:
            Upstream.records.setdefault(endpoint + '_chat', []).append(auth)
        if self.path.endswith('/chat/completions'):
            reply = 'A_REPLY_OK' if endpoint == 'a' else 'B_REPLY_OK'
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
        endpoint = 'a' if self.path.startswith('/a/') else ('b' if self.path.startswith('/b/') else '')
        auth = self.headers.get('Authorization', '')
        if self.path.endswith('/models'):
            with self.lock:
                Upstream.records.setdefault(endpoint + '_models', []).append(auth)
            models = ['team-qa/model-a', 'z-other/ns/model-b'] if endpoint == 'a' else ['model-b']
            self._json(200, {'object': 'list', 'data': [{'id': m, 'object': 'model'} for m in models]})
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
            [str(self.binary), '--web', f'127.0.0.1:{self.ui_port}', '--data-dir', str(self.root / 'data')],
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


def open_settings(browser):
    browser.js("document.querySelector('#btnOpenSettings').click()")
    browser.until("!document.querySelector('#settingsModal').hidden && document.querySelector('#cfgBaseUrl')", 'settings open')
    time.sleep(.25)


def save_settings(browser):
    browser.js("document.querySelector('#btnSaveSettings').click()")
    browser.until("document.querySelector('#settingsModal').hidden", 'settings saved/closed', 30)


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


def launch_browser(edge, profile):
    cdp = free_port()
    proc = subprocess.Popen([str(edge), '--headless=new', '--disable-gpu', '--no-first-run',
                             '--no-default-browser-check', f'--remote-debugging-port={cdp}',
                             f'--user-data-dir={profile}', 'about:blank'],
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    def target():
        with urllib.request.urlopen(f'http://127.0.0.1:{cdp}/json', timeout=2) as r:
            return next((x['webSocketDebuggerUrl'] for x in json.load(r) if x['type'] == 'page'), None)
    browser = Browser(wait(target, 'Edge CDP'))
    browser.call('Page.enable')
    return proc, browser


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
    browser.call('Page.reload')
    browser.until("document.querySelector('#chatThinking')?.value==='xhigh'", 'restored saved level after reload')
    print('PASS thinking controls, upstream effort, reset and reload')


def run_direct(app, browser, upstream_url):
    app.api('sessions', {'cardId': '__scratch__', 'title': 'Credential Scope', 'ephemeral': False})
    gate_id = install_delivery_gate(browser, '/api/pi/models')
    browser.call('Page.navigate', url=app.base)
    browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput')", 'direct UI ready')
    browser.until("window.__deliveryGate && __deliveryGate.pending('/api/pi/models') >= 1", 'startup Pi models request held at delivery')
    open_settings(browser)
    browser.until("__deliveryGate.pending('/api/pi/models') >= 2", 'open-settings Pi models request held at delivery')
    browser.js("document.querySelector('#btnModeDirect').click()")
    set_value(browser, '#cfgProviderType', 'openai', 'change')
    set_value(browser, '#cfgBaseUrl', upstream_url + '/a/v1')
    set_value(browser, '#cfgApiKey', 'SYNTH-A')
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 2 个模型')", 'A fetched')
    assert options(browser, '#cfgDefaultModel') == ['team-qa/model-a', 'z-other/ns/model-b'], options(browser, '#cfgDefaultModel')
    assert Upstream.records['a_models'][-1] == 'Bearer SYNTH-A', Upstream.records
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
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput')", 'restarted UI ready')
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
        browser.js("document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}))")
        browser.until("document.querySelector('#settingsModal').hidden", 'late-load settings closed')
    finally:
        remove_delivery_gate(browser, gate_id)


def run_pi(app, browser, upstream_url):
    app.api('sessions', {'cardId': '__scratch__', 'title': 'Managed Pi Scope', 'ephemeral': False})
    browser.call('Page.navigate', url=app.base)
    browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput')", 'pi UI ready')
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
    assert Upstream.records['a_chat'][-1] == 'Bearer SYNTH-A'
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    managed_a = (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    assert 'SYNTH-A' in managed_a and 'team-qa/model-a' in managed_a and 'z-other/ns/model-b' in managed_a, managed_a
    assert 'tavern/team-qa' not in managed_a and 'tavern/z-other/ns' not in managed_a, managed_a
    # Re-save from the settings UI must preserve opaque namespace IDs and full IDs.
    open_settings(browser)
    time.sleep(.3)
    save_settings(browser)
    send_message(browser, 'pi A resave', 'A_REPLY_OK')
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    managed_resave = (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    assert 'tavern/team-qa' not in managed_resave and 'tavern/z-other/ns' not in managed_resave, managed_resave
    check_thinking(app, browser)
    # Fetching B models is an unsaved draft: Escape/overlay close must not alter chat model/mode.
    open_settings(browser)
    time.sleep(.3)
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    assert browser.js("document.querySelector('#cfgApiKey').value") == ''
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'pi B draft fetched')
    assert options(browser, '#cfgDefaultModel') == ['model-b'], options(browser, '#cfgDefaultModel')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'draft fetch polluted chat model'
    browser.js("document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}))")
    browser.until("document.querySelector('#settingsModal').hidden", 'escape closes settings')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'escape close polluted chat model'
    assert browser.js("document.querySelector('#btnModePiRpc').classList.contains('is-active')"), 'escape close polluted draft mode'
    send_message(browser, 'pi A after draft close', 'A_REPLY_OK')
    assert Upstream.records['a_chat'][-1] == 'Bearer SYNTH-A'
    assert Upstream.records['a_chat_models'][-1] == 'team-qa/model-a', Upstream.records['a_chat_models']
    assert 'SYNTH-B' not in (app.root / 'data' / 'pi' / 'models.json').read_text(encoding='utf-8')
    # Overlay close also discards the draft model list.
    open_settings(browser)
    time.sleep(.3)
    set_value(browser, '#cfgBaseUrl', upstream_url + '/b/v1')
    browser.js("document.querySelector('#btnFetchModels').click()")
    browser.until("document.querySelector('#settingsStatusText').textContent.includes('已拉取 1 个模型')", 'pi B overlay draft fetched')
    browser.js("document.querySelector('#settingsModal').click()")
    browser.until("document.querySelector('#settingsModal').hidden", 'overlay closes settings')
    assert browser.js("document.querySelector('#modelSelect').value") == 'team-qa/model-a', 'overlay close polluted chat model'
    # Now actually configure B (blank key fetch must not receive A credentials).
    open_settings(browser)
    time.sleep(.3)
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
    assert Upstream.records['b_chat'][-1] == 'Bearer SYNTH-B'
    assert Upstream.records['b_chat_models'][-1] == 'model-b', Upstream.records['b_chat_models']
    app.close()
    restarted = App(app.binary, app.root, app.env)
    try:
        browser.call('Page.navigate', url=restarted.base)
        browser.until("document.querySelector('#messageList') && document.querySelector('#composerInput')", 'restarted Pi UI ready')
        send_message(browser, 'pi B after restart', 'B_REPLY_OK')
        assert Upstream.records['b_chat'][-1] == 'Bearer SYNTH-B'
        assert Upstream.records['b_chat_models'][-1] == 'model-b', Upstream.records['b_chat_models']
    finally:
        restarted.close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', required=True, type=Path)
    parser.add_argument('--runtime', type=Path, default=Path(os.environ['PI_TAVERN_PI_RUNTIME']) if os.environ.get('PI_TAVERN_PI_RUNTIME') else None)
    parser.add_argument('--browser', type=Path, default=Path(os.environ.get('ProgramFiles(x86)', 'C:/Program Files (x86)')) / 'Microsoft/Edge/Application/msedge.exe')
    args = parser.parse_args()
    upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    upstream_url = f'http://127.0.0.1:{upstream.server_port}'
    root = Path(tempfile.mkdtemp(prefix='pi-tavern-settings-regression-'))
    browser_proc, browser = launch_browser(args.browser, root / 'edge')
    browser.call('Emulation.setDeviceMetricsOverride', width=1440, height=900, deviceScaleFactor=1, mobile=False)
    try:
        direct = App(args.binary, root / 'direct')
        try:
            run_direct(direct, browser, upstream_url)
        finally:
            direct.close()
        print('PASS direct endpoint credential/model scope + restart send')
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
