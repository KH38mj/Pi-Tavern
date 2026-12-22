#!/usr/bin/env python3
"""UI-3 pre-migration continuity baseline against the real ptdev Lab.

Runs four live interfaces (dark/cassette/crimson/sky) at 1440 and 360, using
isolated data dirs, synthetic cards/chats and a local fake upstream that holds
the stream open while themes are switched. Output is a single JSON document.
"""
import argparse
import hashlib
import http.server
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import HOST, Lab, LabError  # noqa: E402

VIEWPORTS = (("desktop", 1440, 900), ("narrow", 360, 800))
SWITCH_ORDER = ("cassette", "crimson", "sky", "dark")
CARD_NAME = "PTDev UI3 Continuity"
DRAFT = "UI3-草稿-生成中切换不应丢失"
CARD_SCRIPT_BUTTON = "UI3按钮"
PANEL_TITLE = "UI3 Panel"
PANEL_HTML = """<!DOCTYPE html><html><head><meta charset="utf-8"><title>UI3 Panel</title></head>
<body><div id="panel">UI3-PANEL-ALIVE</div><script>window.__ui3PanelBoot = (window.__ui3PanelBoot || 0) + 1;</script></body></html>"""


class Control:
    def __init__(self):
        self.mode = "stream"
        self.part1 = ""
        self.part2 = ""
        self.started = threading.Event()
        self.release = threading.Event()
        self.requests = 0

    def arm(self, part1, part2, mode="stream"):
        self.mode = mode
        self.part1 = part1
        self.part2 = part2
        self.requests = 0
        self.started.clear()
        self.release.clear()


class _Upstream(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _json(self, status, obj):
        body = json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/v1/models":
            self._json(200, {"object": "list", "data": [{"id": "ptdev", "object": "model"}]})
        else:
            self._json(404, {"error": {"message": "not found"}})

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self._json(404, {"error": {"message": "not found"}})
            return
        ctl = self.server.control
        n = int(self.headers.get("Content-Length") or 0)
        try:
            json.loads(self.rfile.read(n) or b"{}")
        except Exception:
            pass
        ctl.requests += 1
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()

        def send(obj):
            self.wfile.write(b"data: " + json.dumps(obj, ensure_ascii=False).encode() + b"\n\n")
            self.wfile.flush()

        try:
            if ctl.mode == "fail":
                send({"error": {"message": "synthetic UI3 upstream failure"}})
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()
                return
            send({"choices": [{"delta": {"content": ctl.part1}}]})
            ctl.started.set()
            ctl.release.wait(30)
            if ctl.mode != "stream":
                send({"error": {"message": "synthetic UI3 stream interrupted"}})
                return
            send({"choices": [{"delta": {"content": ctl.part2}}]})
            send({"choices": [{"delta": {}, "finish_reason": "stop"}],
                  "usage": {"prompt_tokens": 12, "completion_tokens": 6}})
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError):
            pass


class Upstream:
    def __enter__(self):
        self.control = Control()
        self.server = http.server.ThreadingHTTPServer((HOST, 0), _Upstream)
        self.server.daemon_threads = True
        self.server.control = self.control
        self.endpoint = f"http://{HOST}:{self.server.server_port}/v1"
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *exc):
        self.control.release.set()
        self.server.shutdown()
        self.server.server_close()


def wait_quiet(browser, condition, label, timeout=15):
    try:
        browser.until(condition, label, timeout)
        return None
    except Exception as exc:
        return f"{label}: {redact(str(exc))}"


def set_viewport(browser, width, height, label):
    browser.call("Emulation.setDeviceMetricsOverride", width=width, height=height,
                 deviceScaleFactor=1, mobile=width < 500)
    return wait_quiet(browser, f"Math.abs(innerWidth-{width})<=1 && Math.abs(innerHeight-{height})<=2",
                      f"{label} viewport {width}x{height}", 10)


def overflow_now(browser):
    try:
        return bool(browser.inspect()["layout"]["document"]["overflow_x"])
    except Exception:
        return False


