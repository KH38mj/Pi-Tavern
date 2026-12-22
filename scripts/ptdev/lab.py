"""Local-only test lab. No attach, general CDP console, or production listener."""
from contextlib import ExitStack
import ctypes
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
from urllib.parse import urlsplit

import psutil

from . import fixtures
from .cdp import Browser

ROOT = Path(__file__).resolve().parents[2]
OUT = ROOT / 'dist' / 'ptdev'
HOST = '127.0.0.1'
EDGE = Path(os.environ.get('ProgramFiles(x86)', 'C:/Program Files (x86)')) / 'Microsoft/Edge/Application/msedge.exe'


class LabError(Exception):
    """Only constant messages suitable for CLI output."""


def free_port():
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        return sock.getsockname()[1]


def isolation_env(root):
    env = {k: v for k, v in os.environ.items() if k.upper() in {
        'SYSTEMROOT', 'SYSTEMDRIVE', 'WINDIR', 'COMSPEC', 'PROGRAMFILES', 'PROGRAMFILES(X86)',
        'PROGRAMW6432', 'COMMONPROGRAMFILES', 'COMMONPROGRAMFILES(X86)', 'PROGRAMDATA',
        'NUMBER_OF_PROCESSORS', 'PROCESSOR_ARCHITECTURE', 'LANG', 'TZ'}}
    env.update(HOME=str(root), USERPROFILE=str(root), LOCALAPPDATA=str(root), APPDATA=str(root),
               TEMP=str(root), TMP=str(root), NO_PROXY=HOST, PI_OFFLINE='1',
               PATH=str(Path(os.environ.get('SystemRoot', 'C:/Windows')) / 'System32'),
               PI_CODING_AGENT_DIR=str(root/'pi'), PI_TAVERN_PI_RUNTIME=str(root/'no-runtime'),
               WEBVIEW2_USER_DATA_FOLDER=str(root/'webview'))
    return env


class Synthetic(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path != '/v1/models':
            return self.send_error(404)
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(b'{"data":[{"id":"ptdev"}]}')

    def do_POST(self):
        if self.path != '/v1/chat/completions':
            return self.send_error(404)
        self.rfile.read(int(self.headers['Content-Length']))
        self.server.requests += 1
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.end_headers()
        self.wfile.write(b'data: {"choices":[{"delta":{"content":"synthetic response"}}]}\n\n')
        if self.server.fail:
            self.wfile.write(b'data: {"error":{"message":"synthetic error"}}\n\n')
        else:
            self.wfile.write(b'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6}}\n\n')
        self.wfile.write(b'data: [DONE]\n\n')


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        raise LabError('unexpected redirect')


HTTP = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())


def job_guard():
    """Dedicated supervisor only. Windows closes the job when this process dies."""
    if os.name != 'nt':
        raise LabError('requires Windows x64')
    from ctypes import wintypes as w
    dll = ctypes.WinDLL('kernel32', use_last_error=True)
    dll.CreateJobObjectW.restype = w.HANDLE
    job = w.HANDLE(dll.CreateJobObjectW(None, None))
    # JOBOBJECT_EXTENDED_LIMIT_INFORMATION, native x64 ABI; LimitFlags at byte 16.
    if ctypes.sizeof(w.HANDLE) != 8 or not job:
        raise LabError('requires a Windows x64 Job Object')
    limits = (w.DWORD * 36)()
    limits[4] = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    if not dll.SetInformationJobObject(job, 9, ctypes.byref(limits), ctypes.sizeof(limits)) or not dll.AssignProcessToJobObject(job, w.HANDLE(-1)):
        raise LabError('cannot contain child processes')
    # Job handle is deliberately kept until process teardown, not passed to children.


def _terminate(process):
    try:
        tree = psutil.Process(process.pid).children(recursive=True) if process.poll() is None else []
    except psutil.NoSuchProcess:
        tree = []
    if process.poll() is None:
        process.terminate()
    process.wait(timeout=10)
    for child in tree:
        try:
            child.kill()
        except psutil.NoSuchProcess:
            pass
    psutil.wait_procs(tree, timeout=5)


