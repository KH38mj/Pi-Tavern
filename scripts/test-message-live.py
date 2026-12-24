#!/usr/bin/env python3
"""Live browser test for W2 message-scoped script writes and trusted operator authorization.

Reuses scripts/test-bridge-policy.py Lab/fixtures conventions:
  python scripts/test-message-live.py --binary dist/pi-tavern-dev.exe [--desktop]
Expected mainline entry points: #btnMessageWrite and POST /api/sessions/message-state.
All clicks are CDP trusted input; only synthetic data and local loopback are used.
"""
import argparse
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import Lab  # noqa: E402

CARD_NAME = "PTDev Message Live"
MARKER = "PTDEV_MSGLIVE_CARD_GREETING"
PANEL_TITLE = "Message Panel"
SNAPSHOT_SENTINEL = "PTDEV_MSG_SNAPSHOT_KEEP"
SESSION_SENTINEL = "PTDEV_MSG_SESSION_KEEP"
TARGET_VALUE = 118
BLOCKED_VALUES = (777, 999)

PANEL_HTML = """<!DOCTYPE html><html><head><meta charset="utf-8"><title>Message Panel</title></head>
<body><div id="panel">MSGLIVE-PANEL-ALIVE</div><script>
window.addEventListener('message', async e => {
  const d = e.data || {};
  if (d.type !== 'pt-panel-run') return;
  const report = (p) => parent.postMessage(Object.assign({type:'pt-test-panel-result', id: d.id}, p), '*');
  try {
    if (d.op === 'ping') report({value:'pong'});
    else if (d.op === 'writeMessage') {
      await window.replaceVariables({stat_data:{pageOnly:d.arg}}, {type:'message', message_id:'latest'});
      report({value: await window.getVariables({type:'message', message_id:'latest'})});
    }
  } catch (err) { report({error: String(err && err.message || err)}); }
});
</script></body></html>"""

SCRIPT_JS = r"""
(() => {
  window.addEventListener('message', async e => {
    const d = e.data || {};
    if (d.type !== 'pt-test-run') return;
    const report = (p) => parent.postMessage(Object.assign({type:'pt-test-result', id: d.id}, p), '*');
    try {
      if (d.op === 'ping') { report({value: 'pong'}); return; }
      if (d.op === 'writeMessage') {
        await window.replaceVariables({stat_data:{pageOnly:d.arg}}, {type:'message', message_id:'latest'});
        const vars = await window.getVariables({type:'message', message_id:'latest'});
        report({value: vars});
      }
    } catch (err) { report({error: String(err && err.message || err)}); }
  });
})();
"""

CARD = {
    "spec": "chara_card_v2",
    "spec_version": "2.0",
    "data": {
        "name": CARD_NAME,
        "description": "Synthetic W2 message-write card.",
        "personality": "Calm.",
        "scenario": "Message write test",
        "first_mes": MARKER + " greeting",
        "mes_example": "",
        "creator_notes": "Synthetic fixture; no real card content.",
        "system_prompt": "",
        "post_history_instructions": "",
        "alternate_greetings": [],
        "tags": ["ptdev", "synthetic"],
        "creator": "ptdev",
        "character_version": "1.0",
        "extensions": {
            "tavern_helper": {
                "scripts": [{
                    "type": "script", "id": "message-live-script", "name": "Message Live Script",
                    "content": SCRIPT_JS, "enabled": True,
                    "button": {"enabled": True, "buttons": [{"name": "MSG-BTN", "visible": True}]},
                }],
                "variables": {},
            }
        },
    },
}


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptmsglive-build-")
    out = Path(tmp) / "pi-tavern-msglive.exe"
    env = dict(os.environ, CGO_ENABLED="0")
    proc = subprocess.run(["go", "build", "-trimpath", "-o", str(out), "./cmd/pi-tavern"],
                          cwd=str(ROOT), env=env, capture_output=True, text=True)
    if proc.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("go build failed: " + redact((proc.stderr or proc.stdout)[-800:]))
    return out, tmp


def attempt(fails, label, fn):
    try:
        return fn()
    except Exception as exc:
        fails.append(f"{label}: {redact(str(exc))}")
        return None