def ensure_theme(browser, theme):
    out = browser.theme(theme)
    if out.get("theme") != theme:
        raise AssertionError(f"theme {theme} not applied: {out.get('theme')}")
    return out


STATE_JS = """(() => {
  const tr = window.__ui3Track;
  const bar = document.querySelector('#scriptButtonsBar');
  const stream = document.querySelector('#messageList .stream-preview');
  const host = tr.host;
  return {
    theme: document.querySelector('#appShell')?.dataset.theme,
    draft: document.querySelector('#composerInput')?.value,
    streamOk: !!(stream && stream.isConnected && stream.textContent.includes(PART1)),
    frames: tr.frames.map(f => ({key: f.key, connected: !!f.el.isConnected, loads: f.loads})),
    frameCount: document.querySelectorAll('#messageList iframe').length,
    hostSame: document.querySelector('#scriptHostFrame') === host.el,
    hostConnected: !!(host.el && host.el.isConnected),
    hostLoads: host.loads,
    hostSrcdocSame: !!host.el && host.el.srcdoc === host.srcdoc,
    hostSrcdocLen: host.srcdoc.length,
    scriptButton: !!(bar && !bar.hidden && bar.textContent.includes(BUTTON)),
    hasPrompt: (document.querySelector('#messageList')?.textContent || '').includes(PROMPT)
  };
})()"""

TRACKER_JS = """(() => {
  const host = document.querySelector('#scriptHostFrame');
  const frames = [...document.querySelectorAll('#messageList iframe')].map((el, i) => {
    const rec = {key: el.title || el.id || ('frame-' + i), el, loads: 0};
    el.addEventListener('load', () => { rec.loads += 1; });
    return rec;
  });
  const hrec = {el: host, loads: 0, srcdoc: host ? host.srcdoc : ''};
  if (host) host.addEventListener('load', () => { hrec.loads += 1; });
  window.__ui3Track = {frames, host: hrec};
  return {frames: frames.length, srcdoc: hrec.srcdoc.length};
})()"""


def make_card(lab, marker):
    first = (marker + "\n\n```html\n" + PANEL_HTML + "\n```")
    card = {
        "spec": "chara_card_v2",
        "spec_version": "2.0",
        "data": {
            "name": CARD_NAME, "description": "Synthetic UI-3 continuity card.",
            "personality": "Calm.", "scenario": "UI-3 continuity",
            "first_mes": first, "mes_example": "",
            "creator_notes": "Synthetic fixture",
            "system_prompt": "", "post_history_instructions": "",
            "alternate_greetings": [], "tags": ["ptdev"],
            "creator": "ptdev", "character_version": "1.0",
            "extensions": {
                "tavern_helper": {
                    "scripts": [{
                        "type": "script", "id": "ui3-script", "name": "UI3 Script",
                        "content": "window.__ui3ScriptAlive = (window.__ui3ScriptAlive || 0) + 1;",
                        "enabled": True,
                        "button": {"enabled": True, "buttons": [{"name": CARD_SCRIPT_BUTTON, "visible": True}]},
                    }],
                    "variables": {},
                }
            },
        },
    }
    boundary = "----ptui3" + uuid.uuid4().hex
    payload = json.dumps(card, ensure_ascii=False).encode("utf-8")
    head = ("--" + boundary + "\r\n"
            "Content-Disposition: form-data; name=\"files\"; filename=\"ui3-continuity.json\"\r\n"
            "Content-Type: application/json\r\n\r\n").encode("utf-8")
    tail = ("\r\n--" + boundary + "--\r\n").encode("utf-8")
    body = head + payload + tail
    with lab.request("cards/upload", body, {"Content-Type": "multipart/form-data; boundary=" + boundary}) as resp:
        result = json.load(resp)
    cards = result.get("imported") or []
    found = next((c for c in cards if c.get("name") == CARD_NAME), None)
    if not found:
        raise AssertionError(f"card upload failed: {redact(json.dumps(result, ensure_ascii=False)[:300])}")
    return found["id"]