def owns_port(proc, port, children=False):
    if proc.poll() is not None:
        return False
    try:
        root = psutil.Process(proc.pid)
        owners = {root.pid}
        if children:
            owners.update(p.pid for p in root.children(recursive=True))
        return any(c.pid in owners and c.status == psutil.CONN_LISTEN and c.laddr == (HOST, port)
                   for c in psutil.net_connections(kind='tcp4'))
    except psutil.NoSuchProcess:
        return False


def wait_for(proc, probe, failure, timeout=60):
    deadline = time.monotonic() + timeout
    while proc.poll() is None and time.monotonic() < deadline:
        try:
            result = probe()
            if result:
                return result
        except (OSError, StopIteration, ValueError):
            pass
        time.sleep(.15)
    raise LabError(failure)


def discover(proc, dbg, desktop):
    if not owns_port(proc, dbg, children=desktop):
        return None
    with HTTP.open(f'http://{HOST}:{dbg}/json/list', timeout=2) as response:
        for page in json.load(response):
            if page.get('type') != 'page':
                continue
            target = page.get('url', '')
            if desktop:
                if not re.fullmatch(r'http://127\.0\.0\.1:\d+/?', target) or not owns_port(proc, urlsplit(target).port):
                    continue
            elif target != 'about:blank':
                continue
            ws = page.get('webSocketDebuggerUrl', '')
            if re.fullmatch(rf'ws://127\.0\.0\.1:{dbg}/devtools/page/[a-zA-Z0-9-]+', ws):
                return ws, target.rstrip('/')


