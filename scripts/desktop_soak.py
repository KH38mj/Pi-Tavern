"""2-hour desktop WebView soak using packaged exe + local fake upstream.

Usage: python scripts/desktop_soak.py --binary dist/pi-tavern-dev.exe --duration 7200 --out dist/soak-2h
"""
import argparse, http.server, json, os, shutil, socket, subprocess, sys, threading, time, urllib.request
from pathlib import Path
import websocket

def freeport():
    s = socket.socket(); s.bind(('127.0.0.1', 0)); p = s.getsockname()[1]; s.close(); return p

class Upstream(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        n = int(self.headers.get('Content-Length', '0')); self.rfile.read(n)
        self.send_response(200); self.send_header('Content-Type', 'text/event-stream'); self.end_headers()
        try:
            for i in range(24):
                delta = {'role': 'assistant', 'content': '巡检回复'} if i == 0 else {'content': '片段'}
                chunk = {'id': 'soak', 'object': 'chat.completion.chunk', 'choices': [{'index': 0, 'delta': delta, 'finish_reason': None}]}
                self.wfile.write(('data: ' + json.dumps(chunk, ensure_ascii=False) + '\n\n').encode()); self.wfile.flush()
                time.sleep(.05)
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
    ap = argparse.ArgumentParser(); ap.add_argument('--binary', required=True, type=Path); ap.add_argument('--duration', type=int, required=True); ap.add_argument('--out', required=True, type=Path); args = ap.parse_args()
    out = args.out.resolve(); data = out / 'data'
    if out.exists(): shutil.rmtree(out)
    (data / 'pi').mkdir(parents=True)
    upstream = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream); threading.Thread(target=upstream.serve_forever, daemon=True).start()
    model = {'id': 'soak-model', 'name': 'Soak Model', 'reasoning': False, 'input': ['text'], 'contextWindow': 32000, 'maxTokens': 4096}
    (data / 'pi' / 'models.json').write_text(json.dumps({'providers': {'one': {'baseUrl': f'http://127.0.0.1:{upstream.server_port}/v1', 'api': 'openai-completions', 'apiKey': 'fixture-only-no-real-key', 'models': [model]}}}, ensure_ascii=False), encoding='utf8')
    dbg = freeport(); log = open(out / 'desktop.log', 'wb')
    env = {k: v for k, v in os.environ.items() if k not in ('PI_TAVERN_PI_RUNTIME', 'PI_TAVERN_PI_BIN', 'PI_CODING_AGENT_DIR')}
    env['WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS'] = f'--remote-debugging-port={dbg}'
    proc = subprocess.Popen([str(args.binary.resolve()), '--data-dir', str(data)], env=env, stdout=log, stderr=log)
    progress = open(out / 'progress.jsonl', 'a', encoding='utf8'); report = {'ok': False, 'duration': args.duration, 'cycles': 0, 'errors': [], 'samples': []}
    try:
        wsurl = None
        for _ in range(120):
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
        api('settings', {'runtimeMode': 'direct', 'providerType': 'openai', 'baseUrl': f'http://127.0.0.1:{upstream.server_port}/v1', 'defaultModel': 'soak-model', 'models': ['soak-model'], 'magicContextEnabled': False})
        sa = api('sessions', {'cardId': '__scratch__', 'title': 'SoakA', 'ephemeral': False})['session']['id']
        sb = api('sessions', {'cardId': '__scratch__', 'title': 'SoakB', 'ephemeral': False})['session']['id']
        cdp.call('Page.reload'); time.sleep(1); cdp.wait("document.querySelector('#composerInput')!==null", 'webview reload', 30)
        def select(title):
            cdp.js("(()=>{const b=[...document.querySelectorAll('button')].find(x=>x.textContent.trim()===" + json.dumps(title) + ");if(!b)return false;b.click();return true})()")
            time.sleep(.25)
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
        start = time.time(); i = 0
        while time.time() - start < args.duration:
            i += 1; mode = i % 3; title = 'SoakA' if mode != 1 else 'SoakB'
            select(title)
            if mode == 2:
                if regenerate():
                    wait_busy()
                ready()
            else:
                send(f'巡检 {i} {title}')
                if mode == 1:
                    time.sleep(.45); stop_click()
                else:
                    wait_busy()
                ready()
            detail = api('sessions/detail?id=' + sa); turns_a = len(detail.get('turns', []))
            detail_b = api('sessions/detail?id=' + sb); turns_b = len(detail_b.get('turns', []))
            js_mem = cdp.js("(()=>({heap:(performance.memory&&performance.memory.usedJSHeapSize)||0,doms:document.getElementsByTagName('*').length,rows:document.querySelectorAll('#messageList>*').length,iframes:document.querySelectorAll('iframe').length,composer:!!document.querySelector('#composerInput')}))()")
            rss = 0
            try:
                import psutil
                pp = psutil.Process(proc.pid)
                rss = pp.memory_info().rss + sum(ch.memory_info().rss for ch in pp.children(recursive=True))
            except Exception:
                pass
            beat = {'t': round(time.time() - start, 1), 'cycle': i, 'mode': mode, 'turnsA': turns_a, 'turnsB': turns_b, 'heap': js_mem['heap'], 'doms': js_mem['doms'], 'rows': js_mem['rows'], 'iframes': js_mem['iframes'], 'rss': rss, 'alive': proc.poll() is None}
            progress.write(json.dumps(beat, ensure_ascii=False) + '\n'); progress.flush()
            if proc.poll() is not None: raise RuntimeError('desktop process exited')
            if i % 5 == 0: report['samples'].append(beat)
            time.sleep(20)
        report['ok'] = True; report['cycles'] = i
    except Exception as e:
        report['errors'].append(str(e))
    finally:
        try: progress.close()
        except Exception: pass
        subprocess.run(['taskkill', '/PID', str(proc.pid), '/T', '/F'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        log.close(); upstream.shutdown(); time.sleep(.5)
        try:
            import psutil
            report['orphans'] = [p.pid for p in psutil.process_iter(['cmdline']) if p.info['cmdline'] and any(str(out) in x for x in p.info['cmdline'])]
        except Exception:
            report['orphans'] = []
        (out / 'report.json').write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding='utf8')
    print(json.dumps({'ok': report.get('ok'), 'cycles': report.get('cycles'), 'errors': report.get('errors'), 'orphans': report.get('orphans')}, ensure_ascii=False))

if __name__ == '__main__':
    main()
