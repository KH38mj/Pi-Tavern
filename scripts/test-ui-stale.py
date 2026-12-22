#!/usr/bin/env python3
"""Real-UI stale generation regression across all four built-in layouts.

Starts a real generation through the composer in an isolated ptdev Lab, holds
the synthetic upstream open after the first delta, switches to another session
through the session tree, releases the held upstream response, and checks the
switched-to session, the old session's UI, and backend turns/variables.

No production code or existing scripts are modified. The CLI accepts only a
fresh binary path or builds a temporary one; output is one redacted JSON
document.
"""
import argparse
import hashlib
import http.server
import json
import os
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from pathlib import Path
from urllib.parse import quote

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import HOST, Lab  # noqa: E402

THEMES = ("dark", "cassette", "crimson", "sky")
STORY_TURNS = 6


class Spec:
    def __init__(self, part1, part2):
        self.part1 = part1
        self.part2 = part2
        self.started = threading.Event()
        self.release = threading.Event()
        self.finished = threading.Event()


class Control:
    def __init__(self):
        self.pending = queue.Queue()
        self.specs = []
        self.lock = threading.Lock()
        self.requests = 0

    def arm(self, part1, part2):
        spec = Spec(part1, part2)
        with self.lock:
            self.specs.append(spec)
        self.pending.put(spec)
        return spec

    def next_spec(self):
        with self.lock:
            self.requests += 1
        return self.pending.get(timeout=5)

    def release_all(self):
        with self.lock:
            specs = list(self.specs)
        for spec in specs:
            spec.release.set()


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
        n = int(self.headers.get("Content-Length") or 0)
        try:
            json.loads(self.rfile.read(n) or b"{}")
        except Exception:
            pass
        try:
            spec = self.server.control.next_spec()
        except queue.Empty:
            self._json(500, {"error": {"message": "no armed synthetic stream"}})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()

        def send(obj):
            self.wfile.write(b"data: " + json.dumps(obj, ensure_ascii=False).encode() + b"\n\n")
            self.wfile.flush()

        try:
            send({"choices": [{"delta": {"content": spec.part1}}]})
            spec.started.set()
            spec.release.wait(30)
            send({"choices": [{"delta": {"content": spec.part2}}]})
            send({"choices": [{"delta": {}, "finish_reason": "stop"}],
                  "usage": {"prompt_tokens": 12, "completion_tokens": 6}})
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError):
            pass
        finally:
            spec.finished.set()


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
        self.control.release_all()
        self.server.shutdown()
        self.server.server_close()


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptstale-build-")
    out = Path(tmp) / "pi-tavern-stale.exe"
    env = dict(os.environ, CGO_ENABLED="0")
    proc = subprocess.run(
        ["go", "build", "-trimpath", "-o", str(out), "./cmd/pi-tavern"],
        cwd=str(ROOT), env=env, capture_output=True, text=True,
    )
    if proc.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("go build failed: " + redact((proc.stderr or proc.stdout)[-800:]))
    return out, tmp


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def wait_for(browser, condition, label, timeout=12):
    try:
        browser.until(condition, label, timeout)
    except Exception as exc:
        raise AssertionError(f"{label}: {redact(str(exc))}") from exc


def detail(lab, session_id):
    return lab.api("sessions/detail?id=" + quote(session_id, safe=""))


def turn_brief(body):
    return [(t.get("id"), t.get("role"), t.get("content")) for t in (body.get("turns") or [])]


def vars_of(body):
    return (body.get("session") or {}).get("varsJson")


def make_story(lab, title, base):
    data = lab.api("sessions", {"cardId": "__scratch__", "title": title, "ephemeral": False})
    session = data.get("session") or data
    session_id = session.get("id")
    if not session_id:
        raise AssertionError("fixture session was not created")
    for index in range(STORY_TURNS):
        role = "assistant" if index % 2 else "user"
        content = f"{base} synthetic floor {index}"
        lab.api("sessions/turn", {"sessionId": session_id, "role": role, "content": content})
    return session_id


def ensure_theme(browser, theme):
    out = browser.theme(theme)
    check(isinstance(out, dict) and out.get("theme") == theme, f"theme {theme} not applied")
    wait_for(browser, f"document.querySelector('#appShell')?.dataset.theme === {json.dumps(theme)}",
             f"theme {theme} mounted", 10)


def ensure_composer(browser, theme):
    visible = "(document.querySelector('#composerInput')?.offsetHeight || 0) > 0"
    if browser.js(visible):
        return
    clicked = browser.js("""(() => {
        const b = document.querySelector('#skyReply');
        if (!b || b.hidden) return false;
        b.click();
        return true;
    })()""")
    check(clicked, f"{theme}: composer hidden and no visible reply control")
    wait_for(browser, visible, f"{theme} composer visible", 10)


def reveal_sidebar(browser):
    collapsed = browser.js("document.querySelector('#appShell').classList.contains('left-collapsed')")
    if not collapsed:
        return
    clicked = browser.js("""(() => {
        const b = document.querySelector('#btnToggleLeft');
        if (!b) return false;
        b.click();
        return true;
    })()""")
    check(clicked, "sidebar toggle missing")
    wait_for(browser, "!document.querySelector('#appShell').classList.contains('left-collapsed')",
             "sidebar expanded", 8)