def evaluate_state(browser, part1, prompt):
    js = (STATE_JS.replace("PART1", json.dumps(part1))
          .replace("BUTTON", json.dumps(CARD_SCRIPT_BUTTON))
          .replace("PROMPT", json.dumps(prompt)))
    return browser.js(js)


def check_state(state, theme, part1, prompt):
    fails = []
    if state.get("theme") != theme:
        fails.append(f"theme is {state.get('theme')}")
    if state.get("draft") != DRAFT:
        fails.append("composer draft lost")
    if not state.get("streamOk"):
        fails.append("streaming text lost")
    if not state.get("hasPrompt"):
        fails.append("submitted prompt lost from transcript")
    for frame in state.get("frames") or []:
        if not frame.get("connected") or frame.get("loads"):
            fails.append(f"card iframe {frame.get('key')} reloaded/lost (connected={frame.get('connected')}, loads={frame.get('loads')})")
    if not state.get("scriptButton"):
        fails.append("card script command/button lost")
    if not (state.get("hostSame") and state.get("hostConnected") and state.get("hostLoads") == 0
            and state.get("hostSrcdocSame") and state.get("hostSrcdocLen", 0) > 0):
        fails.append(f"card script host reloaded/lost (hostSame={state.get('hostSame')}, loads={state.get('hostLoads')}, srcdocSame={state.get('hostSrcdocSame')})")
    return fails