class Lab:
    def __init__(self, binary, desktop=False):
        self.desktop = desktop
        self.binary = Path(binary).resolve(strict=True)
        self.stack = ExitStack()
        self.fixture = None

    def launch(self, *args):
        proc = subprocess.Popen(list(map(str, args)), env=self.env, cwd=self.tmp,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.stack.callback(_terminate, proc)
        return proc

    def __enter__(self):
        try:
            self.start()
        except BaseException:
            self.stack.close()
            raise
        return self

    def __exit__(self, *exc):
        self.stack.close()

    def start(self):
        self.tmp = Path(self.stack.enter_context(tempfile.TemporaryDirectory(prefix='ptdev-')))
        self.env = isolation_env(self.tmp)
        # Chromium startup requires the OS USERPROFILE. Both browser profiles,
        # app data, HOME and Pi remain redirected to fresh directories.
        mock = self.stack.enter_context(http.server.ThreadingHTTPServer((HOST, 0), Synthetic))
        mock.requests, mock.fail = 0, False
        self.mock = mock
        threading.Thread(target=mock.serve_forever, daemon=True).start()
        self.stack.callback(mock.shutdown)
        dbg = free_port()
        flags = [f'--remote-debugging-port={dbg}', '--remote-debugging-address=127.0.0.1',
                 '--no-first-run', '--disable-background-networking', '--no-proxy-server']
        app = [self.binary, '--data-dir', self.tmp/'data']
        # Set the direct synthetic endpoint through the real settings API before
        # any UI (including desktop) starts its asynchronous model discovery.
        port = free_port()
        while port == dbg:
            port = free_port()
        self.origin = f'http://{HOST}:{port}'
        self.proc = self.launch(*app, '--web', f'{HOST}:{port}')
        wait_for(self.proc, lambda: owns_port(self.proc, port), 'web listener not owned by new process')
        if not self.api('health').get('ok'):
            raise LabError('health check failed')
        self.endpoint = f'http://{HOST}:{mock.server_port}/v1'
        saved = self.api('settings', dict(runtimeMode='direct', runtimePolicyVersion=1, providerType='openai',
                                          apiKey='fixture-only', baseUrl=self.endpoint, defaultModel='ptdev',
                                          models=['ptdev'], magicContextEnabled=False))
        if saved.get('effectiveRuntimeMode') != 'direct':
            raise LabError('mock configuration failed')
        self.env["USERPROFILE"] = os.environ["USERPROFILE"]
        if self.desktop:
            _terminate(self.proc)
            self.env['WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS'] = ' '.join(flags)
            self.proc = self.viewer = self.launch(*app)
        else:
            self.viewer = self.launch(EDGE, '--headless=new', '--window-size=1440,900', *flags,
                                      '--no-default-browser-check', f'--user-data-dir={self.tmp / "edge"}', 'about:blank')
        ws, origin = wait_for(self.viewer, lambda: discover(self.viewer, dbg, self.desktop), 'no owned CDP target')
        if self.desktop:
            self.origin = origin
            if not self.api('health').get('ok'):
                raise LabError('desktop health check failed')
        self.browser = self.stack.enter_context(Browser(ws))
        self.browser.call('Page.navigate', url=self.origin + '/?ptdev=ready')
        self.browser.until("location.search==='?ptdev=ready' && document.readyState==='complete' && !!document.querySelector('#appShell')?.dataset.theme", 'initial page', 40)

    def request(self, path, data=None, headers=None):
        if self.proc.poll() is not None:
            raise LabError('isolated app stopped')
        if data is not None and not isinstance(data, bytes):
            data = json.dumps(data).encode()
        req = urllib.request.Request(self.origin+'/api/'+path, data, headers or {'Content-Type':'application/json'})
        return HTTP.open(req, timeout=30)

    def api(self, *args):
        with self.request(*args) as response:
            return json.load(response)

    def run(self, op, arg=None):
        b = self.browser
        if op == 'status':
            return {'ok': self.api('health')['ok'], 'running': True, 'mode': 'desktop' if self.desktop else 'web',
                    'fixture': self.fixture and self.fixture['name'], 'mockRequests': self.mock.requests,
                    'theme': b.js('document.querySelector("#appShell").dataset.theme')}
        if op == 'fixture':
            self.fixture = None
            f = fixtures.create(self.api, arg)
            fixtures.open_fixture(b, f)
            self.fixture = f
            return {'ok':True, 'name':arg, 'sessionId':f['sessionId'], 'floors':f['turnCount']}
        if op == 'theme':
            return b.theme(arg)
        if op == 'inspect' and arg is None:
            return b.inspect()
        if (op, arg) in [('inspect', 'hud'), ('exercise', 'hud')]:
            if not self.fixture:
                raise LabError('load a fixture first')
            if not b.js("document.querySelector('.thread-item.is-active .thread-title')?.textContent.trim() === " + json.dumps(self.fixture['title'])):
                raise LabError('fixture no longer active')
            fn = fixtures.exercise_hud if op == 'exercise' else fixtures.inspect_hud
            data = fn(b, self.api, self.fixture)
            for key in ('token', 'observation_channels'):
                data.pop(key, None)
            data['backend'].pop('lastEventSource', None)
            if arg == 'hud' and self.fixture['name'] == 'swipes':
                turns = self.api('sessions/detail?id='+self.fixture['sessionId'])['turns']
                row = next((t for t in turns if t['id'] == self.fixture['swipeTurnId']), None)
                if row:
                    state = json.loads(row['stateJson'])
                    data['scopes'].update(floor=turns.index(row), swipeIndex=state.get('swipeIndex', 0),
                                          candidateCount=len(state.get('swipes', [])))
            return {'ok': True, **data}
        if op == 'network':
            return b.network()
        if op == 'errors':
            result = b.errors()
            # Arbitrary console text can contain prose even after token redaction.
            result['entries'] = [{'kind': e['kind'], 'level': e['level']} for e in result['entries']]
            return result
        if op == 'screenshot':
            path = OUT / f'shot-{time.time_ns()}.png'
            with path.open('xb') as f:
                f.write(b.screenshot())
            return {'ok':True, 'file':path.relative_to(ROOT).as_posix()}
        raise LabError('unsupported operation')
