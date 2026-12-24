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
from ptdev.cdp import Browser, redact  # noqa: E402
from ptdev.lab import EDGE, Lab, discover, free_port, wait_for  # noqa: E402

CARD_NAME = "PTDev Message Live"
MARKER = "PTDEV_MSGLIVE_CARD_GREETING"
PANEL_TITLE = "Message Panel"
SNAPSHOT_SENTINEL = "PTDEV_MSG_SNAPSHOT_KEEP"
SESSION_SENTINEL = "PTDEV_MSG_SESSION_KEEP"
TARGET_VALUE = 118
REFRESH_AFFECTED_VALUE = 119
DELAYED_VALUE = 888
BLOCKED_VALUES = (777, 999)
ZOD_INVALID_VALUE = 250
ZOD_VALID_VALUE = 120
ZOD_SCHEMA_ERROR = "MVU schema"
ZOD_VENDOR_PATH = "/vendor/zod-yaml.min.js"
MVU_PARSE_TEXT = ("<UpdateVariable>_.set('stat_data.pageOnly', 150);\n"
                  "_.add('stat_data.pageOnly', 5);//parse</UpdateVariable>")
MVU_PARSE_VALUE = 155
MVU_PARSE_EVENTS = (
    "mag_variable_update_started",
    "mag_command_parsed",
    "mag_command_parsed_for_zod",
    "mag_command_parsed_ended_for_zod",
    "mag_variable_updated",
    "mag_variable_updated",
    "mag_variable_update_ended",
    "mag_variable_update_ended_for_zod",
)
MVU_BEFORE_UPDATE = "mag_before_message_update"

