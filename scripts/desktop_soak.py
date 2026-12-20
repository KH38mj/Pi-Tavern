"""2-hour desktop WebView soak using packaged exe + local fake upstream.

Requires psutil and websocket-client. Use a new --out directory for each run.
Usage: python scripts/desktop_soak.py --binary dist/pi-tavern-dev.exe --mode pi_rpc --duration 7200 --out dist/soak-2h
"""
import argparse, http.server, json, os, sqlite3, socket, subprocess, sys, threading, time, urllib.request
from pathlib import Path
import websocket
import psutil

def freeport():
    s = socket.socket(); s.bind(('127.0.0.1', 0)); p = s.getsockname()[1]; s.close(); return p

class Upstream(http.server.BaseHTTPRequestHandler):
    def handle(self):
        try:
            super().handle()
        except ConnectionResetError:
            # Stop aborts the upstream socket, sometimes before a request line.
            pass

    def log_message(self, *a): pass
    def do_POST(self):
        n = int(self.headers.get('Content-Length', '0')); self.rfile.read(n)
        self.server.requests += 1
        self.server.started.set()
        self.send_response(200); self.send_header('Content-Type', 'text/event-stream'); self.end_headers()
        try:
            for i in range(24):
                delta = {'role': 'assistant', 'content': '巡检回复'} if i == 0 else {'content': '片段'}
                chunk = {'id': 'soak', 'object': 'chat.completion.chunk', 'choices': [{'index': 0, 'delta': delta, 'finish_reason': None}]}
                self.wfile.write(('data: ' + json.dumps(chunk, ensure_ascii=False) + '\n\n').encode()); self.wfile.flush()
                time.sleep(.05)
            self.wfile.write(b'data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n')
            self.wfile.write(b'data: [DONE]\n\n'); self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError):
            pass