def click_thread(browser, title):
    reveal_sidebar(browser)
    result = browser.js("""(() => {
        const title = %s;
        const active = document.querySelector('.thread-item.is-active .thread-title');
        if (active && active.textContent.trim() === title) return 'active';
        const el = [...document.querySelectorAll('.thread-title')]
            .find(x => x.textContent.trim() === title);
        if (!el) return 'missing';
        el.click();
        return 'clicked';
    })()""" % json.dumps(title))
    check(result != "missing", f"session title not listed: {title}")


def switch_session(browser, title, marker):
    click_thread(browser, title)
    wait_for(
        browser,
        "(() => { const a = document.querySelector('.thread-item.is-active .thread-title');"
        " return !!a && a.textContent.trim() === " + json.dumps(title) + "; })()",
        f"active session {title}", 12,
    )
    wait_for(
        browser,
        "(document.querySelector('#messageList')?.textContent || '').includes(" + json.dumps(marker) + ")",
        f"session content {title}", 12,
    )


UI_STATE_JS = """(() => {
  const list = document.querySelector('#messageList');
  const text = list ? list.textContent : '';
  const stream = list ? list.querySelector('.stream-preview') : null;
  const active = document.querySelector('.thread-item.is-active .thread-title');
  const btn = document.querySelector('#btnSend');
  const input = document.querySelector('#composerInput');
  const badge = document.querySelector('#cacheStatusBadge');
  return {
    theme: document.querySelector('#appShell')?.dataset.theme || '',
    activeTitle: active ? active.textContent.trim() : '',
    hasMarkerA: text.includes(MARKER_A),
    hasMarkerB: text.includes(MARKER_B),
    hasPrompt: text.includes(PROMPT),
    hasPart1: text.includes(PART1),
    hasPart2: text.includes(PART2),
    streamCount: list ? list.querySelectorAll('.stream-preview').length : 0,
    streamConnected: !!(stream && stream.isConnected),
    sendText: btn ? btn.textContent.trim() : '',
    sendDisabled: btn ? !!btn.disabled : true,
    inputValue: input ? input.value : '',
    badge: badge ? badge.textContent.trim() : ''
  };
})()"""


def ui_state(browser, marker_a, marker_b, prompt, part1, part2):
    js = UI_STATE_JS
    for key, value in (
        ("MARKER_A", marker_a),
        ("MARKER_B", marker_b),
        ("PROMPT", prompt),
        ("PART1", part1),
        ("PART2", part2),
    ):
        js = js.replace(key, json.dumps(value))
    return browser.js(js)


def check_target_ui(state, label, theme, title_b, marker_a, marker_b, prompt, part1, part2):
    check(state.get("theme") == theme, f"{label}: theme is {state.get('theme')}")
    check(state.get("activeTitle") == title_b, f"{label}: wrong active session")
    check(state.get("hasMarkerB"), f"{label}: target session content missing")
    check(not state.get("hasMarkerA"), f"{label}: old chat marker leaked into target")
    check(not state.get("hasPrompt"), f"{label}: old prompt leaked into target")
    check(not state.get("hasPart1") and not state.get("hasPart2"),
          f"{label}: stale partial text leaked into target")
    check(state.get("streamCount") == 0 and not state.get("streamConnected"),
          f"{label}: stale stream preview still mounted")
    check("停止" not in state.get("sendText", ""), f"{label}: send button still in stop state")
    check("发送" in state.get("sendText", ""), f"{label}: send button not restored")
    check(not state.get("sendDisabled"), f"{label}: send button left disabled")
    check(state.get("inputValue") == "", f"{label}: composer draft leaked across sessions")


def check_old_ui(state, label, theme, title_a, marker_a, marker_b, prompt, part1, part2):
    check(state.get("theme") == theme, f"{label}: theme is {state.get('theme')}")
    check(state.get("activeTitle") == title_a, f"{label}: old session not active")
    check(state.get("hasMarkerA"), f"{label}: old chat content missing")
    check(state.get("hasPrompt"), f"{label}: submitted prompt missing from old chat")
    check(not state.get("hasMarkerB"), f"{label}: other session content leaked into old chat")
    check(not state.get("hasPart1") and not state.get("hasPart2"),
          f"{label}: stale partial or late reply rendered in old chat")
    check(state.get("streamCount") == 0 and not state.get("streamConnected"),
          f"{label}: stale stream preview remains in old chat")
    check("停止" not in state.get("sendText", ""), f"{label}: old chat send button stuck")
    check(not state.get("sendDisabled"), f"{label}: old chat composer disabled")
    check(state.get("inputValue") == "", f"{label}: composer draft remained in old chat")