def run_continuity(lab, ctl, card_id, vp_label):
    browser = lab.browser
    fails = []
    tag = uuid.uuid4().hex[:6]
    marker = "PTUI3_CARD_GREETING"
    title = f"ptui3-{vp_label}-{tag}"
    created = lab.api("sessions", {"cardId": card_id, "title": title,
                                   "greetingIndex": 0, "ephemeral": False})
    sid = (created.get("session") or {}).get("id")
    if not sid:
        return ["session create failed: " + redact(str(created.get("error") or "missing session"))]
    try:
        ensure_theme(browser, "dark")
    except Exception as exc:
        fails.append(f"initial theme: {redact(str(exc))}")
    try:
        fixtures.open_fixture(browser, {"name": "ui3", "title": title, "marker": marker})
    except Exception as exc:
        return fails + ["card session open: " + redact(str(exc))]
    err = wait_quiet(
        browser,
        "!!document.querySelector('#messageList iframe[title=" + json.dumps(PANEL_TITLE) + "]') && "
        "!!document.querySelector('#scriptHostFrame') && "
        "document.querySelector('#scriptHostFrame').srcdoc.length > 0 && "
        "!!document.querySelector('#scriptButtonsBar') && !document.querySelector('#scriptButtonsBar').hidden && "
        "document.querySelector('#scriptButtonsBar').textContent.includes(" + json.dumps(CARD_SCRIPT_BUTTON) + ")",
        "mounted card panel and scripts", 20)
    if err:
        return fails + [err]
    # Let the greeting panel and script host finish their initial local load.
    time.sleep(0.9)
    tracked = browser.js(TRACKER_JS)
    if not tracked or tracked.get("frames", 0) < 1 or tracked.get("srcdoc", 0) < 1:
        fails.append(f"tracker baseline invalid: {tracked}")
    time.sleep(0.25)
    base = browser.js("(() => { const t = window.__ui3Track; return {frames: t.frames.map(f => f.loads), host: t.host.loads}; })()")
    if any(base.get("frames") or []) or base.get("host"):
        fails.append(f"unexpected idle iframe reload before switch: {base}")
    part1 = f"SYNTH-UI3-{vp_label}-流式第一段"
    part2 = f" SYNTH-UI3-{vp_label}-第二段完成"
    prompt = f"PTUI3-{vp_label}-USER-提交内容"
    ctl.arm(part1, part2)
    browser.js("""(() => {
        const input = document.querySelector('#composerInput');
        input.value = %s;
        input.dispatchEvent(new Event('input', {bubbles: true}));
        document.querySelector('#btnSend').click();
        return true;
    })()""" % json.dumps(prompt))
    if not ctl.started.wait(12):
        fails.append("streaming request never reached synthetic upstream")
    else:
        wait_quiet(browser, "!!document.querySelector('#messageList .stream-preview') && "
                            "document.querySelector('#messageList .stream-preview').textContent.includes(" + json.dumps(part1) + ")",
                   "stream preview visible", 12)
    browser.js("""(() => {
        const input = document.querySelector('#composerInput');
        input.value = %s;
        input.dispatchEvent(new Event('input', {bubbles: true}));
        input.focus();
        return true;
    })()""" % json.dumps(DRAFT))
    try:
        for theme in SWITCH_ORDER:
            try:
                ensure_theme(browser, theme)
            except Exception as exc:
                fails.append(f"switch {theme}: {redact(str(exc))}")
                continue
            time.sleep(0.2)
            try:
                state = evaluate_state(browser, part1, prompt)
                fails.extend(f"[{theme}] {msg}" for msg in check_state(state, theme, part1, prompt))
                if overflow_now(browser):
                    fails.append(f"[{theme}] horizontal document overflow")
            except Exception as exc:
                fails.append(f"[{theme}] state probe failed: {redact(str(exc))}")
        # A controller failure must drop only the appearance, not the story.
        recovered = browser.js("""(() => {
          const menu = document.getElementById('inkMenu');
          let tripped = false;
          menu.showModal = () => { tripped = true; throw new Error('synthetic menu failure'); };
          try { document.querySelector('#appearancePanel [data-style=crimson]').click(); }
          finally { delete menu.showModal; }
          return tripped && document.getElementById('appShell').dataset.theme === 'dark' &&
            !menu.open && !document.getElementById('toastBar').hidden;
        })()""")
        if not recovered:
            fails.append('failed menu did not return to classic with a notice')
        state = evaluate_state(browser, part1, prompt)
        fails.extend('[recovery] ' + msg for msg in check_state(state, 'dark', part1, prompt))
    finally:
        ctl.release.set()
    err = wait_quiet(browser, "!document.querySelector('#messageList .stream-preview')", "streaming row settled", 20)
    if err:
        fails.append(err)
    full = part1 + part2
    deadline = time.time() + 15
    turns = []
    while time.time() < deadline:
        detail = lab.api("sessions/detail?id=" + sid)
        turns = detail.get("turns") or []
        if turns and turns[-1].get("role") == "assistant" and (turns[-1].get("content") or "").strip() == full.strip():
            break
        time.sleep(0.2)
    if not turns or turns[-1].get("role") != "assistant" or (turns[-1].get("content") or "").strip() != full.strip():
        fails.append(f"backend commit lost streaming content (turns={len(turns)})")
    user_turn = turns[-2] if len(turns) >= 2 else {}
    if user_turn.get("role") != "user" or (user_turn.get("content") or "").strip() != prompt.strip():
        fails.append("backend missing submitted user turn")
    err = wait_quiet(
        browser,
        "document.querySelector('#messageList').textContent.includes(" + json.dumps(prompt) + ") && "
        "document.querySelector('#messageList').textContent.includes(" + json.dumps(full) + ")",
        "committed transcript visible", 15)
    if err:
        fails.append(err)
    time.sleep(0.25)
    try:
        state = evaluate_state(browser, full, prompt)
        if state.get("draft") != DRAFT:
            fails.append("composer draft lost after commit")
        if not state.get("hasPrompt"):
            fails.append("submitted prompt missing after commit")
        if not (state.get("hostSame") and state.get("hostConnected") and state.get("hostLoads") == 0
                and state.get("hostSrcdocSame")):
            fails.append("card script host reloaded/lost after commit")
        panel_live = state.get("frameCount", 0) > 0 or browser.js(
            "!!document.querySelector('#messageList .inline-iframe-sleep')")
        if not panel_live:
            fails.append("card panel neither live nor folded/sleepable after commit")
    except Exception as exc:
        fails.append(f"post-commit probe failed: {redact(str(exc))}")
    return fails


