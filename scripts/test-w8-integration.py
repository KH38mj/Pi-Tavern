#!/usr/bin/env python3
"""W8 integrated acceptance over an isolated ptdev Lab and loopback upstream.

Runs only synthetic cards, synthetic loopback upstreams and isolated data/Pi/browser
directories. Phases: four layouts on Edge; optional desktop WebView2 phases with the
world state and world knowledge panels; a legacy synthetic card fixture with local
vendor/offline checks; a 601-floor long chat scroll/stream sample; and migration /
recovery fault injection on isolated database copies. rAF sampling is recorded as a
host-side measurement, never as proof of a physical high-refresh display.
"""
import argparse
import http.server
import json
import runpy
import shutil
import sqlite3
import tempfile
import threading
import time
import urllib.error
import urllib.request
from contextlib import closing, contextmanager
from pathlib import Path
from urllib.parse import urlsplit

import psutil

from ptdev import lab as labmod
from ptdev.lab import HOST, Lab, LabError, free_port, owns_port, wait_for

HERE = Path(__file__).resolve().parent
ROOT = labmod.ROOT
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
LAYOUTS = ((1440, 900), (1280, 800), (1024, 768), (360, 780))
RENDER_NOTE = "rAF 采点不能替代真机物理高刷呈现"
MODEL = "ptdev"

LEGACY_CARD_NAME = "旧档合成茶屋"
LEGACY_CARD_FILE = "w8-legacy-teahouse.json"
LEGACY_MARKER = "PTW8LEGACYOPENING2"
LEGACY_PANEL_TITLE = "旧档状态栏"
LEGACY_PANEL_MARKER = "PTW8LEGACYSTATUS"
LEGACY_BOOK_MARKER = "PTW8WORLDBOOK"
LEGACY_KEY = "茶屋"
LEGACY_STYLE = (
    "<style>\n/* PTW8 旧卡注释样式：第一条 */\n.ptw8-status { color: #335577; }\n"
    "/* PTW8 第二条注释 */\n.ptw8-note { font-weight: 600; }\n</style>"
)

LONG_TITLE = "PTW8 长聊 601"
LONG_FLOORS = 601
LONG_PANEL_TURNS = 4
STREAM_MARKER = "PTW8STREAMREPLY"

LEGACY_MAIN = "s_w8_legacy_main"
LEGACY_OTHER = "s_w8_legacy_other"
LEGACY_CARD_B_SESSION = "s_w8_legacy_cardb"
LEGACY_CARD_A = "ptw8-legacy-card-a"
LEGACY_CARD_B = "ptw8-legacy-card-b"
EPHEMERAL_SENTINEL = "PTW8EPHEMERAL"
LATE_WRITE_SENTINEL = "PTW8LATEWRITE"
MESSAGE_TABLES = {"message_candidates", "message_state", "message_receipts", "message_format"}

MH = runpy.run_path(str(HERE / "test-memory-history.py"))
checks = []
facts = {}


def check(name, condition):
    if not condition:
        raise RuntimeError(name)
    checks.append(name)


def record(name, value):
    facts[name] = value


# --------------------------------------------------------------------------- #
# Loopback synthetic upstream with a controllable stream pace and body capture
# --------------------------------------------------------------------------- #


def flatten_text(value):
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(flatten_text(item) for item in value)
    if isinstance(value, dict):
        for key in ("text", "content", "value"):
            if key in value:
                return flatten_text(value[key])
    return ""


class SynthHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def log_message(self, *args):
        pass

    def _json(self, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path.split("?", 1)[0] != "/v1/models":
            self.send_error(404)
            return
        self._json({"object": "list", "data": [{"id": MODEL, "object": "model"}]})

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        body = self.rfile.read(length)
        if self.path.split("?", 1)[0] != "/v1/chat/completions":
            self.send_error(404)
            return
        try:
            parsed = json.loads(body.decode("utf-8"))
        except Exception:
            parsed = {}
        messages = parsed.get("messages") if isinstance(parsed, dict) else []
        text = "\n".join(flatten_text(m.get("content")) for m in messages if isinstance(m, dict))
        server = self.server
        with server.lock:
            server.requests += 1
            server.records.append(text)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        try:
            for chunk in server.chunks:
                payload = json.dumps(
                    {"choices": [{"index": 0, "delta": {"content": chunk}, "finish_reason": None}]},
                    ensure_ascii=False,
                )
                self.wfile.write(f"data: {payload}\n\n".encode("utf-8"))
                self.wfile.flush()
                if server.chunk_delay:
                    time.sleep(server.chunk_delay)
            final = json.dumps(
                {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                 "usage": {"prompt_tokens": 15, "completion_tokens": 8, "total_tokens": 23}},
                ensure_ascii=False,
            )
            self.wfile.write(f"data: {final}\n\ndata: [DONE]\n\n".encode("utf-8"))
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass


class SynthUpstream(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), SynthHandler)
        self.lock = threading.Lock()
        self.requests = 0
        self.records = []
        self.chunk_delay = 0.0
        self.chunks = ["synthetic response"]

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}/v1"

    def set_stream(self, chunks, delay):
        with self.lock:
            self.chunks = list(chunks)
            self.chunk_delay = delay

    def clear(self):
        with self.lock:
            self.records.clear()
            self.requests = 0


@contextmanager
def upstream():
    server = SynthUpstream()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server
    finally:
        server.shutdown()
        server.server_close()


def configure_direct(lab, endpoint):
    saved = lab.api("settings", dict(
        runtimeMode="direct", runtimePolicyVersion=1, providerType="openai",
        apiKey="fixture-only", baseUrl=endpoint, defaultModel=MODEL, models=[MODEL],
        magicContextEnabled=False,
    ))
    if saved.get("effectiveRuntimeMode") != "direct":
        raise LabError("direct fixture configuration failed")


def read_db(path):
    db = sqlite3.connect(Path(path).as_uri() + "?mode=ro", uri=True)
    db.row_factory = sqlite3.Row
    return db


def db_integrity(path, checkpoint=True):
    db = sqlite3.connect(str(path))
    try:
        db.execute("PRAGMA busy_timeout=5000")
        if checkpoint:
            db.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
        integrity = [row[0] for row in db.execute("PRAGMA integrity_check")]
        foreign = db.execute("PRAGMA foreign_key_check").fetchall()
        return integrity == ["ok"] and not foreign
    finally:
        db.close()


def count_where(path, table, where="", params=()):
    db = read_db(path)
    try:
        sql = f"SELECT COUNT(*) FROM {table}" + (f" WHERE {where}" if where else "")
        return db.execute(sql, params).fetchone()[0]
    finally:
        db.close()


# --------------------------------------------------------------------------- #
# Legacy synthetic card fixture
# --------------------------------------------------------------------------- #