def upload_card(lab):
    boundary = "----ptmsglive" + uuid.uuid4().hex
    payload = json.dumps(CARD, ensure_ascii=False).encode("utf-8")
    head = ("--" + boundary + "\r\n"
            "Content-Disposition: form-data; name=\"files\"; filename=\"ptmsglive.json\"\r\n"
            "Content-Type: application/json\r\n\r\n").encode("utf-8")
    tail = ("\r\n--" + boundary + "--\r\n").encode("utf-8")
    with lab.request("cards/upload", head + payload + tail,
                     {"Content-Type": "multipart/form-data; boundary=" + boundary}) as resp:
        result = json.load(resp)
    found = next((c for c in (result.get("imported") or []) if c.get("name") == CARD_NAME), None)
    if not found:
        raise AssertionError("synthetic message-live card upload failed")
    return found["id"]


def prepare_session(lab, card_id, title):
    created = lab.api("sessions", {"cardId": card_id, "title": title, "greetingIndex": 0, "ephemeral": False})
    sid = (created.get("session") or {}).get("id")
    if not sid:
        raise AssertionError("session create failed")
    session_vars = {"stat_data": {"sessionOnly": SESSION_SENTINEL}}
    snapshot = {"stat_data": {"snapshotOnly": SNAPSHOT_SENTINEL}}
    lab.api("sessions/vars", {"sessionId": sid, "varsJson": json.dumps(session_vars), "source": "fixture"})
    lab.api("sessions/turn", {"sessionId": sid, "role": "user", "content": "Synthetic setup turn"})
    body = MARKER + " synthetic latest reply\n\n```html\n" + PANEL_HTML + "\n```"
    state_json = json.dumps({"postVarsJson": json.dumps(snapshot)})
    appended = lab.api("sessions/turn", {"sessionId": sid, "role": "assistant", "content": body, "stateJson": state_json})
    turn_id = (appended.get("turn") or {}).get("id")
    if not turn_id:
        raise AssertionError("latest turn id missing")
    return {"sessionId": sid, "title": title, "turnId": turn_id,
            "sessionVars": session_vars, "snapshot": snapshot}


def install_probe(browser):
    browser.js("""(() => {
      window.__ptMsgLive = {results: {}, dialogs: []};
      window.addEventListener('message', e => {
        const d = e.data;
        if (d && (d.type === 'pt-test-result' || d.type === 'pt-test-panel-result')) window.__ptMsgLive.results[d.id] = d;
      });
      window.confirm = function() { window.__ptMsgLive.dialogs.push('confirm'); return true; };
      window.alert = function() { window.__ptMsgLive.dialogs.push('alert'); };
      return true;
    })()""")


def wait_until(predicate, label, timeout=10):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            last = predicate()
            if last:
                return last
        except Exception as exc:
            last = redact(str(exc))
        time.sleep(0.08)
    raise AssertionError(f"{label} timed out (last={redact(str(last))})")


def run_frame_raw(browser, kind, op, arg=None, timeout=15):
    rid = ("h-" if kind == "host" else "p-") + uuid.uuid4().hex[:8]
    selector = ("#scriptHostFrame" if kind == "host"
                else '#messageList iframe[title=' + json.dumps(PANEL_TITLE) + ']')
    msg_type = "pt-test-run" if kind == "host" else "pt-panel-run"
    send = """(() => {
      const f = document.querySelector(%s);
      if (!f || !f.contentWindow) return false;
      f.contentWindow.postMessage({type: %s, id: %s, op: %s, arg: %s}, '*');
      return true;
    })()""" % (json.dumps(selector), json.dumps(msg_type), json.dumps(rid),
                json.dumps(op), json.dumps(arg))
    deadline = time.time() + timeout
    while time.time() < deadline:
        sent = False
        try:
            sent = browser.js(send)
        except Exception:
            pass
        poll_end = deadline if op != "ping" and sent else min(deadline, time.time() + 0.45)
        while time.time() < poll_end:
            try:
                res = browser.js("window.__ptMsgLive?.results[%s] || null" % json.dumps(rid))
            except Exception:
                res = None
            if res:
                return res
            time.sleep(0.06)
    raise AssertionError(f"{kind} {op} timed out")


def wait_host_ping(browser, timeout=15):
    res = run_frame_raw(browser, "host", "ping", timeout=timeout)
    if res.get("error") or res.get("value") != "pong":
        raise AssertionError("script host ping failed: " + redact(str(res)))
    return True