def _row_with_marker_js(marker):
    return ("[...document.querySelectorAll('#messageList .msg-row')].some(el => "
            "el.textContent.includes(" + json.dumps(marker) + "))")


def _reveal_swipe_row(browser, theme, marker):
    cond = _row_with_marker_js(marker)
    if browser.js(cond):
        return
    if theme == "cassette":
        for _ in range(3):
            browser.js("""(() => {
                const s = document.querySelector('#tapeSeek');
                s.value = String(Math.max(0, Number(s.value) - 1));
                s.dispatchEvent(new Event('input', {bubbles: true}));
                s.dispatchEvent(new Event('change', {bubbles: true}));
                return true;
            })()""")
            time.sleep(0.2)
            if browser.js(cond):
                return
    elif theme == "sky":
        for _ in range(4):
            browser.js("document.querySelector('#scenePrev')?.click(); true")
            time.sleep(0.2)
            if browser.js(cond):
                return
    wait_quiet(browser, cond, f"{theme} swipe row mounted", 8)


def run_collapsed_error(lab, vp_label):
    browser = lab.browser
    lab.run("fixture", "swipes")
    fixture = lab.fixture
    marker = fixture["swipeMarkers"][1]
    fails = []
    try:
        ensure_theme(browser, "dark")
    except Exception as exc:
        fails.append(f"reset theme: {redact(str(exc))}")
    for theme in ("cassette", "sky"):
        try:
            ensure_theme(browser, theme)
            if theme == "cassette":
                wait_quiet(browser, "!!document.querySelector('#tapeFold')", "cassette composer", 10)
                browser.js("document.querySelector('#tapeFold').click(); true")
                err = wait_quiet(browser, "!document.querySelector('#cacheStatusBadge').getClientRects().length",
                                 "cassette status folded", 10)
                if err:
                    fails.append(err)
            else:
                wait_quiet(browser, "!document.querySelector('#skyLobby')?.open", "sky lobby closed", 10)
                expanded = browser.js("document.querySelector('#skyReply')?.getAttribute('aria-expanded') === 'true'")
                if expanded:
                    browser.js("document.querySelector('#skyReply').click(); true")
                err = wait_quiet(
                    browser,
                    "document.querySelector('#appShell').classList.contains('sky-reading') && "
                    "!document.querySelector('#cacheStatusBadge').getClientRects().length",
                    "sky reading composer folded", 10)
                if err:
                    fails.append(err)
            _reveal_swipe_row(browser, theme, marker)
            click_js = """(() => {
                const row = [...document.querySelectorAll('#messageList .msg-row')]
                    .find(el => el.textContent.includes(%s));
                if (!row) return 'missing-row';
                const btn = [...row.querySelectorAll('button')].find(el => el.textContent.trim() === '‹');
                if (!btn) return 'missing-button';
                btn.click();
                return 'clicked';
            })()""" % json.dumps(marker)
            clicked = browser.js(click_js)
            if clicked != "clicked":
                fails.append(f"[{theme}] rejected swipe trigger: {clicked}")
                continue
            err = wait_quiet(browser, "document.querySelector('#cacheStatusBadge').textContent.includes('先从该楼分支')",
                             f"{theme} rejected swipe status", 10)
            if err:
                fails.append(err)
                continue
            time.sleep(0.2)
            visible = browser.js("""(() => {
                const badge = document.querySelector('#cacheStatusBadge');
                const bar = document.querySelector('#toastBar');
                const r = bar.getBoundingClientRect();
                return bar.innerText === badge.textContent && r.height > 0 &&
                    r.top >= 0 && r.bottom <= innerHeight && r.left >= 0 && r.right <= innerWidth &&
                    document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === bar &&
                    !badge.getClientRects().length;
            })()""")
            if not visible:
                fails.append(f"[{theme}] folded composer gave no visible in-viewport error toast")
            wait_quiet(browser, "document.querySelector('#toastBar').hidden", f"{theme} toast dismissed", 7)
        except Exception as exc:
            fails.append(f"[{theme}] error path failed: {redact(str(exc))}")
    try:
        ensure_theme(browser, "dark")
    except Exception as exc:
        fails.append(f"restore theme: {redact(str(exc))}")
    return fails