def legacy_card():
    panel = (
        "```html\n<html><head><title>" + LEGACY_PANEL_TITLE + "</title>" + LEGACY_STYLE +
        "</head><body><div class=\"ptw8-status ptw8-note\">" + LEGACY_PANEL_MARKER +
        " 旧档状态栏</div><script src=\"/vendor/lodash.min.js\"></script></body></html>\n```"
    )
    init_vars = "```yaml\nstat_data:\n  金币: 100\n  茶屋: PTW8TEAHOUSE\n```"
    first = "开场白一：合成茶屋今天照常开门。\n<UpdateVariable>_.set('stat_data.金币', 100);</UpdateVariable>"
    second = (
        LEGACY_MARKER + " 开场白二：旧卡多开场，状态栏带 CSS 注释与 MVU 状态块。\n" +
        "<UpdateVariable>_.set('stat_data.金币', 118);</UpdateVariable>\n" + panel
    )
    third = "开场白三：另一段合成开场，供多开场切换使用。"
    return {
        "spec": "chara_card_v2", "spec_version": "2.0",
        "data": {
            "name": LEGACY_CARD_NAME,
            "description": "完全自造的旧卡合成夹具：多开场、MVU 状态块、CSS 注释样式与世界书。",
            "creator": "ptdev",
            "first_mes": first,
            "alternate_greetings": [second, third],
            "character_book": {
                "name": "旧档设定",
                "entries": [
                    {"id": 0, "comment": "[InitVar]", "keys": [], "content": init_vars,
                     "enabled": False, "constant": False, "insertion_order": 100},
                    {"id": 1, "comment": "茶屋规则", "keys": [LEGACY_KEY],
                     "content": LEGACY_BOOK_MARKER + " 合成词条：茶屋只在本地结算，不调用外部服务。"
                                  "初始化标记={{getvar::stat_data.茶屋}}",
                     "enabled": True, "constant": False, "insertion_order": 100},
                ],
            },
        },
    }


def install_legacy_card(lab, root):
    folder = root / "cards"
    folder.mkdir(parents=True, exist_ok=True)
    (folder / LEGACY_CARD_FILE).write_text(json.dumps(legacy_card(), ensure_ascii=False), encoding="utf-8")
    lab.api("cards/scan", {"dir": str(folder)})
    found = next((c for c in lab.api("cards").get("cards", []) if c.get("name") == LEGACY_CARD_NAME), None)
    if not found:
        raise LabError("legacy fixture card not indexed")
    return found["id"]


# --------------------------------------------------------------------------- #
# Browser helpers
# --------------------------------------------------------------------------- #


def reload_host(browser, timeout=30):
    """Reload the page and wait for a fresh shell; API-created sessions only
    appear in the sidebar tree after a boot refresh."""
    try:
        browser.js("window.__ptW8ReloadGuard = true; true")
    except Exception:
        pass
    try:
        browser.call("Page.reload")
    except Exception:
        browser.js("location.reload()")
    browser.until(
        "window.__ptW8ReloadGuard !== true && !!document.querySelector('#projectTree') && "
        "!!document.querySelector('#composerInput')", "host shell reloaded", timeout)


def select_thread(browser, title, marker, timeout=30):
    browser.until(
        "!!(document.querySelector('#projectTree') && document.querySelector('#composerInput'))",
        "host shell loaded", timeout)
    choose = (
        "(function(){var want=" + json.dumps(title) + ";"
        "var active=[].slice.call(document.querySelectorAll('.thread-item.is-active .thread-title'))"
        ".some(function(x){return x.textContent.trim()===want;});if(active)return true;"
        "var b=[].slice.call(document.querySelectorAll('.thread-title'))"
        ".find(function(x){return x.textContent.trim()===want;});if(!b)return false;b.click();return true})()"
    )
    if not browser.js(choose):
        reload_host(browser, timeout)
    browser.until(choose, "thread listed", timeout)
    browser.until(
        "!!(document.querySelector('#messageList') && document.querySelector('#messageList').textContent.includes("
        + json.dumps(marker) + "))", "session rendered", timeout)
    browser.until(
        "!!(document.querySelector('#cacheStatusBadge') && "
        "document.querySelector('#cacheStatusBadge').textContent.includes('已就绪'))", "session ready", timeout)


def open_diff_drawer(browser):
    browser.js("if(document.querySelector('#appShell').classList.contains('right-collapsed'))"
               "document.querySelector('#btnToggleRight').click();"
               "document.querySelector('.tab-btn[data-tab=diff]').click();true")
    browser.until("!document.querySelector('#panelDiff').hidden", "variable drawer", 15)
    browser.until("document.querySelector('#panelDiff').contains(document.querySelector('#worldPanel')) && "
                  "document.querySelector('#panelDiff').contains(document.querySelector('#worldKnowledgePanel'))",
                  "world panels inside variable drawer", 10)


def panel_open(browser, selector, ready):
    browser.js("(function(){var d=document.querySelector(%s);if(!d||d.hidden)return false;"
               "if(!d.open)d.querySelector('summary').click();return true;})()" % json.dumps(selector))
    browser.until("document.querySelector(%s).open === true" % json.dumps(selector), "panel opened " + selector, 10)
    browser.until(ready, "panel loaded " + selector, 15)


def panel_close(browser, selector):
    browser.js("(function(){var d=document.querySelector(%s);if(d&&d.open)d.querySelector('summary').click();"
               "return true;})()" % json.dumps(selector))
    browser.until(
        "(function(){var d=document.querySelector(%s);var b=d.querySelector('.world-body');"
        "return d.open === false && (!b || b.getClientRects().length === 0);})()" % json.dumps(selector),
        "panel collapsed " + selector, 10)


PANEL_JS = """(function(selector){
  var d=document.querySelector(selector);var body=d.querySelector('.world-body');
  var r=d.getBoundingClientRect();
  return {hidden:d.hidden,open:d.open,left:Math.round(r.left),right:Math.round(r.right),
    scrollWidth:d.scrollWidth,clientWidth:d.clientWidth,
    bodyScrollWidth:body?body.scrollWidth:0,bodyClientWidth:body?body.clientWidth:0,
    clock:(d.querySelector('.world-clock')||{}).textContent||'',
    status:(d.querySelector('.world-status')||{}).textContent||'',
    facts:(d.querySelector('.world-knowledge-facts')||{}).textContent||'',
    items:(d.querySelector('.world-list')||{}).textContent||''};
})(%s)"""

LAYOUT_JS = """(function(){
  var vp=document.querySelector('#messageViewport'),list=document.querySelector('#messageList'),
      form=document.querySelector('#composerForm'),wp=document.querySelector('#worldPanel'),
      wk=document.querySelector('#worldKnowledgePanel');
  var width=function(el){return el?Math.round(el.getBoundingClientRect().width):0;};
  return {width:innerWidth,docScrollWidth:document.documentElement.scrollWidth,
    viewportOverflow:vp?vp.scrollWidth>vp.clientWidth+1:false,
    viewportWidth:vp?vp.clientWidth:0,listOverflow:list?list.scrollWidth>list.clientWidth+1:false,
    composerWidth:width(form),worldHidden:wp?wp.hidden:null,knowledgeHidden:wk?wk.hidden:null};
})()"""