def trusted_click(browser, selector):
    browser.until("""(() => {
      const el = document.querySelector(%s);
      if (!el) return false;
      const cs = getComputedStyle(el);
      if (el.hidden || cs.display === 'none' || cs.visibility === 'hidden') return false;
      el.scrollIntoView({block: 'center', inline: 'center'});
      return true;
    })()""" % json.dumps(selector), "clickable " + selector, 10)
    time.sleep(0.15)
    box = json.loads(browser.js("""(() => {
      const el = document.querySelector(%s);
      const r = el.getBoundingClientRect();
      return JSON.stringify({x: r.left + r.width / 2, y: r.top + r.height / 2, w: r.width, h: r.height});
    })()""" % json.dumps(selector)))
    if box["w"] <= 1 or box["h"] <= 1:
        raise AssertionError(f"element not visible for click: {selector} {box}")
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=box["x"], y=box["y"], button="none", buttons=0)
    browser.call("Input.dispatchMouseEvent", type="mousePressed", x=box["x"], y=box["y"], button="left", buttons=1, clickCount=1)
    browser.call("Input.dispatchMouseEvent", type="mouseReleased", x=box["x"], y=box["y"], button="left", buttons=0, clickCount=1)
    return box


def open_settings_trusted(browser, lab):
    trusted_click(browser, "#btnOpenSettings")
    browser.until(
        "!document.querySelector('#settingsModal').hidden && "
        "document.querySelector('#cfgBaseUrl')?.value === " + json.dumps(lab.endpoint),
        "settings loaded", 12)


def toggle_message_write(browser, expect_pressed, require_remount):
    browser.js("""(() => {
      window.__ptMsgHostOld = document.querySelector('#scriptHostFrame');
      window.__ptMsgHostOldSrcdoc = window.__ptMsgHostOld ? (window.__ptMsgHostOld.srcdoc || '') : '';
      window.__ptMsgLive.dialogs.length = 0;
      return true;
    })()""")
    trusted_click(browser, "#btnMessageWrite")
    want = "true" if expect_pressed else "false"
    browser.until(
        "document.querySelector('#btnMessageWrite')?.getAttribute('aria-pressed') === " + json.dumps(want),
        f"#btnMessageWrite aria-pressed={want}", 8)
    dialogs = browser.js("window.__ptMsgLive.dialogs || []") or []
    if dialogs:
        raise AssertionError("message-write toggle opened a confirmation: " + str(dialogs))
    if require_remount:
        browser.until("""(() => {
          const old = window.__ptMsgHostOld;
          const oldSrcdoc = window.__ptMsgHostOldSrcdoc;
          const cur = document.querySelector('#scriptHostFrame');
          if (!cur || !cur.srcdoc) return false;
          return !old || cur !== old || !old.isConnected || old.srcdoc !== oldSrcdoc;
        })()""", "script host remounted after toggle", 12)
    wait_host_ping(browser)


def read_db_state(lab, sid, turn_id):
    path = lab.tmp / "data" / "pi-tavern.db"
    if not path.exists():
        raise AssertionError("pi-tavern.db not found")
    con = sqlite3.connect(str(path), timeout=5)
    con.row_factory = sqlite3.Row
    try:
        tables = {r[0] for r in con.execute("SELECT name FROM sqlite_master WHERE type='table'")}
        rows = []
        if "message_state" in tables:
            rows = [dict(r) for r in con.execute(
                "SELECT turn_id,candidate_id,revision,vars_json,init_from FROM message_state "
                "WHERE session_id=? ORDER BY turn_id,rowid", (sid,))]
        srow = con.execute("SELECT vars_json FROM sessions WHERE id=?", (sid,)).fetchone()
        trow = con.execute("SELECT state_json FROM turns WHERE id=?", (turn_id,)).fetchone()
        return {"hasTable": "message_state" in tables, "rows": rows,
                "sessionVars": srow["vars_json"] if srow else "",
                "turnState": trow["state_json"] if trow else ""}
    finally:
        con.close()


def turn_message_rows(state, turn_id):
    return [r for r in state["rows"] if r["turn_id"] == turn_id]