ANCHOR_JS = """(() => {
  const vp = document.querySelector('#messageViewport');
  const vr = vp.getBoundingClientRect();
  const rows = [...document.querySelectorAll('#messageList .msg-row')].map(r => {
    const b = r.getBoundingClientRect();
    return {idx: Number(r.dataset.virtualIndex), top: b.top - vr.top, bottom: b.bottom - vr.top,
            height: b.height, text: (r.textContent || '').trim()};
  }).filter(r => r.bottom > 0 && r.top < vr.height);
  const mid = vr.height / 2;
  const center = rows.slice().sort((a, b) =>
    Math.abs((a.top + a.bottom) / 2 - mid) - Math.abs((b.top + b.bottom) / 2 - mid))[0] || null;
  return {visible: rows.length, total: document.querySelectorAll('#messageList .msg-row').length,
          center, theme: document.querySelector('#appShell')?.dataset.theme,
          tape: document.querySelector('#tapePosition')?.textContent || ''};
})()"""

ANCHOR_CHECK_JS = """(() => {
  const idx = ANCHOR_IDX;
  const marker = ANCHOR_TEXT;
  const vp = document.querySelector('#messageViewport');
  const vr = vp.getBoundingClientRect();
  const row = [...document.querySelectorAll('#messageList .msg-row')]
      .find(r => Number(r.dataset.virtualIndex) === idx);
  const mounted = document.querySelectorAll('#messageList .msg-row').length;
  if (!row) return {visible: false, mounted, reason: 'unmounted'};
  const r = row.getBoundingClientRect();
  return {visible: r.width > 0 && r.height > 0 && r.bottom > vr.top + 1 && r.top < vr.bottom - 1,
          mounted, reason: 'ok', top: Math.round(r.top - vr.top), bottom: Math.round(r.bottom - vr.top),
          textOk: (row.textContent || '').includes(marker),
          theme: document.querySelector('#appShell')?.dataset.theme};
})()"""