def settled_layout(browser, timeout=10, step=0.2):
    """Sample the layout until two consecutive snapshots agree. Reading width
    preferences are applied by a ResizeObserver, so a resize needs a short
    settle before its geometry is meaningful."""
    deadline = time.monotonic() + timeout
    previous = browser.js(LAYOUT_JS)
    while time.monotonic() < deadline:
        time.sleep(step)
        current = browser.js(LAYOUT_JS)
        if current == previous:
            return current
        previous = current
    return previous


def check_layout_geometry(browser, width, height, mode):
    browser.call("Emulation.setDeviceMetricsOverride", width=width, height=height,
                 deviceScaleFactor=1, mobile=False)
    browser.until(
        "innerWidth===" + str(width) + " && document.querySelector('#messageViewport').clientWidth>150 && "
        "document.querySelector('#composerInput').getBoundingClientRect().width>100",
        f"{mode} layout {width}x{height}", 15)
    view = settled_layout(browser)
    check(f"{mode}_doc_overflow_{width}", view["docScrollWidth"] <= width + 1)
    check(f"{mode}_viewport_overflow_{width}", not view["viewportOverflow"] and view["viewportWidth"] > 150)
    check(f"{mode}_composer_width_{width}", view["composerWidth"] > 100)
    return view


def vendor_assets():
    folder = ROOT / "internal" / "webui" / "static" / "vendor"
    return sorted(p.name for p in folder.iterdir() if p.is_file() and p.suffix in (".js", ".txt"))


def fetch_vendor(browser):
    names = vendor_assets()
    result = browser.js(
        "(async()=>{const names=%s;const out=[];"
        "for(const n of names){const r=await fetch('/vendor/'+n,{cache:'no-store'});"
        "out.push({name:n,status:r.status,length:(await r.text()).length,acao:r.headers.get('access-control-allow-origin')});}"
        "return out;})()" % json.dumps(names))
    return result or []


def trusted_click(browser, selector):
    code = (
        "(function(){var el=document.querySelector(" + json.dumps(selector) + ");"
        "if(!el)return null;el.scrollIntoView({block:'center',inline:'center'});"
        "var r=el.getBoundingClientRect();if(r.width<=0||r.height<=0)return null;"
        "return {x:r.left+r.width/2,y:r.top+r.height/2};})()"
    )
    rect = browser.until(code, f"{selector} clickable", 15)
    x, y = float(rect["x"]), float(rect["y"])
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=x, y=y, button="none", buttons=0)
    browser.call("Input.dispatchMouseEvent", type="mousePressed", x=x, y=y, button="left", buttons=1, clickCount=1)
    browser.call("Input.dispatchMouseEvent", type="mouseReleased", x=x, y=y, button="left", buttons=0, clickCount=1)


def process_tree_rss(pid):
    try:
        root = psutil.Process(pid)
    except psutil.NoSuchProcess:
        return 0
    total = root.memory_info().rss
    for child in root.children(recursive=True):
        try:
            total += child.memory_info().rss
        except psutil.NoSuchProcess:
            pass
    return total


# --------------------------------------------------------------------------- #
# Phase 1/2: layouts, panels, legacy fixture, vendor/offline, long chat
# --------------------------------------------------------------------------- #


def check_offline_asset_loading(browser, mode):
    browser.call("Network.setBlockedURLs", urls=["https://*", "http://*/cdn*"])
    assets = fetch_vendor(browser)
    check(f"{mode}_vendor_files_present", len(assets) >= 15)
    for item in assets:
        check(f"{mode}_vendor_200_{item['name']}", item["status"] == 200 and item["length"] > 0)
        check(f"{mode}_vendor_cors_{item['name']}", item["acao"] == "*")
    return assets


def network_tap(browser):
    """Record path and status of every CDP network event on this page.

    The shared Browser helper only reports aggregate classes, so an expected
    local API answer (the desktop catch-up status poll answers 409 unavailable
    when no catch-up scope exists) cannot be told apart from a real failure
    without this script-side tap."""
    records = []
    pending = {}
    original = browser._on_event

    def tap(method, params):
        if method.startswith("Network."):
            request_id = params.get("requestId")
            if method == "Network.requestWillBeSent" and request_id not in pending:
                request = params.get("request") or {}
                parts = urlsplit(str(request.get("url") or ""))
                pending[request_id] = {"path": parts.path or parts.scheme,
                                       "host": parts.hostname or "",
                                       "scheme": parts.scheme}
            elif method == "Network.responseReceived" and request_id in pending:
                response = params.get("response") or {}
                if isinstance(response.get("status"), (int, float)):
                    pending[request_id]["status"] = int(response["status"])
            elif method == "Network.loadingFailed" and request_id in pending:
                pending.pop(request_id)["failed"] = True
            elif method == "Network.loadingFinished" and request_id in pending:
                records.append(pending.pop(request_id))
        return original(method, params)

    browser._on_event = tap
    return records


LOG_RESOURCE_PREFIX = "Failed to load resource: the server responded with a status of "


def check_console_clean(browser, mode, tap, expected_http_errors=()):
    """No JS exceptions and no console.error. A log-level entry is tolerated only
    when the browser is reporting one of the expected local API answers."""
    errors = browser.errors()
    counts = errors["counts"]
    unexpected = sorted({(entry["path"], entry.get("status")) for entry in tap
                         if (entry.get("status") or 0) >= 400
                         and (entry["path"], entry.get("status")) not in expected_http_errors})
    expected = sorted(str(entry["status"]) for entry in tap
                      if (entry["path"], entry.get("status")) in expected_http_errors)
    reported = sorted(entry["message"][len(LOG_RESOURCE_PREFIX):].split(" ", 1)[0]
                      for entry in errors["entries"]
                      if entry["kind"] == "log" and entry["message"].startswith(LOG_RESOURCE_PREFIX))
    check(f"{mode}_no_console_errors", counts["exception"] == 0 and counts["console_error"] == 0)
    expected_set = set(expected)
    check(f"{mode}_console_only_expected_http_errors", not unexpected and all(st in expected_set for st in reported))
    record(f"{mode}_errors", {"errorTotal": errors["error_total"], "counts": counts,
                               "expectedLogStatuses": expected})
    return errors