def assert_not_mixed(lab, sid, turn_id, label):
    state = read_db_state(lab, sid, turn_id)
    if "pageOnly" in state["sessionVars"] or SESSION_SENTINEL not in state["sessionVars"]:
        raise AssertionError(f"{label}: session vars polluted: {state['sessionVars'][:160]}")
    if "pageOnly" in state["turnState"] or SNAPSHOT_SENTINEL not in state["turnState"]:
        raise AssertionError(f"{label}: turn snapshot polluted or missing: {state['turnState'][:200]}")
    return state


def assert_row_value(lab, sid, turn_id, value, label):
    def match():
        state = assert_not_mixed(lab, sid, turn_id, label)
        rows = turn_message_rows(state, turn_id)
        if not rows:
            return None
        for row in rows:
            parsed = json.loads(row["vars_json"] or "{}")
            page = ((parsed.get("stat_data") or {}).get("pageOnly"))
            if row["revision"] >= 1 and page == value:
                return row
        return None
    try:
        return wait_until(match, label + f" message_state pageOnly={value}", 8)
    except AssertionError as exc:
        state = read_db_state(lab, sid, turn_id)
        raise AssertionError(f"{exc}; rows={state['rows']}")


def assert_write_rejected(browser, kind, sid, turn_id, value, label, lab=None):
    res = run_frame_raw(browser, kind, "writeMessage", value)
    if not res.get("error"):
        raise AssertionError(f"{label}: write unexpectedly succeeded: {redact(str(res))}")
    if lab is not None:
        state = assert_not_mixed(lab, sid, turn_id, label)
        for row in turn_message_rows(state, turn_id):
            parsed = json.loads(row["vars_json"] or "{}")
            if ((parsed.get("stat_data") or {}).get("pageOnly")) == value:
                raise AssertionError(f"{label}: rejected value leaked into message_state")
    return res.get("error")


def assert_write_succeeded(browser, sid, turn_id, lab, value, label):
    res = run_frame_raw(browser, "host", "writeMessage", value)
    if res.get("error"):
        raise AssertionError(f"{label}: write failed: {redact(str(res.get('error')))}")
    vars_value = res.get("value")
    if not isinstance(vars_value, dict) or ((vars_value.get("stat_data") or {}).get("pageOnly")) != value:
        raise AssertionError(f"{label}: getVariables mismatch: {redact(str(vars_value))}")
    return assert_row_value(lab, sid, turn_id, value, label)


def prepare_live(lab, card_id):
    browser = lab.browser
    title = "ptmsglive-" + uuid.uuid4().hex[:6]
    session = prepare_session(lab, card_id, title)
    fixtures.open_fixture(browser, {"name": "msg", "title": title, "marker": MARKER})
    install_probe(browser)
    wait_host_ping(browser)
    browser.until(
        "!!document.querySelector('#messageList iframe[title=" + json.dumps(PANEL_TITLE) + "]')",
        "inline message panel mounted", 15)
    panel = run_frame_raw(browser, "panel", "ping")
    if panel.get("error") or panel.get("value") != "pong":
        raise AssertionError("inline panel ping failed: " + redact(str(panel)))
    return session


def run_desktop(lab, card_id):
    browser = lab.browser
    fails = []
    model_before = lab.mock.requests
    session = prepare_live(lab, card_id)
    sid, tid = session["sessionId"], session["turnId"]
    attempt(fails, "desktop unauthorized host write rejected", lambda: assert_write_rejected(
        browser, "host", sid, tid, TARGET_VALUE, "desktop unauthorized", lab))
    attempt(fails, "desktop open settings (trusted click)", lambda: open_settings_trusted(browser, lab))
    attempt(fails, "desktop authorize click enables/remounts", lambda: toggle_message_write(browser, True, True))
    attempt(fails, "desktop authorized message write persists", lambda: assert_write_succeeded(
        browser, sid, tid, lab, TARGET_VALUE, "desktop authorized"))
    attempt(fails, "desktop cross-frame write rejected", lambda: (
        assert_write_rejected(browser, "panel", sid, tid, BLOCKED_VALUES[1], "desktop cross-frame", lab),
        assert_row_value(lab, sid, tid, TARGET_VALUE, "desktop cross-frame kept host value")))
    attempt(fails, "desktop revoke click disables", lambda: toggle_message_write(browser, False, False))
    attempt(fails, "desktop revoked host write rejected", lambda: (
        assert_write_rejected(browser, "host", sid, tid, BLOCKED_VALUES[0], "desktop revoked", lab),
        assert_row_value(lab, sid, tid, TARGET_VALUE, "desktop revoked kept stored value")))
    attempt(fails, "desktop session vars and snapshot isolated", lambda: (
        assert_not_mixed(lab, sid, tid, "desktop isolation"), require_turn_row(lab, sid, tid)))
    attempt(fails, "desktop no model requests", lambda: require_model_unchanged(lab, model_before))
    return fails