class CDP:
    def __init__(self, url):
        self.ws = websocket.create_connection(url, timeout=20, suppress_origin=True); self.seq = 0
    def call(self, method, **params):
        self.seq += 1; i = self.seq; self.ws.send(json.dumps({'id': i, 'method': method, 'params': params}))
        while True:
            r = json.loads(self.ws.recv())
            if r.get('id') == i:
                if 'error' in r: raise RuntimeError(r['error'])
                return r.get('result', {})
    def js(self, code):
        r = self.call('Runtime.evaluate', expression=code, returnByValue=True, awaitPromise=True)
        if r.get('exceptionDetails'): raise RuntimeError(r['exceptionDetails'])
        return r.get('result', {}).get('value')
    def wait(self, code, desc, timeout=20):
        end = time.time() + timeout
        while time.time() < end:
            try:
                if self.js(code): return True
            except Exception:
                pass
            time.sleep(.15)
        raise RuntimeError('timeout: ' + desc)

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--binary', required=True, type=Path)
    ap.add_argument('--duration', type=int, required=True)
    ap.add_argument('--out', required=True, type=Path)
    ap.add_argument('--interval', type=float, default=20)
    ap.add_argument('--mode', choices=['direct', 'pi_rpc'], default='direct')
    args = ap.parse_args()
    if args.duration <= 0 or args.interval < 0 or args.out.exists():
        ap.error('use a new output path, positive duration and non-negative interval')
    out = args.out.resolve(); data = out / 'data'
    data.mkdir(parents=True)
    upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
    upstream.started = threading.Event()
    upstream.requests = 0
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    dbg = freeport(); log = open(out / 'desktop.log', 'wb')
    env = {k: v for k, v in os.environ.items() if k not in ('PI_TAVERN_PI_RUNTIME', 'PI_TAVERN_PI_BIN', 'PI_CODING_AGENT_DIR')}
    env['WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS'] = f'--remote-debugging-port={dbg}'
    env['WEBVIEW2_USER_DATA_FOLDER'] = str(out / 'webview')
    proc = subprocess.Popen([str(args.binary.resolve()), '--data-dir', str(data)], env=env, stdout=log, stderr=log)
    progress = open(out / 'progress.jsonl', 'a', encoding='utf8'); report = {'ok': False, 'duration': args.duration, 'cycles': 0, 'errors': [], 'samples': []}
    report['runtime'] = args.mode
    observed = set()
    turns_a = turns_b = 0
    try:
        wsurl = None
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline and proc.poll() is None:
            try:
                t = json.load(urllib.request.urlopen(f'http://127.0.0.1:{dbg}/json', timeout=1))
                wsurl = next(x['webSocketDebuggerUrl'] for x in t if x.get('type') == 'page'); break
            except Exception: time.sleep(.25)
        if not wsurl: raise RuntimeError('webview CDP target not found')
        cdp = CDP(wsurl); cdp.call('Runtime.enable'); cdp.call('Page.enable')
        cdp.wait("document.querySelector('#composerInput')!==null", 'webview loaded', 30)
        base = cdp.js('location.origin').rstrip('/')
        def api(path, body=None):
            req = urllib.request.Request(base + '/api/' + path, json.dumps(body).encode() if body is not None else None, headers={'Content-Type': 'application/json'})
            with urllib.request.urlopen(req, timeout=20) as r: return json.load(r)
        config = api('settings', {
            'runtimeMode': args.mode, 'runtimeSource': 'auto', 'runtimePolicyVersion': 1,
            'modelsSource': 'upstream', 'apiKey': 'fixture-only-no-real-key', 'providerType': 'openai',
            'baseUrl': f'http://127.0.0.1:{upstream.server_port}/v1', 'defaultModel': 'soak-model',
            'models': ['soak-model'], 'magicContextEnabled': False,
        })
        if config['effectiveRuntimeMode'] != args.mode:
            raise RuntimeError('unexpected runtime mode')
        if args.mode == 'pi_rpc' and api('pi/status')['pi']['source'] != 'bundled':
            raise RuntimeError('expected bundled Pi')
        sa = api('sessions', {'cardId': '__scratch__', 'title': 'SoakA', 'ephemeral': False})['session']['id']
        sb = api('sessions', {'cardId': '__scratch__', 'title': 'SoakB', 'ephemeral': False})['session']['id']
        cdp.call('Page.reload'); time.sleep(1); cdp.wait("document.querySelector('#composerInput')!==null", 'webview reload', 30)
        def select(title):
            if cdp.js("document.querySelector('#breadcrumbThread').textContent") == title:
                ready()
                return
            cdp.js("(()=>{const b=[...document.querySelectorAll('button')].find(x=>x.textContent.trim()===" + json.dumps(title) + ");if(!b)return false;b.click();return true})()")
            cdp.wait("document.querySelector('#breadcrumbThread').textContent === " + json.dumps(title), 'selected ' + title)
            ready()
        def send(text):
            ok = cdp.js("(()=>{const e=document.querySelector('#composerInput'),b=document.querySelector('#btnSend');if(!e||!b||b.disabled)return false;e.value=" + json.dumps(text) + ";e.dispatchEvent(new Event('input',{bubbles:true}));b.click();return true})()")
            if not ok: raise RuntimeError('composer unavailable')
        def ready():
            cdp.wait("(()=>{const b=document.querySelector('#btnSend');return b&&!b.disabled&&b.textContent.includes('发送')})()", 'send ready', 25)
        def wait_busy():
            cdp.wait("(()=>{const b=document.querySelector('#btnSend');return b&&b.textContent.includes('停止')})()", 'sending busy', 5)
        def stop_click():
            cdp.js("(()=>{const b=document.querySelector('#btnSend');if(b&&b.textContent.includes('停止')){b.click();return true}return false})()")
        def regenerate():
            return cdp.js("(()=>{const b=[...document.querySelectorAll('button')].reverse().find(x=>x.textContent.includes('重新生成'));if(b){b.click();return true}return false})()")
        start = time.monotonic(); i = 0
        while time.monotonic() - start < args.duration:
            mode = i % 3; i += 1
            title = 'SoakB' if mode == 1 else 'SoakA'
            select(title)
            upstream.started.clear()
            if mode == 2:
                if not regenerate():
                    raise RuntimeError('regenerate unavailable')
            else:
                send(f'巡检 {i} {title}')
            wait_busy()
            if not upstream.started.wait(10):
                raise RuntimeError('no request reached the upstream')
            if mode == 1:
                time.sleep(.35); stop_click()
            ready()
            a = api('sessions/detail?id=' + sa)['turns']
            b = api('sessions/detail?id=' + sb)['turns'] or []
            turns_a, turns_b = len(a), len(b)
            if (turns_a, turns_b, upstream.requests) != (2*((i+2)//3), (i+1)//3, i):
                raise RuntimeError(f'wrong turn/request counts at {i}: {turns_a}/{turns_b}/{upstream.requests}')
            if a[-1]['role'] != 'assistant' or a[-1]['content'] != '巡检回复' + '片段'*23 or (b and b[-1]['role'] != 'user'):
                raise RuntimeError(f'wrong completion or stop at {i}')
            if mode == 2 and len(json.loads(a[-1]['stateJson'])['swipes']) != 2:
                raise RuntimeError(f'missing regenerated candidate at {i}')
            js_mem = cdp.js("(()=>({heap:(performance.memory&&performance.memory.usedJSHeapSize)||0,doms:document.getElementsByTagName('*').length,rows:document.querySelectorAll('#messageList>*').length,iframes:document.querySelectorAll('iframe').length,composer:!!document.querySelector('#composerInput')}))()")
            pp = psutil.Process(proc.pid)
            children = pp.children(recursive=True)
            observed.update(children)
            rss = pp.memory_info().rss
            for child in children:
                try:
                    rss += child.memory_info().rss
                except psutil.NoSuchProcess:
                    pass
            beat = {'t': round(time.monotonic() - start, 1), 'cycle': i, 'mode': mode, 'turnsA': turns_a, 'turnsB': turns_b, 'heap': js_mem['heap'], 'doms': js_mem['doms'], 'rows': js_mem['rows'], 'iframes': js_mem['iframes'], 'rss': rss, 'alive': proc.poll() is None}
            progress.write(json.dumps(beat, ensure_ascii=False) + '\n'); progress.flush()
            if proc.poll() is not None: raise RuntimeError('desktop process exited')
            if i % 5 == 0: report['samples'].append(beat)
            report['cycles'] = i
            time.sleep(min(args.interval, max(0, args.duration - (time.monotonic() - start))))
        report['elapsed'] = round(time.monotonic() - start, 1)
        if i < 3:
            raise RuntimeError('duration too short for a complete send/stop/regenerate sequence')
        report['ok'] = True
    except Exception as e:
        report['errors'].append(str(e))
    finally:
        try: progress.close()
        except Exception: pass
        if proc.poll() is None:
            observed.update(psutil.Process(proc.pid).children(recursive=True))
            subprocess.run(['taskkill', '/PID', str(proc.pid), '/T', '/F'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        log.close(); upstream.shutdown(); upstream.server_close()
        try:
            proc.wait(timeout=10)
            _, alive = psutil.wait_procs([ch for ch in observed if ch.is_running()], timeout=5)
            report['orphans'] = [ch.pid for ch in alive]
            db = sqlite3.connect((data / 'pi-tavern.db').as_uri() + '?mode=ro', uri=True)
            try:
                report['integrity'] = db.execute('PRAGMA integrity_check').fetchone()[0]
                report['staging'] = db.execute("SELECT count(*) FROM turn_transactions WHERE status='staging'").fetchone()[0]
                report['turns'] = db.execute('SELECT count(*) FROM turns').fetchone()[0]
                if alive or report['integrity'] != 'ok' or report['staging'] or report['turns'] != turns_a + turns_b:
                    raise RuntimeError('residual process or inconsistent store')
            finally:
                db.close()
        except Exception as exc:
            report['ok'] = False
            report['errors'].append(str(exc))
        (out / 'report.json').write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding='utf8')
    print(json.dumps({'ok': report.get('ok'), 'cycles': report.get('cycles'), 'errors': report.get('errors'), 'orphans': report.get('orphans')}, ensure_ascii=False))

    return 0 if report['ok'] else 1

if __name__ == '__main__':
    sys.exit(main())