PANEL_HTML = """<!DOCTYPE html><html><head><meta charset="utf-8"><title>Message Panel</title></head>
<body><div id="panel">MSGLIVE-PANEL-ALIVE</div><script>
const seen = new Set();
window.addEventListener('message', async e => {
  const d = e.data || {};
  if (d.type !== 'pt-panel-run' || seen.has(d.id)) return;
  seen.add(d.id);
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
  const seen = new Set();
  window.eventOn('message_state_committed', p => {
    parent.postMessage({type:'pt-test-host-event', event: p}, '*');
  });
  window.addEventListener('message', async e => {
    const d = e.data || {};
    if (d.type !== 'pt-test-run' || seen.has(d.id)) return;
    seen.add(d.id);
    const report = (p) => parent.postMessage(Object.assign({type:'pt-test-result', id: d.id}, p), '*');
    try {
      if (d.op === 'ping') { report({value: 'pong'}); return; }
      if (d.op === 'history') {
        const options = {type:'message', message_id:-2};
        report({value:[window.getVariables(options),window.Mvu.getMvuData(options),
            window.getChatMessages(-2,{include_swipes:true})[0].swipes_data[0]]});
        return;
      }
      if (d.op === 'writeMessage') {
        const value = d.arg && typeof d.arg === 'object' && 'value' in d.arg ? d.arg.value : d.arg;
        const opt = {type:'message', message_id:'latest'};
        if (d.arg && typeof d.arg === 'object' && d.arg.refresh) opt.refresh = d.arg.refresh;
        if (d.arg && typeof d.arg === 'object' && d.arg.initialize === true) opt.initialize = true;
        await window.replaceVariables({stat_data:{pageOnly:value}}, opt);
        report({value: await window.getVariables({type:'message', message_id:'latest'})});
        return;
      }
      if (d.op === 'readMessage') {
        const opt = {type:'message', message_id:'latest'};
        report({value: {vars: window.getVariables(opt), mvu: window.Mvu.getMvuData(opt)}});
        return;
      }
      if (d.op === 'registerZod') {
        await import('/vendor/zod-yaml.min.js');
        const zod = window.z;
        if (!zod || typeof zod.object !== 'function') throw new Error('local vendor Zod missing');
        const schema = zod.object({pageOnly: zod.number().int().min(1).max(200)});
        window.Mvu.registerMvuSchema(schema);
        report({value: {source: '/vendor/zod-yaml.min.js', hasZ: true,
          registered: !!window.__ptMvuSchema, parseOk: schema.safeParse({pageOnly: 120}).success}});
        return;
      }
      if (d.op === 'mvuEvents') {
        if (!window.__ptMvuHooks) {
          const ev = window.Mvu.events;
          const hook = name => async (...args) => {
            const t0 = Date.now();
            await new Promise(r => setTimeout(r, 25));
            const item = {name, t0, t1: Date.now()};
            if (name === ev.SINGLE_VARIABLE_UPDATED) item.detail = [args[1], args[2], args[3]];
            if (name === ev.BEFORE_MESSAGE_UPDATE) item.messageId = args[0] && args[0].message_id;
            window.__ptMvuLog.push(item);
          };
          const names = [ev.VARIABLE_UPDATE_STARTED, ev.COMMAND_PARSED,
            ev.COMMAND_PARSED + '_for_zod', ev.COMMAND_PARSED + '_ended_for_zod',
            ev.SINGLE_VARIABLE_UPDATED, ev.VARIABLE_UPDATE_ENDED,
            ev.VARIABLE_UPDATE_ENDED + '_for_zod', ev.BEFORE_MESSAGE_UPDATE];
          for (const name of names) window.eventOn(name, hook(name));
          window.__ptMvuHooks = true;
        }
        window.__ptMvuLog = [];
        report({value: true});
        return;
      }
      if (d.op === 'mvuParse') {
        const old = d.arg.old;
        const oldBefore = JSON.stringify(old);
        const started = Date.now();
        const draft = await window.Mvu.parseMessage(d.arg.text, old);
        window.__ptDraft = draft;
        report({value: {draft, oldUnchanged: JSON.stringify(old) === oldBefore,
          elapsedMs: Date.now() - started, log: window.__ptMvuLog.slice()}});
        return;
      }
      if (d.op === 'replaceCurrent') {
        const old = window.Mvu.getCurrentMvuData();
        const next = {stat_data:{pageOnly:old.stat_data.pageOnly+1}};
        await window.Mvu.replaceCurrentMvuData(next);
        report({value:old});
        return;
      }
      if (d.op === 'replaceDraft') {
        try {
          const value = await window.Mvu.replaceMvuData(
            window.__ptDraft, {type: 'message', message_id: 'latest', refresh: 'none'});
          report({value: {value, log: window.__ptMvuLog.slice()}});
        } catch (err) {
          report({value: null, error: String(err && err.message || err), log: window.__ptMvuLog.slice()});
        }
        return;
      }
      if (d.op === 'scheduleWrite') {
        const tag = d.arg.tag;
        parent.postMessage({type:'pt-test-started', id: tag}, '*');
        setTimeout(async () => {
          try {
            await window.replaceVariables(
              {stat_data:{pageOnly:d.arg.value}},
              {type:'message', message_id:'latest', refresh:'none'});
            parent.postMessage({type:'pt-test-delayed', id: tag, value: true}, '*');
          } catch (err) {
            parent.postMessage({type:'pt-test-delayed', id: tag, error: String(err && err.message || err)}, '*');
          }
        }, 400);
        report({value: 'scheduled'});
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
    lab.api("sessions/turn", {"sessionId": sid, "role": "user", "content": "Synthetic setup turn",
               "stateJson": json.dumps({"postVarsJson": json.dumps({"legacyOnly": 123})})})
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
      window.__ptMsgLive = {results: {}, dialogs: [], events: [], started: {}, delayed: {}};
      window.addEventListener('message', e => {
        const d = e.data;
        if (!d) return;
        if (d.type === 'pt-test-host-event') window.__ptMsgLive.events.push(d.event);
        else if (d.type === 'pt-test-started') window.__ptMsgLive.started[d.id] = true;
        else if (d.type === 'pt-test-delayed') window.__ptMsgLive.delayed[d.id] = d;
        else if (d.type === 'pt-test-result' || d.type === 'pt-test-panel-result') window.__ptMsgLive.results[d.id] = d;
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


def assert_write_succeeded(browser, sid, turn_id, lab, value, label, refresh=None):
    arg = value if refresh is None else {"value": value, "refresh": refresh}
    res = run_frame_raw(browser, "host", "writeMessage", arg)
    if res.get("error"):
        raise AssertionError(f"{label}: write failed: {redact(str(res.get('error')))}")
    vars_value = res.get("value")
    if not isinstance(vars_value, dict) or ((vars_value.get("stat_data") or {}).get("pageOnly")) != value:
        raise AssertionError(f"{label}: getVariables mismatch: {redact(str(vars_value))}")
    return assert_row_value(lab, sid, turn_id, value, label)


def read_host_events(browser):
    events = browser.js("Array.isArray(window.__ptMsgLive?.events) ? window.__ptMsgLive.events : []")
    return events or []


def wait_event_count(browser, count, label, timeout=8):
    def ready():
        events = read_host_events(browser)
        return events if len(events) >= count else None
    return wait_until(ready, label, timeout)


def assert_event_once(browser, sid, tid, count, revision, refresh, label, seen_ops):
    wait_event_count(browser, count, label + " event")
    time.sleep(0.2)
    events = read_host_events(browser)
    if len(events) != count:
        raise AssertionError(f"{label}: expected {count} commit events, got {len(events)}: {redact(str(events))}")
    ev = events[-1]
    if int(ev.get("turnId") or 0) != int(tid) or int(ev.get("revision") or 0) != int(revision):
        raise AssertionError(f"{label}: event target/revision mismatch: {redact(str(ev))}")
    if ev.get("action") != "message.replace" or ev.get("refresh") != refresh:
        raise AssertionError(f"{label}: event action/refresh mismatch: {redact(str(ev))}")
    op = ev.get("operationId")
    if not isinstance(op, str) or not op or op in seen_ops:
        raise AssertionError(f"{label}: missing or duplicate operationId: {redact(str(ev))}")
    seen_ops.add(op)
    return ev


def wait_row_exact(lab, sid, turn_id, value, revision, label, timeout=8):
    def match():
        state = assert_not_mixed(lab, sid, turn_id, label)
        rows = turn_message_rows(state, turn_id)
        if len(rows) != 1:
            return None
        try:
            parsed = json.loads(rows[0]["vars_json"] or "{}")
        except ValueError:
            return None
        page = ((parsed.get("stat_data") or {}).get("pageOnly"))
        if int(rows[0]["revision"]) == int(revision) and page == value:
            return state, rows[0]
        return None
    try:
        return wait_until(match, label + f" row revision={revision}", timeout)
    except AssertionError as exc:
        state = read_db_state(lab, sid, turn_id)
        raise AssertionError(f"{exc}; rows={state['rows']}")


def assert_session_snapshot_unchanged(lab, sid, tid, baseline, label):
    state = assert_not_mixed(lab, sid, tid, label)
    if state["sessionVars"] != baseline["sessionVars"]:
        raise AssertionError(f"{label}: session vars changed: {state['sessionVars'][:160]}")
    if state["turnState"] != baseline["turnState"]:
        raise AssertionError(f"{label}: turn snapshot changed: {state['turnState'][:200]}")
    return True


def register_local_zod(browser):
    res = run_frame_raw(browser, "host", "registerZod")
    if res.get("error"):
        raise AssertionError("local vendor Zod registration failed: " + redact(str(res.get("error"))))
    value = res.get("value") or {}
    if (value.get("source") != ZOD_VENDOR_PATH or not value.get("hasZ")
            or not value.get("registered") or not value.get("parseOk")):
        raise AssertionError("local vendor Zod registration incomplete: " + redact(str(value)))
    return True


def read_message_vars(browser):
    res = run_frame_raw(browser, "host", "readMessage")
    if res.get("error"):
        raise AssertionError("message readback failed: " + redact(str(res.get("error"))))
    value = res.get("value")
    if not isinstance(value, dict):
        raise AssertionError("message readback malformed: " + redact(str(value)))
    return value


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


def verify_refresh_writes(browser, sid, tid, lab):
    def initial_row():
        state = assert_not_mixed(lab, sid, tid, "refresh initial")
        rows = turn_message_rows(state, tid)
        if len(rows) != 1:
            return None
        parsed = json.loads(rows[0]["vars_json"] or "{}")
        if ((parsed.get("stat_data") or {}).get("pageOnly")) != TARGET_VALUE:
            return None
        return state, rows[0]
    _, row = wait_until(initial_row, "single stored row after initial write", 8)
    rev0 = int(row["revision"])
    if rev0 < 1:
        raise AssertionError(f"initial message revision invalid: {rev0}")
    seen_ops = set()
    assert_event_once(browser, sid, tid, 1, rev0, "none", "refresh none", seen_ops)
    for idx, (refresh, value) in enumerate((("affected", REFRESH_AFFECTED_VALUE), ("all", TARGET_VALUE)), start=1):
        label = f"refresh {refresh}"
        assert_write_succeeded(browser, sid, tid, lab, value, label, refresh=refresh)
        revision = rev0 + idx
        wait_row_exact(lab, sid, tid, value, revision, label)
        assert_event_once(browser, sid, tid, idx + 1, revision, refresh, label, seen_ops)
    events = read_host_events(browser)
    refreshes = [e.get("refresh") for e in events]
    revisions = [int(e.get("revision") or 0) for e in events]
    if refreshes != ["none", "affected", "all"]:
        raise AssertionError(f"refresh events mismatch: {refreshes}")
    if revisions != [rev0, rev0 + 1, rev0 + 2]:
        raise AssertionError(f"revision sequence not contiguous: {revisions}")
    if len({e.get("operationId") for e in events}) != 3:
        raise AssertionError("duplicate commit operationId in refresh events")
    state, row = wait_row_exact(lab, sid, tid, TARGET_VALUE, rev0 + 2, "refresh final row")
    if len(turn_message_rows(state, tid)) != 1:
        raise AssertionError("refresh writes created duplicate message_state rows")
    return True


def verify_delayed_revocation(lab, browser, sid, tid, baseline, count, value):
    def current_row():
        state = assert_not_mixed(lab, sid, tid, "before delayed callback")
        rows = turn_message_rows(state, tid)
        if len(rows) != 1:
            return None
        parsed = json.loads(rows[0]["vars_json"] or "{}")
        if ((parsed.get("stat_data") or {}).get("pageOnly")) != value:
            return None
        return state, rows[0]
    _, row = wait_until(current_row, "stored row before delayed callback", 8)
    revision = int(row["revision"])
    tag = "delay-" + uuid.uuid4().hex[:8]
    res = run_frame_raw(browser, "host", "scheduleWrite", {"value": DELAYED_VALUE, "tag": tag})
    if res.get("error") or res.get("value") != "scheduled":
        raise AssertionError("delayed write did not schedule: " + redact(str(res)))
    wait_until(lambda: browser.js("!!window.__ptMsgLive?.started[%s]" % json.dumps(tag)),
               "delayed 400ms callback started", 6)
    toggle_message_write(browser, False, False)
    toggle_message_write(browser, True, True)
    time.sleep(0.8)
    delayed = browser.js("window.__ptMsgLive?.delayed[%s] || null" % json.dumps(tag))
    if isinstance(delayed, dict) and delayed.get("value"):
        raise AssertionError("old delayed callback reported success after regrant")
    state, row = wait_row_exact(lab, sid, tid, value, revision, "delayed callback old op")
    if len(turn_message_rows(state, tid)) != 1:
        raise AssertionError("delayed callback added message_state rows")
    events = read_host_events(browser)
    if len(events) != count:
        raise AssertionError(f"delayed callback emitted extra events: {len(events)} != {count}")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "delayed callback isolation")
    return True


def verify_desktop_zod(browser, lab, sid, tid, baseline):
    toggle_message_write(browser, True, True)
    register_local_zod(browser)
    state_before = assert_not_mixed(lab, sid, tid, "zod before")
    rows = turn_message_rows(state_before, tid)
    if len(rows) != 1:
        raise AssertionError(f"zod expected single stored row, got {state_before['rows']}")
    rev_before = int(rows[0]["revision"])
    prior_events = read_host_events(browser)
    res = run_frame_raw(browser, "host", "writeMessage", {"value": ZOD_INVALID_VALUE, "refresh": "none"})
    if ZOD_SCHEMA_ERROR not in str(res.get("error") or ""):
        raise AssertionError("zod invalid write not rejected by schema: " + redact(str(res)))
    time.sleep(0.25)
    if read_db_state(lab, sid, tid) != state_before:
        raise AssertionError("zod invalid write changed stored message/session state")
    if read_host_events(browser) != prior_events:
        raise AssertionError("zod invalid write emitted commit event")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "zod invalid isolation")
    res = run_frame_raw(browser, "host", "writeMessage", {"value": ZOD_VALID_VALUE, "refresh": "none"})
    if res.get("error"):
        raise AssertionError("zod valid write failed: " + redact(str(res.get("error"))))
    expected = {"stat_data": {"pageOnly": ZOD_VALID_VALUE}}
    if res.get("value") != expected:
        raise AssertionError("zod valid write getVariables mismatch: " + redact(str(res.get("value"))))
    state, _row = wait_row_exact(lab, sid, tid, ZOD_VALID_VALUE, rev_before + 1, "zod valid row")
    if len(turn_message_rows(state, tid)) != 1:
        raise AssertionError("zod valid write duplicated message_state rows")
    seen_ops = {e.get("operationId") for e in prior_events if e.get("operationId")}
    assert_event_once(browser, sid, tid, len(prior_events) + 1, rev_before + 1, "none", "zod valid", seen_ops)
    readback = read_message_vars(browser)
    if readback.get("vars") != expected or readback.get("mvu") != expected:
        raise AssertionError("zod valid readback mismatch: " + redact(str(readback)))
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "zod valid isolation")
    return True


def assert_mvu_event_order(entries, names, label):
    if [e.get("name") for e in entries] != list(names):
        raise AssertionError(f"{label}: event order mismatch: {redact(str(entries))}")
    for i, entry in enumerate(entries):
        if int(entry.get("t1") or 0) - int(entry.get("t0") or 0) < 20:
            raise AssertionError(f"{label}: event {entry.get('name')} was not awaited")
        if i and int(entry["t0"]) < int(entries[i - 1]["t1"]) - 1:
            raise AssertionError(f"{label}: async events overlapped: {redact(str(entries))}")
    return True


def verify_desktop_mvu_parse(browser, lab, sid, tid, baseline):
    state0 = assert_not_mixed(lab, sid, tid, "mvu parse before")
    rows = turn_message_rows(state0, tid)
    if len(rows) != 1:
        raise AssertionError(f"mvu parse expected single stored row, got {state0['rows']}")
    events0 = read_host_events(browser)
    readback0 = read_message_vars(browser)
    old = {"stat_data": {"pageOnly": ZOD_VALID_VALUE}}
    if readback0.get("vars") != old or readback0.get("mvu") != old:
        raise AssertionError("mvu parse precondition mismatch: " + redact(str(readback0)))
    hook = run_frame_raw(browser, "host", "mvuEvents")
    if hook.get("error") or hook.get("value") is not True:
        raise AssertionError("mvu parse event hooks failed: " + redact(str(hook)))
    res = run_frame_raw(browser, "host", "mvuParse", {"text": MVU_PARSE_TEXT, "old": old})
    if res.get("error"):
        raise AssertionError("mvu parseMessage failed: " + redact(str(res.get("error"))))
    value = res.get("value") or {}
    expected = {"stat_data": {"pageOnly": MVU_PARSE_VALUE}}
    if value.get("draft") != expected:
        raise AssertionError("mvu parse draft mismatch: " + redact(str(value.get("draft"))))
    if value.get("oldUnchanged") is not True:
        raise AssertionError("mvu parseMessage mutated its input data")
    entries = value.get("log") or []
    assert_mvu_event_order(entries, MVU_PARSE_EVENTS, "mvu parse events")
    detail = [e.get("detail") for e in entries if e.get("name") == "mag_variable_updated"]
    if detail != [["pageOnly", ZOD_VALID_VALUE, 150], ["pageOnly", 150, MVU_PARSE_VALUE]]:
        raise AssertionError("mvu parse command order mismatch: " + redact(str(detail)))
    if int(value.get("elapsedMs") or 0) < len(MVU_PARSE_EVENTS) * 20:
        raise AssertionError("mvu parse returned before async listeners settled")
    time.sleep(0.2)
    if read_db_state(lab, sid, tid) != state0:
        raise AssertionError("mvu parseMessage wrote stored state before replaceMvuData")
    if read_host_events(browser) != events0:
        raise AssertionError("mvu parseMessage emitted a commit event")
    if read_message_vars(browser) != readback0:
        raise AssertionError("mvu parseMessage changed message readback")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "mvu parse isolation")
    return True


def verify_desktop_mvu_save(browser, lab, sid, tid, baseline):
    state0 = assert_not_mixed(lab, sid, tid, "mvu save before")
    rows = turn_message_rows(state0, tid)
    if len(rows) != 1:
        raise AssertionError(f"mvu save expected single stored row, got {state0['rows']}")
    rev0 = int(rows[0]["revision"])
    events0 = read_host_events(browser)
    expected = {"stat_data": {"pageOnly": MVU_PARSE_VALUE}}
    saved = run_frame_raw(browser, "host", "replaceDraft")
    if saved.get("error"):
        raise AssertionError("mvu draft replaceMvuData failed: " + redact(str(saved.get("error"))))
    saved_value = saved.get("value") or {}
    if saved_value.get("value") != expected:
        raise AssertionError("mvu draft replaceMvuData mismatch: " + redact(str(saved_value)))
    save_log = saved_value.get("log") or []
    if len(save_log) != len(MVU_PARSE_EVENTS) + 1 or save_log[-1].get("name") != MVU_BEFORE_UPDATE:
        raise AssertionError("mvu draft save event mismatch: " + redact(str(save_log)))
    assert_mvu_event_order(save_log[:-1], MVU_PARSE_EVENTS, "mvu draft saved replay")
    if int(save_log[-1].get("t0") or 0) < int(save_log[-2].get("t1") or 0) - 1:
        raise AssertionError("mvu before-message-update listener was not awaited")
    if not isinstance(save_log[-1].get("messageId"), int):
        raise AssertionError("mvu before-message-update message_id missing: " + redact(str(save_log[-1])))
    state_saved, _row = wait_row_exact(lab, sid, tid, MVU_PARSE_VALUE, rev0 + 1, "mvu draft saved row")
    if len(turn_message_rows(state_saved, tid)) != 1:
        raise AssertionError("mvu draft save duplicated message_state rows")
    seen_ops = {e.get("operationId") for e in events0 if e.get("operationId")}
    assert_event_once(browser, sid, tid, len(events0) + 1, rev0 + 1, "none", "mvu draft saved", seen_ops)
    readback = read_message_vars(browser)
    if readback.get("vars") != expected or readback.get("mvu") != expected:
        raise AssertionError("mvu draft saved readback mismatch: " + redact(str(readback)))
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "mvu draft saved isolation")
    events_saved = read_host_events(browser)
    stale = run_frame_raw(browser, "host", "replaceDraft")
    if not stale.get("error"):
        raise AssertionError("stale mvu draft unexpectedly rewrote state: " + redact(str(stale)))
    if len(stale.get("log") or []) != len(save_log):
        raise AssertionError("stale mvu draft emitted extra listener events")
    if read_db_state(lab, sid, tid) != state_saved:
        raise AssertionError("stale mvu draft rewrote stored state")
    if read_host_events(browser) != events_saved:
        raise AssertionError("stale mvu draft emitted a commit event")
    current = run_frame_raw(browser, "host", "replaceCurrent")
    if current.get("error") or current.get("value") != expected:
        raise AssertionError("authorized host could not read/write its current page")
    wait_row_exact(lab, sid, tid, MVU_PARSE_VALUE + 1, rev0 + 2, "current page only")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "current mvu data isolation")
    return True


def verify_other_window(lab, session):
    # Join the running desktop service from a second isolated browser, without
    # the native operator preload. A new Lab would test a different grant store.
    port = free_port()
    proc = lab.launch(EDGE, '--headless=new', '--no-first-run', '--no-default-browser-check',
                      '--disable-background-networking', '--no-proxy-server',
                      '--remote-debugging-address=127.0.0.1', f'--remote-debugging-port={port}',
                      f'--user-data-dir={lab.tmp / "second-window"}', 'about:blank')
    ws, _ = wait_for(proc, lambda: discover(proc, port, False), 'isolated peer unavailable')
    sid, tid = session['sessionId'], session['turnId']
    before = read_db_state(lab, sid, tid)
    with Browser(ws) as peer:
        peer.call('Page.navigate', url=lab.origin + '/?ptdev=peer')
        peer.until("location.search==='?ptdev=peer' && document.readyState==='complete'", 'peer ready', 25)
        fixtures.open_fixture(peer, dict(name='msg', title=session['title'], marker=MARKER))
        install_probe(peer)
        wait_host_ping(peer)
        assert_write_rejected(peer, 'host', sid, tid, BLOCKED_VALUES[0], 'second window', lab)
        if read_db_state(lab, sid, tid) != before or read_host_events(peer):
            raise AssertionError('second window changed the authorized page')


def run_desktop(lab, card_id):
    browser = lab.browser
    fails = []
    model_before = lab.mock.requests
    session = prepare_live(lab, card_id)
    sid, tid = session["sessionId"], session["turnId"]
    baseline = read_db_state(lab, sid, tid)
    attempt(fails, "desktop unauthorized host write rejected", lambda: assert_write_rejected(
        browser, "host", sid, tid, TARGET_VALUE, "desktop unauthorized", lab))
    attempt(fails, "desktop open settings (trusted click)", lambda: open_settings_trusted(browser, lab))
    def history_check(expected):
        result = run_frame_raw(browser, "host", "history")
        if result.get("value") != [expected] * 3:
            raise AssertionError("wrong historical message view")
    attempt(fails, "legacy read before grant", lambda: history_check({"legacyOnly": 123}))
    attempt(fails, "desktop authorize click enables/remounts", lambda: toggle_message_write(browser, True, True))
    attempt(fails, "stored empty history shadows snapshot", lambda: history_check({}))
    attempt(fails, "desktop clear probe events after mount", lambda: browser.js(
        "window.__ptMsgLive.events.length = 0; window.__ptMsgLive.started = {}; "
        "window.__ptMsgLive.delayed = {}; true"))
    attempt(fails, "desktop authorized message write persists", lambda: assert_write_succeeded(
        browser, sid, tid, lab, TARGET_VALUE, "desktop authorized", refresh="none"))

    def cross_frame_check():
        before = read_db_state(lab, sid, tid)
        events_before = read_host_events(browser)
        assert_write_rejected(browser, "panel", sid, tid, BLOCKED_VALUES[1], "desktop cross-frame", lab)
        time.sleep(0.25)
        after = assert_not_mixed(lab, sid, tid, "desktop cross-frame isolation")
        if after != before:
            raise AssertionError("desktop cross-frame changed message state or snapshots")
        if read_host_events(browser) != events_before:
            raise AssertionError("desktop cross-frame emitted commit event")
        return assert_row_value(lab, sid, tid, TARGET_VALUE, "desktop cross-frame kept host value")

    attempt(fails, "desktop cross-frame write rejected", cross_frame_check)
    attempt(fails, "second window on same desktop server denied", lambda: verify_other_window(lab, session))
    attempt(fails, "desktop refresh none/affected/all commit once", lambda: verify_refresh_writes(
        browser, sid, tid, lab))
    attempt(fails, "desktop delayed 400ms callback revoked regranted no write", lambda: (
        verify_delayed_revocation(lab, browser, sid, tid, baseline, 3, TARGET_VALUE),
        assert_row_value(lab, sid, tid, TARGET_VALUE, "desktop regrant old callback kept stored value")))
    attempt(fails, "desktop revoke click disables", lambda: toggle_message_write(browser, False, False))
    attempt(fails, "desktop revoked host write rejected", lambda: (
        assert_write_rejected(browser, "host", sid, tid, BLOCKED_VALUES[0], "desktop revoked", lab),
        assert_row_value(lab, sid, tid, TARGET_VALUE, "desktop revoked kept stored value")))
    attempt(fails, "desktop session vars and snapshot isolated", lambda: (
        assert_session_snapshot_unchanged(lab, sid, tid, baseline, "desktop isolation"),
        require_turn_row(lab, sid, tid)))
    attempt(fails, "desktop local vendor Zod schema validation", lambda: verify_desktop_zod(
        browser, lab, sid, tid, baseline))
    attempt(fails, "desktop Mvu.parseMessage local draft and async events", lambda: verify_desktop_mvu_parse(
        browser, lab, sid, tid, baseline))
    attempt(fails, "desktop replaceMvuData single save then stale draft rejected", lambda: verify_desktop_mvu_save(
        browser, lab, sid, tid, baseline))
    attempt(fails, "desktop no model requests", lambda: require_model_unchanged(lab, model_before))
    return fails


def verify_web_mvu_parse(browser, lab, sid, tid, baseline):
    before = read_db_state(lab, sid, tid)
    events_before = read_host_events(browser)
    res = run_frame_raw(browser, "host", "mvuParse", {
        "text": MVU_PARSE_TEXT, "old": {"stat_data": {"pageOnly": ZOD_VALID_VALUE}}})
    if not res.get("error"):
        raise AssertionError("web mvu parseMessage unexpectedly succeeded: " + redact(str(res)))
    stale = run_frame_raw(browser, "host", "replaceDraft")
    if not stale.get("error"):
        raise AssertionError("web mvu replaceMvuData unexpectedly succeeded: " + redact(str(stale)))
    time.sleep(0.25)
    if read_db_state(lab, sid, tid) != before:
        raise AssertionError("web mvu parse/replace changed stored state")
    if read_host_events(browser) != events_before:
        raise AssertionError("web mvu parse/replace emitted commit event")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "web mvu isolation")
    return True


def verify_web_zod(browser, lab, sid, tid, baseline):
    register_local_zod(browser)
    before = read_db_state(lab, sid, tid)
    events_before = read_host_events(browser)
    res = run_frame_raw(browser, "host", "writeMessage", {"value": ZOD_VALID_VALUE, "refresh": "none"})
    if not res.get("error"):
        raise AssertionError("web zod registered write unexpectedly succeeded: " + redact(str(res)))
    time.sleep(0.25)
    if read_db_state(lab, sid, tid) != before:
        raise AssertionError("web zod registered write changed stored state")
    if read_host_events(browser) != events_before:
        raise AssertionError("web zod registered write emitted commit event")
    assert_session_snapshot_unchanged(lab, sid, tid, baseline, "web zod isolation")
    return True


def run_web(lab, card_id):
    browser = lab.browser
    fails = []
    model_before = lab.mock.requests
    session = prepare_live(lab, card_id)
    sid, tid = session["sessionId"], session["turnId"]
    baseline = read_db_state(lab, sid, tid)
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
    attempt(fails, "web local vendor Zod registered write stays denied", lambda: verify_web_zod(
        browser, lab, sid, tid, baseline))
    attempt(fails, "web Mvu.parseMessage and draft replace denied", lambda: verify_web_mvu_parse(
        browser, lab, sid, tid, baseline))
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