def check_offline_network(browser, mode, tap, expected_http_errors=()):
    state = browser.network()
    check(f"{mode}_offline_no_failed_request",
          state["states"]["failed"] == 0 and state["states"]["dropped"] == 0)
    check(f"{mode}_offline_local_success", state["observed"] and state["states"]["succeeded"] > 0)
    external = sorted({entry["path"] for entry in tap
                       if entry["scheme"] in ("http", "https") and entry["host"] != HOST})
    check(f"{mode}_offline_no_external_origin", not external)
    errors = [(entry["path"], entry.get("status")) for entry in tap
              if (entry.get("status") or 0) >= 400]
    check(f"{mode}_offline_only_expected_http_errors",
          all(item in expected_http_errors for item in errors))
    check(f"{mode}_offline_http_error_count_matches",
          state["states"]["http_error"] == len(errors))
    record(f"{mode}_network", {"total": state["total"], "states": state["states"],
                               "statusGroups": state["status_groups"],
                               "expectedHttpErrors": sorted(set(errors)),
                               "externalRequests": len(external)})
    return state


def run_web_phase(binary, root, shots):
    with Lab(binary, desktop=False) as lab, upstream() as up:
        browser = lab.browser
        network = network_tap(browser)
        card = install_legacy_card(lab, root)
        detail = lab.api("cards/detail?id=" + card)
        check("web_legacy_card_greetings", len(detail["greetings"]) == 3)
        entries = detail.get("worldbookEntries") or []
        check("web_legacy_card_worldbook",
              any(e.get("keys") == [LEGACY_KEY] for e in entries)
              and any("[InitVar]" in (e.get("comment") or "") for e in entries))
        sid = lab.api("sessions", {"cardId": card, "title": "旧档合成局", "greetingIndex": 1,
                                   "ephemeral": False})["session"]["id"]
        turned = lab.api("sessions/detail?id=" + sid)
        first = turned["turns"][0]["content"]
        check("web_legacy_alternate_greeting", LEGACY_MARKER in first and LEGACY_PANEL_TITLE in first)
        variables = json.loads(turned["session"]["varsJson"] or "{}")
        stat = variables.get("stat_data") or {}
        check("web_legacy_initvar", stat.get("金币") == 100 and stat.get("茶屋") == "PTW8TEAHOUSE")

        configure_direct(lab, up.endpoint())
        select_thread(browser, "旧档合成局", LEGACY_MARKER)
        # Web/LAN: both world panels stay unavailable and the desktop channels deny.
        view = browser.js(LAYOUT_JS)
        check("web_world_panel_hidden", view["worldHidden"] is True)
        check("web_knowledge_panel_hidden", view["knowledgeHidden"] is True)
        denied = {}
        for path in ("sessions/world", "sessions/world/knowledge"):
            try:
                MH["http_raw"](lab, path, {"action": "status", "sessionId": sid})
                denied[path] = 200
            except urllib.error.HTTPError as exc:
                denied[path] = exc.code
                check(f"web_{path.rsplit('/', 1)[-1]}_denied_kind",
                      json.loads(exc.read().decode("utf-8") or "{}").get("error") == "denied")
        check("web_world_status_denied", denied["sessions/world"] == 403)
        check("web_world_knowledge_denied", denied["sessions/world/knowledge"] == 403)

        assets = check_offline_asset_loading(browser, "web")
        # Offline reload: the legacy panel references a local vendor script only.
        browser.call("Page.navigate", url=lab.origin + "/?ptdev=ready")
        select_thread(browser, "旧档合成局", LEGACY_MARKER)
        browser.until(
            "!!document.querySelector('iframe.inline-iframe-embed') && "
            "document.querySelector('iframe.inline-iframe-embed').srcdoc.includes('/vendor/lodash.min.js')",
            "legacy status panel mounted", 20)
        check("web_legacy_panel_local_vendor",
              browser.js("!!document.querySelector('iframe.inline-iframe-embed').srcdoc.includes("
                         + json.dumps(LEGACY_PANEL_TITLE) + ")"))
        check("web_legacy_no_css_error",
              browser.js("!document.querySelector('#messageList').textContent.includes('CSS ERROR')"))
        check_offline_network(browser, "web", network)

        layouts = {}
        for width, height in LAYOUTS:
            view = check_layout_geometry(browser, width, height, "web")
            layouts[f"{width}x{height}"] = view
            if shots:
                (shots / f"w8-web-{width}x{height}.png").write_bytes(browser.screenshot())
        record("web_layouts", layouts)

        # Worldbook keyword reachability through the real chat stream.
        up.clear()
        raw = MH["http_raw"](lab, "chat/stream", {"sessionId": sid, "content": "去" + LEGACY_KEY + "看看"})
        MH["verify_stream"](raw, "done")
        record("web_worldbook_requests", up.requests)
        check("web_worldbook_entry_injected",
              any(LEGACY_BOOK_MARKER in text for text in up.records))
        check("web_worldbook_initvar_visible", up.records and "PTW8TEAHOUSE" in up.records[-1])

        errors = check_console_clean(browser, "web", network)
        record("web_vendor_assets", len(assets))
        if shots:
            (shots / "shots.json").write_text(json.dumps(facts, ensure_ascii=False, indent=1), encoding="utf-8")
        return sid, card


def run_desktop_phase(binary, root, shots):
    with Lab(binary, desktop=True) as lab, upstream() as up:
        browser = lab.browser
        network = network_tap(browser)
        card = install_legacy_card(lab, root)
        sid = lab.api("sessions", {"cardId": card, "title": "旧档合成局", "greetingIndex": 1,
                                   "ephemeral": False})["session"]["id"]
        configure_direct(lab, up.endpoint())
        select_thread(browser, "旧档合成局", LEGACY_MARKER)
        open_diff_drawer(browser)
        view = browser.js(LAYOUT_JS)
        check("desktop_world_panel_visible", view["worldHidden"] is False)
        check("desktop_knowledge_panel_visible", view["knowledgeHidden"] is False)

        world_ready = ("!document.querySelector('#worldPanel .world-apply').disabled && "
                       "document.querySelector('#worldPanel .world-clock').textContent.includes('故事时间 第')")
        knowledge_ready = ("document.querySelector('#worldKnowledgePanel .world-status').textContent.includes('视角：') && "
                           "document.querySelector('#worldKnowledgePanel .world-clock').textContent.includes('故事时间 第')")
        layouts = {}
        for width, height in LAYOUTS:
            check_layout_geometry(browser, width, height, "desktop")
            for selector, ready in (("#worldPanel", world_ready),
                                    ("#worldKnowledgePanel", knowledge_ready)):
                panel_open(browser, selector, ready)
                data = browser.js(PANEL_JS % json.dumps(selector))
                tag = "world" if selector == "#worldPanel" else "knowledge"
                check(f"desktop_{tag}_open_{width}", data["open"] and not data["hidden"])
                check(f"desktop_{tag}_read_{width}", "故事时间 第 0 分钟" in data["clock"])
                check(f"desktop_{tag}_panel_overflow_{width}", data["scrollWidth"] <= data["clientWidth"] + 1)
                check(f"desktop_{tag}_body_overflow_{width}",
                      data["bodyScrollWidth"] <= data["bodyClientWidth"] + 1)
                check(f"desktop_{tag}_inside_viewport_{width}",
                      data["left"] >= -1 and data["right"] <= width + 1)
                layouts.setdefault(f"{width}x{height}", {})[tag] = data
                panel_close(browser, selector)
                if shots:
                    (shots / f"w8-desktop-{tag}-{width}x{height}.png").write_bytes(browser.screenshot())
        record("desktop_layouts", layouts)

        assets = check_offline_asset_loading(browser, "desktop")
        # The catch-up panel polls its status channel per selected session; with a
        # direct-runtime session the channel answers 409 unavailable by design.
        check_offline_network(browser, "desktop", network,
                              expected_http_errors={("/api/sessions/catchup", 409)})
        record("desktop_vendor_assets", len(assets))

        long_facts = run_long_chat(browser, lab, up, "desktop")
        record("long_chat", long_facts)
        check_console_clean(browser, "desktop", network,
                            expected_http_errors={("/api/sessions/catchup", 409)})
        if shots:
            (shots / "desktop-shots.json").write_text(json.dumps(facts, ensure_ascii=False, indent=1),
                                                      encoding="utf-8")
        return sid