def run_case(lab, upstream, theme):
    tag = uuid.uuid4().hex[:8]
    title_a = f"stale-{theme}-a-{tag}"
    title_b = f"stale-{theme}-b-{tag}"
    base_a = f"STALE_A_BASE_{theme.upper()}_{tag}"
    base_b = f"STALE_B_BASE_{theme.upper()}_{tag}"
    prompt = f"STALE_PROMPT_{theme.upper()}_{tag}"
    part1 = f"STALE_PARTIAL_1_{theme.upper()}_{tag}"
    part2 = f" STALE_PARTIAL_2_{theme.upper()}_{tag}"

    sid_a = make_story(lab, title_a, base_a)
    sid_b = make_story(lab, title_b, base_b)
    browser = lab.browser
    fixtures.open_fixture(browser, {"name": "stale", "title": title_a, "marker": base_a})
    ensure_theme(browser, theme)

    before_a = detail(lab, sid_a)
    before_b = detail(lab, sid_b)
    before_turns_a = turn_brief(before_a)
    before_turns_b = turn_brief(before_b)
    before_vars_a = vars_of(before_a)
    before_vars_b = vars_of(before_b)

    ensure_composer(browser, theme)
    spec = upstream.control.arm(part1, part2)
    try:
        browser.js("""(() => {
            const input = document.querySelector('#composerInput');
            input.focus();
            input.value = %s;
            input.dispatchEvent(new Event('input', {bubbles: true}));
            document.querySelector('#btnSend').click();
            return true;
        })()""" % json.dumps(prompt))
        check(spec.started.wait(15), f"[{theme}] generation request never reached synthetic upstream")
        wait_for(
            browser,
            "(() => { const p = document.querySelector('#messageList .stream-preview');"
            " const b = document.querySelector('#btnSend');"
            " return !!p && p.isConnected && p.textContent.includes(" + json.dumps(part1) + ") &&"
            " b.textContent.includes('停止'); })()",
            f"{theme} streaming preview active", 15,
        )

        switch_session(browser, title_b, base_b)
        state_b = ui_state(browser, base_a, base_b, prompt, part1, part2)
        check_target_ui(state_b, f"[{theme}] after switch", theme, title_b, base_a, base_b,
                        prompt, part1, part2)
    finally:
        spec.release.set()
    check(spec.finished.wait(8), f"[{theme}] held upstream request did not finish after release")
    time.sleep(0.7)

    late_b = ui_state(browser, base_a, base_b, prompt, part1, part2)
    check_target_ui(late_b, f"[{theme}] after late release", theme, title_b, base_a, base_b,
                    prompt, part1, part2)

    after_a = detail(lab, sid_a)
    after_b = detail(lab, sid_b)
    check(vars_of(after_b) == before_vars_b, f"[{theme}] target session variables changed")
    check(turn_brief(after_b) == before_turns_b, f"[{theme}] target session turns changed")
    check(vars_of(after_a) == before_vars_a, f"[{theme}] old session variables changed")
    after_turns_a = turn_brief(after_a)
    check(after_turns_a[:len(before_turns_a)] == before_turns_a,
          f"[{theme}] old session pre-existing turns changed")
    extra = after_turns_a[len(before_turns_a):]
    check(len(extra) == 1, f"[{theme}] old session committed unexpected turns: {len(extra)}")
    check(extra[0][1] == "user" and (extra[0][2] or "").strip() == prompt.strip(),
          f"[{theme}] old session did not commit only the submitted user prompt")
    for _, _, content in after_turns_a:
        text = content or ""
        check(part1 not in text and part2.strip() not in text,
              f"[{theme}] stale partial or late reply committed to old session")

    switch_session(browser, title_a, base_a)
    wait_for(
        browser,
        "(document.querySelector('#messageList')?.textContent || '').includes(" + json.dumps(prompt) + ")",
        f"{theme} old session prompt rendered", 12,
    )
    time.sleep(0.3)
    state_a = ui_state(browser, base_a, base_b, prompt, part1, part2)
    check_old_ui(state_a, f"[{theme}] return to old chat", theme, title_a, base_a, base_b,
                 prompt, part1, part2)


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
            for theme in THEMES:
                try:
                    with Lab(str(binary), desktop=args.desktop) as lab:
                        lab.api("settings", {
                            "runtimeMode": "direct", "runtimePolicyVersion": 1,
                            "providerType": "openai", "apiKey": "fixture-only",
                            "baseUrl": upstream.endpoint, "defaultModel": "ptdev",
                            "models": ["ptdev"], "magicContextEnabled": False,
                        })
                        run_case(lab, upstream, theme)
                    cases.append({"theme": theme, "ok": True})
                except Exception as exc:
                    cases.append({"theme": theme, "ok": False, "error": redact(str(exc))})
        result = {
            "ok": all(case["ok"] for case in cases),
            "suite": "UI stale generation",
            "mode": "desktop" if args.desktop else "headless-edge",
            "binary": {"provided": bool(args.binary), "sha256": sha},
            "layouts": list(THEMES),
            "cases": cases,
            "failures": [{"theme": c["theme"], "detail": c["error"]} for c in cases if not c["ok"]],
        }
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
        return 0 if result["ok"] else 1
    except Exception as exc:
        print(json.dumps({"ok": False, "suite": "UI stale generation", "error": redact(str(exc))},
                         ensure_ascii=False, separators=(",", ":")))
        return 1
    finally:
        if build_dir:
            shutil.rmtree(build_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