def run_long_anchor(lab, long_fixture, vp_label):
    browser = lab.browser
    fails = []
    try:
        fixtures.open_fixture(browser, long_fixture)
    except Exception as exc:
        return [f"open long fixture: {redact(str(exc))}"]
    try:
        ensure_theme(browser, "dark")
        ensure_theme(browser, "cassette")
    except Exception as exc:
        return [f"cassette entry: {redact(str(exc))}"]
    err = wait_quiet(browser, "!!document.querySelector('#tapeSeek') && Number(document.querySelector('#tapeSeek').max) >= 602",
                     "cassette seek timeline", 10)
    if err:
        fails.append(err)
    browser.js("""(() => {
        const s = document.querySelector('#tapeSeek');
        s.value = '300';
        s.dispatchEvent(new Event('input', {bubbles: true}));
        s.dispatchEvent(new Event('change', {bubbles: true}));
        return true;
    })()""")
    err = wait_quiet(browser, "document.querySelector('#tapePosition')?.textContent.trim() === '300'",
                     "cassette seek to floor 300", 10)
    if err:
        fails.append(err)
    time.sleep(0.4)
    start = browser.js(ANCHOR_JS)
    center = start.get("center") if start else None
    if not center:
        return fails + ["no visible long-list anchor row at floor 300"]
    anchor_idx = int(center["idx"])
    anchor_text = center["text"][:48]
    for theme in ("dark", "cassette", "crimson", "sky", "dark"):
        try:
            ensure_theme(browser, theme)
        except Exception as exc:
            fails.append(f"[{theme}] switch: {redact(str(exc))}")
            continue
        time.sleep(0.3)
        js = (ANCHOR_CHECK_JS.replace("ANCHOR_IDX", str(anchor_idx))
              .replace("ANCHOR_TEXT", json.dumps(anchor_text)))
        try:
            check = browser.js(js)
        except Exception as exc:
            fails.append(f"[{theme}] anchor probe: {redact(str(exc))}")
            continue
        if check.get("theme") != theme:
            fails.append(f"[{theme}] theme mismatch: {check.get('theme')}")
        if not check.get("visible"):
            fails.append(f"[{theme}] reading anchor turn {anchor_idx + 1} not visible ({check.get('reason')}, mounted={check.get('mounted')})")
        if not check.get("textOk"):
            fails.append(f"[{theme}] reading anchor content changed")
        mounted = check.get("mounted", 0)
        if mounted <= 0 or mounted > 100:
            fails.append(f"[{theme}] long list not virtualized (mounted={mounted})")
        if overflow_now(browser):
            fails.append(f"[{theme}] horizontal document overflow")
    return fails


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptui3-build-")
    out = Path(tmp) / "pi-tavern-ui3.exe"
    env = dict(os.environ, CGO_ENABLED="0")
    proc = subprocess.run(["go", "build", "-trimpath", "-o", str(out), "./cmd/pi-tavern"],
                          cwd=str(ROOT), env=env, capture_output=True, text=True)
    if proc.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("go build failed: " + redact((proc.stderr or proc.stdout)[-800:]))
    return out, tmp


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="fresh pi-tavern executable")
    parser.add_argument("--desktop", action="store_true", help="drive the desktop WebView instead of headless Edge")
    args = parser.parse_args()
    cases = []
    build_dir = None
    try:
        if args.binary:
            binary = Path(args.binary).resolve()
            if not binary.is_file():
                raise RuntimeError("--binary not found")
        else:
            binary, build_dir = build_binary()
        sha = hashlib.sha256(binary.read_bytes()).hexdigest()[:12]
        with Upstream() as upstream:
            with Lab(str(binary), desktop=args.desktop) as lab:
                lab.api("settings", {
                    "runtimeMode": "direct", "runtimePolicyVersion": 1,
                    "providerType": "openai", "apiKey": "fixture-only",
                    "baseUrl": upstream.endpoint, "defaultModel": "ptdev",
                    "models": ["ptdev"], "magicContextEnabled": False,
                })
                card_id = make_card(lab, "PTUI3_CARD_GREETING")
                long_fixture = fixtures.create(lab.api, "long")
                for vp_label, width, height in VIEWPORTS:
                    vp_err = set_viewport(lab.browser, width, height, vp_label)
                    for case_id, fn in (
                        (f"{vp_label}/streaming-switch", lambda l=vp_label: run_continuity(lab, upstream.control, card_id, l)),
                        (f"{vp_label}/collapsed-error", lambda l=vp_label: run_collapsed_error(lab, l)),
                        (f"{vp_label}/long-anchor", lambda l=vp_label: run_long_anchor(lab, long_fixture, l)),
                    ):
                        fails = [vp_err] if vp_err else []
                        try:
                            fails.extend(fn() or [])
                        except Exception as exc:
                            fails.append("case error: " + redact(str(exc)))
                        cases.append({"id": case_id, "ok": not fails, "failures": fails[:12]})
        result = {
            "ok": all(c["ok"] for c in cases),
            "suite": "UI-3 continuity baseline",
            "mode": "desktop" if args.desktop else "headless-edge",
            "binary": {"provided": bool(args.binary), "sha256": sha},
            "viewports": [f"{w}x{h}" for _, w, h in VIEWPORTS],
            "interfaces": ["dark", "cassette", "crimson", "sky"],
            "cases": cases,
            "failures": [{"case": c["id"], "detail": f} for c in cases for f in c["failures"]],
        }
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
        return 0 if result["ok"] else 1
    except Exception as exc:
        print(json.dumps({"ok": False, "suite": "UI-3 continuity baseline",
                          "error": redact(str(exc))}, ensure_ascii=False, separators=(",", ":")))
        return 1
    finally:
        if build_dir:
            shutil.rmtree(build_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