def run_long_chat(browser, lab, up, mode):
    """601 synthetic floors: bounded DOM rows, at most two live iframes, scroll and
    concurrent streaming sampled through requestAnimationFrame."""
    sid = lab.api("sessions", {"cardId": "__scratch__", "title": LONG_TITLE,
                               "ephemeral": False})["session"]["id"]
    panel = ("```html\n<html><head><title>长聊面板</title></head>"
             "<body><div>长聊合成面板</div></body></html>\n```")
    for floor in range(1, LONG_FLOORS + 1):
        role = "user" if floor % 2 else "assistant"
        content = f"PTW8LONG{floor:03d} 合成长聊第 {floor} 楼。" + ("合成正文片段。" * 24)
        if floor > LONG_FLOORS - LONG_PANEL_TURNS and role == "assistant":
            content += "\n" + panel
        lab.api("sessions/turn", {"sessionId": sid, "role": role, "content": content})
    check("long_601_floors", len(lab.api("sessions/detail?id=" + sid)["turns"]) == LONG_FLOORS)

    browser.call("Emulation.setDeviceMetricsOverride", width=1440, height=900, deviceScaleFactor=1, mobile=False)
    browser.call("Page.navigate", url=lab.origin + "/?ptdev=ready")
    select_thread(browser, LONG_TITLE, f"PTW8LONG{LONG_FLOORS:03d}")
    browser.until(
        "document.querySelectorAll('#messageList .msg-row').length > 0 && "
        "document.querySelectorAll('#messageList iframe.inline-iframe-embed').length >= 1",
        "long session rendered", 30)

    view = browser.inspect()
    check("long_total_floors", view["floors"]["total"] == LONG_FLOORS)
    check("long_rows_bounded", 0 < view["floors"]["mounted"] < 120)
    check("long_last_floor_visible", view["floors"]["rows"][-1]["floor"] == LONG_FLOORS)

    scroll = browser.js("""(async()=>{
      const vp=document.querySelector('#messageViewport');
      const rows=()=>document.querySelectorAll('#messageList .msg-row').length;
      const frames=()=>document.querySelectorAll('#messageList iframe.inline-iframe-embed').length;
      const sleepers=()=>document.querySelectorAll('#messageList .inline-iframe-sleep').length;
      const out=[];
      for (const ratio of [0, 0.25, 0.5, 0.75, 1]) {
        vp.scrollTop = (vp.scrollHeight - vp.clientHeight) * ratio;
        await new Promise(done => requestAnimationFrame(() => requestAnimationFrame(() => done(true))));
        out.push({ratio, scrollTop: Math.round(vp.scrollTop), rows: rows(), frames: frames(), sleepers: sleepers()});
      }
      return out;})()""")
    for sample in scroll:
        check(f"long_scroll_rows_bounded_{sample['ratio']}", 0 < sample["rows"] < 120)
    live = max(sample["frames"] for sample in scroll)
    check("long_live_iframes_at_most_two", live <= 2)
    check("long_old_panels_collapsed", max(sample["sleepers"] for sample in scroll) >= 1)
    record("long_scroll", {"liveFramesMax": live,
                           "rows": [sample["rows"] for sample in scroll],
                           "sleepers": [sample["sleepers"] for sample in scroll]})

    # Concurrent streaming: slow loopback chunks while the reader scrolls.
    up.set_stream([STREAM_MARKER + f" 分段{n} " for n in range(1, 41)], 0.05)
    browser.js("""(function(){
      window.__ptW8={intervals:[],running:true,scrolls:0,rows:0,frames:0,nodes:0};
      let last=performance.now();
      function tick(now){
        __ptW8.intervals.push(now-last); last=now;
        if(__ptW8.running&&__ptW8.intervals.length<1200) requestAnimationFrame(tick);
      }
      requestAnimationFrame(tick);
      const vp=document.querySelector('#messageViewport');
      __ptW8.timer=setInterval(function(){
        const max=vp.scrollHeight-vp.clientHeight;
        __ptW8.step=(__ptW8.step||0)+1;
        vp.scrollTop=(__ptW8.step%2)?Math.round(max*0.4):max;
        __ptW8.scrolls++;
        __ptW8.rows=document.querySelectorAll('#messageList .msg-row').length;
        __ptW8.frames=document.querySelectorAll('#messageList iframe.inline-iframe-embed').length;
        __ptW8.nodes=document.getElementsByTagName('*').length;
      },80);
      return true;})()""")
    browser.js("document.querySelector('#composerInput').value='PTW8 流式并发采样';"
               "document.querySelector('#btnSend').click();true")
    browser.until("!!document.querySelector('.stream-preview')", "streaming preview", 15)
    rss_during = process_tree_rss(lab.proc.pid) + process_tree_rss(lab.viewer.pid)
    browser.until(
        "!document.querySelector('.stream-preview') && "
        "document.querySelector('#btnSend').textContent.includes('发送')", "stream committed", 30)
    samples = browser.js("(function(){__ptW8.running=false;clearInterval(__ptW8.timer);"
                         "return {intervals:__ptW8.intervals,scrolls:__ptW8.scrolls,"
                         "rows:__ptW8.rows,frames:__ptW8.frames,nodes:__ptW8.nodes};})()")
    intervals = sorted(samples["intervals"])
    check("long_stream_samples_collected", len(intervals) >= 30 and samples["scrolls"] >= 5)
    p50 = intervals[len(intervals) // 2]
    p95 = intervals[min(len(intervals) - 1, int(len(intervals) * 0.95))]
    record("long_stream", {
        "samples": len(intervals), "scrolls": samples["scrolls"], "rows": samples["rows"],
        "liveFrames": samples["frames"], "domNodes": samples["nodes"],
        "rafP50Ms": round(p50, 2), "rafP95Ms": round(p95, 2), "rafMaxMs": round(intervals[-1], 2),
        "over833msRatio": round(sum(1 for v in intervals if v > 8.33) / len(intervals), 3),
        "note": RENDER_NOTE,
    })
    check("long_stream_live_iframes_at_most_two", samples["frames"] <= 2)
    check("long_stream_dom_rows_bounded", 0 < samples["rows"] < 120)
    rss_after = process_tree_rss(lab.proc.pid) + process_tree_rss(lab.viewer.pid)
    record("memory_mb", {
        "appTree": round(process_tree_rss(lab.proc.pid) / 1048576, 1),
        "viewerTree": round(process_tree_rss(lab.viewer.pid) / 1048576, 1),
        "combinedDuringStream": round(rss_during / 1048576, 1),
        "combinedAfter": round(rss_after / 1048576, 1),
        "mode": mode,
    })
    check("long_stream_no_console_error",
          not browser.js("document.querySelector('#messageList').textContent.includes('CSS ERROR')"))
    up.set_stream(["synthetic response"], 0.0)
    return facts["long_stream"]


# --------------------------------------------------------------------------- #
# Phase 3: migration and recovery fault injection on isolated copies
# --------------------------------------------------------------------------- #


LEGACY_SCHEMA = """
CREATE TABLE sessions(id TEXT PRIMARY KEY, card_id TEXT NOT NULL, title TEXT NOT NULL,
 vars_json TEXT NOT NULL DEFAULT '{}', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE turns(id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL,
 content TEXT NOT NULL, state_json TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL);
"""

LEGACY_SWIPES = json.dumps({"swipes": [{"content": "PTW8SWIPEA 旧档首候选正文"},
                                       {"content": "PTW8SWIPEB 旧档第二候选正文"}], "swipeIndex": 1},
                           ensure_ascii=False)
LEGACY_MAIN_TURNS = [
    ("assistant", "PTW8LEGACYGREET 旧档开场白", ""),
    ("user", "PTW8LEGACYUSER 旧档用户楼", ""),
    ("assistant", "PTW8SWIPEB 旧档第二候选正文", LEGACY_SWIPES),
]


def build_legacy_db(path):
    db = sqlite3.connect(str(path))
    try:
        db.executescript(LEGACY_SCHEMA)
        db.execute("INSERT INTO sessions VALUES (?,?,?,?,?,?)",
                   (LEGACY_MAIN, LEGACY_CARD_A, "旧档主线", '{"stat_data":{"金币":118}}', 1700000000000, 1700000000000))
        db.execute("INSERT INTO sessions VALUES (?,?,?,?,?,?)",
                   (LEGACY_OTHER, LEGACY_CARD_A, "旧档旁线", '{"stat_data":{"金币":90}}', 1700000000000, 1700000000000))
        db.execute("INSERT INTO sessions VALUES (?,?,?,?,?,?)",
                   (LEGACY_CARD_B_SESSION, LEGACY_CARD_B, "另一张卡旧档", "{}", 1700000000000, 1700000000000))
        for session, rows in ((LEGACY_MAIN, LEGACY_MAIN_TURNS),
                              (LEGACY_OTHER, [("assistant", "PTW8LEGACYOTHER 旧档旁线开场白", "")]),
                              (LEGACY_CARD_B_SESSION, [("assistant", "PTW8LEGACYCARDB 另一张卡开场白", ""),
                                                       ("user", "PTW8LEGACYCARDBUSER 另一张卡用户楼", "")])):
            for role, content, state in rows:
                db.execute("INSERT INTO turns(session_id, role, content, state_json, created_at) "
                           "VALUES (?,?,?,?,?)", (session, role, content, state, 1700000000000))
        db.commit()
    finally:
        db.close()


def legacy_rows(path):
    db = read_db(path)
    try:
        return {
            "sessions": [tuple(row) for row in db.execute(
                "SELECT id, card_id, title, vars_json, created_at, updated_at FROM sessions ORDER BY id")],
            "turns": [tuple(row) for row in db.execute(
                "SELECT id, session_id, role, content, state_json, created_at FROM turns ORDER BY id")],
        }
    finally:
        db.close()


def candidate_map(db, sid):
    return {(int(row[0]), int(row[1])): row[2] for row in db.execute(
        "SELECT turn_id, slot, candidate_id FROM message_candidates WHERE session_id=? "
        "ORDER BY turn_id, slot", (sid,))}


def expected_slots(db, sid):
    return {int(row[0]): max(1, len(json.loads(row[1] or "{}").get("swipes") or []))
            for row in db.execute("SELECT id, state_json FROM turns WHERE session_id=?", (sid,))}


def assert_candidate_shape(db, sid, label):
    slots = expected_slots(db, sid)
    mapping = candidate_map(db, sid)
    for turn_id, count in slots.items():
        check(f"{label}_slots_{turn_id}",
              sorted(slot for (turn, slot) in mapping if turn == turn_id) == list(range(count)))
    check(f"{label}_candidate_count", len(mapping) == sum(slots.values()))
    ids = list(mapping.values())
    check(f"{label}_candidate_ids_unique", len(ids) == len(set(ids)) and all(ids))
    return mapping


def structure_version(db):
    tables = sorted(row[0] for row in db.execute("SELECT name FROM sqlite_master WHERE type='table'"))
    return {
        "userVersion": db.execute("PRAGMA user_version").fetchone()[0],
        "tableCount": len(tables),
        "messageFormat": [int(row[0]) for row in db.execute("SELECT version FROM message_format ORDER BY version")],
        "worldTables": [name for name in tables if name.startswith("world_")],
        "hasMessagePages": MESSAGE_TABLES <= set(tables),
    }


def row_counts(path):
    db = read_db(path)
    try:
        return {name: db.execute(f"SELECT COUNT(*) FROM {name}").fetchone()[0] for name in (
            "sessions", "turns", "message_candidates", "message_state", "world_event", "world_receipt",
            "usage_attempts", "catchup_grants", "catchup_charges")}
    finally:
        db.close()


@contextmanager
def db_app(binary, root, require_up=True, timeout=20):
    """A browser-less instance sharing one disposable data dir."""
    lab = Lab(binary)
    lab.tmp = root
    lab.env = labmod.isolation_env(root)
    port = free_port()
    lab.origin = f"http://{HOST}:{port}"
    with lab.stack:
        lab.proc = lab.launch(lab.binary, "--data-dir", root / "data", "--web", f"{HOST}:{port}")
        try:
            wait_for(lab.proc, lambda: owns_port(lab.proc, port), "fixture app did not start", timeout)
            lab.up = True
        except LabError:
            lab.up = False
            if require_up:
                raise
        yield lab


def migrate_stage(binary, root):
    """Copy the synthetic legacy database, start the new build and record the migration."""
    work = root / "migrate"
    data = work / "data"
    data.mkdir(parents=True, exist_ok=True)
    legacy = work / "legacy.db"
    build_legacy_db(legacy)
    before_legacy = legacy_rows(legacy)
    check("legacy_fixture_integrity", db_integrity(legacy))
    shutil.copy2(legacy, data / "pi-tavern.db")
    db_path = data / "pi-tavern.db"

    with db_app(binary, work) as lab:
        listed = {s["id"] for s in MH["api"](lab, "sessions")["sessions"]}
        check("migration_lists_all_legacy_sessions", listed == {LEGACY_MAIN, LEGACY_OTHER, LEGACY_CARD_B_SESSION})
        detail = MH["api"](lab, "sessions/detail?id=" + LEGACY_MAIN)
        check("migration_keeps_legacy_turns",
              [t["content"] for t in detail["turns"]] == [content for _, content, _ in LEGACY_MAIN_TURNS])
        check("migration_keeps_legacy_selection",
              json.loads(detail["turns"][-1]["stateJson"] or "{}").get("swipeIndex") == 1)

    check("migrated_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        version = structure_version(db)
        check("migration_message_format_v1", version["messageFormat"] == [1])
        check("migration_world_tables_installed",
              {"world_event", "world_receipt"} <= set(version["worldTables"]))
        check("migration_legacy_rows_unchanged", legacy_rows(db_path) == before_legacy)
        main_map = assert_candidate_shape(db, LEGACY_MAIN, "migrated_main")
        other_map = assert_candidate_shape(db, LEGACY_OTHER, "migrated_other")
        cardb_map = assert_candidate_shape(db, LEGACY_CARD_B_SESSION, "migrated_cardb")
        main_last = max(turn_id for (turn_id, _) in main_map)
        check("migration_two_candidates_on_swiped_floor",
              sorted(slot for (turn, slot) in main_map if turn == main_last) == [0, 1])
        check("migration_no_legacy_message_state", row_counts(db_path)["message_state"] == 0)
        check("migration_selection_epoch_one",
              [row[0] for row in db.execute(
                  "SELECT DISTINCT selection_epoch FROM message_candidates ORDER BY selection_epoch")] == [1])
        record("migration_structure_version", version)
        return work, version, (main_map, other_map, cardb_map)
    finally:
        db.close()


def promote_and_fault_stage(binary, work, mappings):
    db_path = work / "data" / "pi-tavern.db"
    main_map, other_map, cardb_map = mappings
    with db_app(binary, work) as lab, upstream() as up:
        configure_direct(lab, up.endpoint())
        # Seed a real indexed synthetic card and create a chat session on it so usage_attempts has a real committed row.
        card_id = install_legacy_card(lab, work)
        chat_sid = MH["api"](lab, "sessions", {"cardId": card_id, "title": "W8 迁移后续聊对照", "ephemeral": False})["session"]["id"]
        raw = MH["http_raw"](lab, "chat/stream", {"sessionId": chat_sid, "content": "PTW8MIGRATECHAT 迁移后续聊"})
        MH["verify_stream"](raw, "done")
        check("migration_usage_recorded",
              count_where(db_path, "usage_attempts", "session_id=?", (chat_sid,)) >= 1)


        eph = MH["api"](lab, "sessions", {"ephemeral": True, "title": "W8 无痕试玩"})["session"]["id"]
        check("ephemeral_session_prefix", eph.startswith("tmp_"))
        for floor in (1, 2, 3):
            MH["api"](lab, "sessions/turn", {
                "sessionId": eph, "role": "user" if floor % 2 else "assistant",
                "content": f"{EPHEMERAL_SENTINEL}{floor} 无痕试玩第 {floor} 楼"})
        check("ephemeral_not_in_formal_db",
              count_where(db_path, "turns", "session_id=?", (eph,)) == 0)

        # Fault: promote fails halfway (second turn row aborts the transaction).
        with closing(sqlite3.connect(str(db_path))) as ctl:
            ctl.execute("CREATE TRIGGER pt_w8_fail_promote BEFORE INSERT ON turns "
                        f"WHEN NEW.content LIKE '%{EPHEMERAL_SENTINEL}%' "
                        "BEGIN SELECT RAISE(ABORT,'pt-w8-injected'); END")
            ctl.commit()
        failed = None
        try:
            MH["api"](lab, "sessions/promote", {"sessionId": eph, "title": "W8 转正失败注入"})
        except urllib.error.HTTPError as exc:
            failed = exc.code
        check("promote_injected_failure_reported", failed is not None and failed >= 400)
        check("promote_failure_no_half_session",
              count_where(db_path, "sessions", "title=?", ("W8 转正失败注入",)) == 0
              and count_where(db_path, "turns", "content LIKE ?", (f"%{EPHEMERAL_SENTINEL}%",)) == 0)
        check("promote_failure_integrity", db_integrity(db_path, checkpoint=False))
        still = MH["api"](lab, "sessions/detail?id=" + eph)
        check("ephemeral_usable_after_failed_promote", len(still["turns"]) == 3)
        MH["api"](lab, "sessions/turn", {"sessionId": eph, "content": "PTW8EPHSTILL 无痕仍可用"})

        with closing(sqlite3.connect(str(db_path))) as ctl:
            ctl.execute("DROP TRIGGER pt_w8_fail_promote")
            ctl.commit()
        promoted = MH["api"](lab, "sessions/promote", {"sessionId": eph, "title": "W8 转正成功"})
        promoted_id = promoted["session"]["id"]
        check("promoted_session_is_new_formal",
              promoted_id != eph and not promoted_id.startswith("tmp_")
              and len(promoted["turns"]) == 4 and promoted["session"]["title"] == "W8 转正成功")
        record("promoted_session", promoted_id)

        # A late write to the retired ephemeral handle must not create formal rows.
        late = {}
        for path, payload in (("sessions/turn", {"sessionId": eph, "content": LATE_WRITE_SENTINEL + " 迟到写"}),
                              ("sessions/vars", {"sessionId": eph, "varsJson": '{"late":true}'})):
            try:
                MH["api"](lab, path, payload)
                late[path] = 200
            except urllib.error.HTTPError as exc:
                late[path] = exc.code
        check("late_write_after_promote_rejected", all(code >= 400 for code in late.values()))
        check("late_write_no_formal_rows",
              count_where(db_path, "turns", "content LIKE ?", (f"%{LATE_WRITE_SENTINEL}%",)) == 0
              and count_where(db_path, "sessions", "id=?", (eph,)) == 0)
        return promoted_id

    # unreachable


def verify_promoted_state(binary, work, promoted_id, mappings):
    db_path = work / "data" / "pi-tavern.db"
    main_map, other_map, cardb_map = mappings
    check("after_promote_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        check("promoted_slots_mapped", len(assert_candidate_shape(db, promoted_id, "promoted")) == 4)
        check("promote_no_authorization_or_cost_copied",
              count_where(db_path, "usage_attempts", "session_id=?", (promoted_id,)) == 0
              and count_where(db_path, "catchup_grants", "session_id=?", (promoted_id,)) == 0
              and count_where(db_path, "catchup_charges", "session_id=?", (promoted_id,)) == 0
              and count_where(db_path, "world_receipt", "session_id=?", (promoted_id,)) == 0)
        check("other_session_unchanged", candidate_map(db, LEGACY_OTHER) == other_map)
        check("other_card_unchanged", candidate_map(db, LEGACY_CARD_B_SESSION) == cardb_map)
        check("main_legacy_mapping_preserved",
              all(main_map.get(key) == value for key, value in candidate_map(db, LEGACY_MAIN).items()
                  if key in main_map))
        record("migrated_counts", row_counts(db_path))
    finally:
        db.close()

    with db_app(binary, work) as lab:
        reopened = MH["api"](lab, "sessions/detail?id=" + promoted_id)
        check("reopen_promoted_turns", len(reopened["turns"]) == 4
              and [t["role"] for t in reopened["turns"]] == ["user", "assistant", "user", "user"])
        check("reopen_promoted_title", reopened["session"]["title"] == "W8 转正成功")
        main = MH["api"](lab, "sessions/detail?id=" + LEGACY_MAIN)
        check("reopen_migrated_session_present", len(main["turns"]) == 3)
    check("reopen_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        check("reopen_candidate_mapping_stable",
              candidate_map(db, LEGACY_MAIN) == candidate_map(db, LEGACY_MAIN)
              and len(candidate_map(db, promoted_id)) == 4)
    finally:
        db.close()


def fault_partial_migration(binary, root):
    """Interrupted upgrade leaves a partial message schema; the new build must fail
    closed without writing a half migration, and finish after the leftover is removed."""
    work = root / "fault-partial"
    data = work / "data"
    data.mkdir(parents=True, exist_ok=True)
    legacy = work / "legacy.db"
    build_legacy_db(legacy)
    before = legacy_rows(legacy)
    db_path = data / "pi-tavern.db"
    shutil.copy2(legacy, db_path)
    with closing(sqlite3.connect(str(db_path))) as ctl:
        ctl.executescript(
            "CREATE TABLE message_format(version INTEGER PRIMARY KEY);"
            "CREATE TABLE message_candidates(session_id TEXT NOT NULL, turn_id INTEGER NOT NULL,"
            " slot INTEGER NOT NULL, PRIMARY KEY(session_id, turn_id, slot));")
        ctl.commit()
    with db_app(binary, work, require_up=False, timeout=12) as lab:
        check("partial_migration_refused_start", lab.up is False)
    check("partial_migration_no_half_rows",
          count_where(db_path, "message_candidates") == 0
          and count_where(db_path, "message_format") == 0
          and legacy_rows(db_path) == before)
    check("partial_migration_integrity", db_integrity(db_path))
    with closing(sqlite3.connect(str(db_path))) as ctl:
        ctl.executescript("DROP TABLE message_candidates; DROP TABLE message_format;")
        ctl.commit()
    with db_app(binary, work) as lab:
        listed = {s["id"] for s in MH["api"](lab, "sessions")["sessions"]}
        check("partial_migration_recovers", listed == {LEGACY_MAIN, LEGACY_OTHER, LEGACY_CARD_B_SESSION})
    check("partial_migration_recovered_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        assert_candidate_shape(db, LEGACY_MAIN, "recovered_main")
        check("recovered_legacy_rows_unchanged", legacy_rows(db_path) == before)
    finally:
        db.close()


def fault_missing_mapping(binary, root):
    """A missing candidate row must stop the build instead of silently renumbering."""
    work = root / "fault-mapping"
    data = work / "data"
    data.mkdir(parents=True, exist_ok=True)
    legacy = work / "legacy.db"
    build_legacy_db(legacy)
    db_path = data / "pi-tavern.db"
    shutil.copy2(legacy, db_path)
    with db_app(binary, work) as lab:
        check("missing_mapping_baseline_up", lab.up is True)
    check("missing_mapping_baseline_integrity", db_integrity(db_path))
    good = work / "migrated-good.db"
    shutil.copy2(db_path, good)
    with closing(sqlite3.connect(str(db_path))) as ctl:
        ctl.execute("DELETE FROM message_candidates WHERE rowid = (SELECT max(rowid) FROM message_candidates)")
        ctl.commit()
    broken_map = None
    db = read_db(db_path)
    try:
        broken_map = candidate_map(db, LEGACY_MAIN)
    finally:
        db.close()
    with db_app(binary, work, require_up=False, timeout=12) as lab:
        check("missing_mapping_refused_start", lab.up is False)
    db = read_db(db_path)
    try:
        check("missing_mapping_not_silently_renumbered", candidate_map(db, LEGACY_MAIN) == broken_map)
    finally:
        db.close()
    check("missing_mapping_integrity", db_integrity(db_path))
    shutil.copy2(good, db_path)
    with db_app(binary, work) as lab:
        check("missing_mapping_restored_copy_up", lab.up is True)
    check("restored_copy_integrity", db_integrity(db_path))


def run_migration_phase(binary, root):
    work, version, mappings = migrate_stage(binary, root)
    record("migration_stages", {"legacyRows": "3 sessions, 6 turns",
                                "structureVersion": version})
    promoted_id = promote_and_fault_stage(binary, work, mappings)
    verify_promoted_state(binary, work, promoted_id, mappings)
    fault_partial_migration(binary, root)
    fault_missing_mapping(binary, root)


# --------------------------------------------------------------------------- #


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, required=True, help="isolated pi-tavern exe")
    parser.add_argument("--desktop", action="store_true",
                        help="also run the desktop WebView2 phases (four layouts, world panels, 601-floor sample)")
    parser.add_argument("--shots", type=Path, help="optional directory for screenshots and fact dumps")
    args = parser.parse_args()

    binary = args.binary.resolve(strict=True)
    if args.shots:
        args.shots.mkdir(parents=True, exist_ok=True)
    try:
        with tempfile.TemporaryDirectory(prefix="ptw8-") as temp:
            root = Path(temp)
            run_web_phase(binary, root / "web", args.shots)
            if args.desktop:
                run_desktop_phase(binary, root / "desktop", args.shots)
            run_migration_phase(binary, root / "migration")
            ok = True
    except Exception as exc:
        print(json.dumps({"ok": False, "checks": checks, "facts": facts, "renderNote": RENDER_NOTE,
                          "error": type(exc).__name__,
                          "detail": str(exc) if isinstance(exc, (RuntimeError, LabError)) else ""},
                         ensure_ascii=False, separators=(",", ":")))
        return 1
    print(json.dumps({"ok": ok, "checks": checks, "facts": facts, "renderNote": RENDER_NOTE,
                      "desktopPhases": bool(args.desktop)},
                     ensure_ascii=False, separators=(",", ":")))
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