def run_web(lab, card_id):
    browser = lab.browser
    fails = []
    model_before = lab.mock.requests
    session = prepare_live(lab, card_id)
    sid, tid = session["sessionId"], session["turnId"]
    attempt(fails, "web unauthorized host write rejected", lambda: assert_write_rejected(
        browser, "host", sid, tid, TARGET_VALUE, "web unauthorized", lab))
    attempt(fails, "web open settings (trusted click)", lambda: open_settings_trusted(browser, lab))

    def hidden_button():
        state = browser.js("""(() => {
          const b = document.querySelector('#btnMessageWrite');
          if (!b) return 'missing';
          const cs = getComputedStyle(b);
          return (b.hidden || cs.display === 'none' || cs.visibility === 'hidden' || b.offsetParent === null)
            ? 'hidden' : 'visible';
        })()""")
        if state != "hidden":
            raise AssertionError("web #btnMessageWrite state=" + str(state))
        return True

    def post_no_grant():
        before = read_db_state(lab, sid, tid)
        script = """(async () => {
          const res = await fetch('/api/sessions/message-state', {
            method: 'POST', headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({sessionId: %s, enabled: true, action: 'message.write', grant: true})
          });
          let text = '';
          try { text = await res.text(); } catch (e) {}
          return JSON.stringify({ok: res.ok, status: res.status, text: text.slice(0, 160)});
        })()""" % json.dumps(sid)
        resp = json.loads(browser.js(script))
        if resp["ok"] or resp["status"] != 403:
            raise AssertionError("web POST message-state unexpectedly succeeded: " + redact(str(resp)))
        assert_write_rejected(browser, "host", sid, tid, TARGET_VALUE, "web after POST", lab)
        state = read_db_state(lab, sid, tid)
        if state != before:
            raise AssertionError("web POST/authorize changed message state or snapshots")
        return resp["status"]

    attempt(fails, "web #btnMessageWrite hidden", hidden_button)
    attempt(fails, "web POST message-state denied and not authorizing", post_no_grant)
    attempt(fails, "web cross-frame write rejected", lambda: assert_write_rejected(
        browser, "panel", sid, tid, BLOCKED_VALUES[1], "web cross-frame", lab))
    attempt(fails, "web no model requests", lambda: require_model_unchanged(lab, model_before))
    return fails


def require_model_unchanged(lab, before):
    if lab.mock.requests != before:
        raise AssertionError(f"model requests changed: {before} -> {lab.mock.requests}")
    return True


def require_turn_row(lab, sid, tid):
    state = read_db_state(lab, sid, tid)
    if not state["hasTable"] or not turn_message_rows(state, tid):
        raise AssertionError("message_state row missing for latest turn")
    return True


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="fresh pi-tavern executable")
    parser.add_argument("--desktop", action="store_true", help="drive the desktop WebView instead of headless Edge")
    args = parser.parse_args()
    build_dir = None
    try:
        if args.binary:
            binary = Path(args.binary).resolve()
            if not binary.is_file():
                raise RuntimeError("--binary not found")
        else:
            binary, build_dir = build_binary()
        sha = hashlib.sha256(binary.read_bytes()).hexdigest()[:12]
        with Lab(str(binary), desktop=args.desktop) as lab:
            card_id = upload_card(lab)
            fails = run_desktop(lab, card_id) if args.desktop else run_web(lab, card_id)
        result = {
            "ok": not fails,
            "suite": "W2 message write live regression",
            "mode": "desktop" if args.desktop else "headless-edge",
            "binary": {"provided": bool(args.binary), "sha256": sha},
            "failures": fails,
        }
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
        return 0 if result["ok"] else 1
    except Exception as exc:
        print(json.dumps({"ok": False, "suite": "W2 message write live regression",
                          "error": redact(str(exc))}, ensure_ascii=False, separators=(",", ":")))
        return 1
    finally:
        if build_dir:
            shutil.rmtree(build_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
