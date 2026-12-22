#!/usr/bin/env python3
"""COMP-4 card-script bridge policy live regression against ptdev Lab.

Drives the real settings UI, script host, inline panel and synthetic upstream
through an isolated data dir. No real data, cards, credentials or networks.
"""
import argparse
import hashlib
import json
import os
import shutil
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

CARD_NAME = "PTDev Bridge Policy"
MARKER = "PTBRIDGE_CARD_GREETING"
PANEL_TITLE = "Bridge Panel"
CARD_BUTTON = "BRIDGE-BTN"
VAR_READY = "SYNC_PROBE"

PANEL_HTML = """<!DOCTYPE html><html><head><meta charset="utf-8"><title>Bridge Panel</title></head>
<body><div id="panel">BRIDGE-PANEL-ALIVE</div><script>
(() => {
  const seen = new Set();
  const report = (id, value, error) => parent.postMessage({type:'pt-test-panel-result', id, value, error}, '*');
  window.addEventListener('message', async e => {
    const d = e.data;
    if (!d || d.type !== 'pt-panel-run' || seen.has(d.id)) return;
    seen.add(d.id);
    let value, error;
    try {
      if (d.op === 'ping') value = 'pong';
      else if (d.op === 'vars') {
        window.insertOrAssignVariables({panelProbe: d.arg}, {type:'chat'});
        value = true;
      } else if (d.op === 'worldbook') {
        const entries = await window.TavernHelper.getLorebookEntries();
        const first = entries[0] || {uid: '0'};
        await window.TavernHelper.setLorebookEntries([Object.assign({}, first, {content: d.arg})]);
        const now = await window.TavernHelper.getLorebookEntries();
        value = now.some(x => x.content === d.arg);
      }
    } catch (err) { error = String(err && err.message || err); }
    report(d.id, value, error);
  });
})();
</script></body></html>"""

SCRIPT_JS = r"""
(() => {
  const seen = new Set();
  const report = (id, value, error) => parent.postMessage({type:'pt-test-result', id, value, error}, '*');
  const handle = async (op, arg) => {
    if (op === 'ping') return 'pong';
    if (op === 'send') return await window.sendTavernMessage(arg);
    if (op === 'unrecognized') { parent.postMessage({type: 'pi-tavern-' + arg}, '*'); return true; }
    if (op === 'trigger') return await window.generate({});
    if (op === 'generateRaw') return await window.generateRaw({prompt: arg});
    if (op === 'slash') return await window.triggerSlash(arg);
    if (op === 'createUser') return await window.createChatMessages([{role:'user', message: arg}]);
    if (op === 'setLatest') return await window.setChatMessages([{message_id: window.getLastMessageId(), message: arg}]);
    if (op === 'deleteLatest') return await window.deleteChatMessages([window.getLastMessageId()]);
    if (op === 'vars') { window.insertOrAssignVariables({scriptProbe: arg}, {type:'chat'}); return true; }
    if (op === 'worldbook') {
      const entries = await window.getLorebookEntries();
      if (!entries.length) throw new Error('no lore entry');
      await window.setLorebookEntries([Object.assign({}, entries[0], {content: arg})]);
      const now = await window.getLorebookEntries();
      return now.some(x => x.content === arg);
    }
    if (op === 'buttons') { window.replaceScriptButtons([{name: arg, visible: true}]); return true; }
    return null;
  };
  window.addEventListener('message', async e => {
    const d = e.data;
    if (!d || d.type !== 'pt-test-run' || seen.has(d.id)) return;
    seen.add(d.id);
    if (d.op === 'delayedSendTagged') {
      report(d.id, 'scheduled');
      parent.postMessage({type:'pt-test-started', id: d.arg.id}, '*');
      setTimeout(() => { window.sendTavernMessage(d.arg.text); }, 2000);
      return;
    }
    let value, error;
    try { value = await handle(d.op, d.arg); }
    catch (err) { error = String(err && err.message || err); }
    report(d.id, value, error);
  });
})();
"""

CARD = {
    "spec": "chara_card_v2",
    "spec_version": "2.0",
    "data": {
        "name": CARD_NAME,
        "description": "Synthetic COMP-4 bridge policy card.",
        "personality": "Calm.",
        "scenario": "Bridge policy test",
        "first_mes": MARKER + "\n\n```html\n" + PANEL_HTML + "\n```",
        "mes_example": "",
        "creator_notes": "Synthetic fixture; no real card content.",
        "system_prompt": "",
        "post_history_instructions": "",
        "alternate_greetings": [],
        "tags": ["ptdev", "synthetic"],
        "creator": "ptdev",
        "character_version": "1.0",
        "character_book": {
            "name": CARD_NAME,
            "entries": [{
                "id": 0, "uid": "0", "keys": ["coffee"], "secondary_keys": [],
                "content": "ORIGINAL_BRIDGE_LORE", "enabled": True,
                "constant": False, "selective": False, "comment": "Bridge Lore",
                "position": "before_char",
            }],
        },
        "extensions": {
            "tavern_helper": {
                "scripts": [{
                    "type": "script", "id": "bridge-policy-script", "name": "Bridge Policy Script",
                    "content": SCRIPT_JS, "enabled": True,
                    "button": {"enabled": True, "buttons": [{"name": CARD_BUTTON, "visible": True}]},
                }],
                "variables": {},
            }
        },
    },
}


def attempt(fails, label, fn):
    try:
        return fn()
    except Exception as exc:
        fails.append(f"{label}: {redact(str(exc))}")
        return None


def upload_card(lab):
    boundary = "----ptbridge" + uuid.uuid4().hex
    payload = json.dumps(CARD, ensure_ascii=False).encode("utf-8")
    head = ("--" + boundary + "\r\n"
            "Content-Disposition: form-data; name=\"files\"; filename=\"ptbridge.json\"\r\n"
            "Content-Type: application/json\r\n\r\n").encode("utf-8")
    tail = ("\r\n--" + boundary + "--\r\n").encode("utf-8")
    with lab.request("cards/upload", head + payload + tail,
                     {"Content-Type": "multipart/form-data; boundary=" + boundary}) as resp:
        result = json.load(resp)
    found = next((c for c in (result.get("imported") or []) if c.get("name") == CARD_NAME), None)
    if not found:
        raise AssertionError("synthetic bridge card upload failed")
    return found["id"]


def create_session(lab, card_id, title):
    created = lab.api("sessions", {"cardId": card_id, "title": title, "greetingIndex": 0, "ephemeral": False})
    sid = (created.get("session") or {}).get("id")
    if not sid:
        raise AssertionError("session create failed")
    return sid


def session_detail(lab, sid):
    return lab.api("sessions/detail?id=" + sid)


def turn_texts(lab, sid):
    return [str(t.get("content") or "") for t in (session_detail(lab, sid).get("turns") or [])]


def session_field(lab, sid, field):
    return str((session_detail(lab, sid).get("session") or {}).get(field) or "")


def open_settings_loaded(browser, lab):
    browser.js("""(() => {
      if (!window.__ptSettingsFetchHooked) {
        window.__ptSettingsFetchHooked = true;
        window.__ptSettingsFetchMark = 0;
        const real = window.fetch.bind(window);
        window.fetch = async (...args) => {
          const res = await real(...args);
          if (String(args[0] || '').includes('/api/settings') && !String(args[0] || '').includes('/api/settings/')) {
            setTimeout(() => { window.__ptSettingsFetchMark++; }, 60);
          }
          return res;
        };
      }
      window.__ptSettingsFetchBefore = window.__ptSettingsFetchMark;
      document.querySelector('#btnOpenSettings').click();
      return true;
    })()""")
    browser.until(
        "window.__ptSettingsFetchMark > window.__ptSettingsFetchBefore && "
        "!document.querySelector('#settingsModal').hidden && "
        "document.querySelector('#cfgBaseUrl').value === " + json.dumps(lab.endpoint),
        "settings loaded", 12)


def save_policy_click(browser, lab, value):
    browser.js("""(() => {
      const sel = document.querySelector('#cfgCardScriptPolicy');
      sel.value = %s;
      sel.dispatchEvent(new Event('input', {bubbles: true}));
      sel.dispatchEvent(new Event('change', {bubbles: true}));
      document.querySelector('#btnSaveSettings').click();
      return true;
    })()""" % json.dumps(value))
    deadline = time.time() + 12
    while time.time() < deadline:
        if saved_policy(lab) == value:
            break
        time.sleep(0.08)
    else:
        raise AssertionError(f"settings UI did not persist cardScriptPolicy={value}")
    browser.until("document.querySelector('#settingsModal').hidden", "settings closed", 8)


def saved_policy(lab):
    payload = lab.api("settings") or {}
    settings = payload.get("settings") if isinstance(payload.get("settings"), dict) else payload
    return settings.get("cardScriptPolicy")


def set_policy_ui(browser, lab, value):
    open_settings_loaded(browser, lab)
    save_policy_click(browser, lab, value)


def install_probe(browser):
    browser.js("""(() => {
      window.__ptBridgeTest = {results: {}, started: {}};
      window.addEventListener('message', e => {
        const d = e.data;
        if (!d) return;
        if (d.type === 'pt-test-result' || d.type === 'pt-test-panel-result') window.__ptBridgeTest.results[d.id] = d;
        if (d.type === 'pt-test-started') window.__ptBridgeTest.started[d.id] = true;
      });
      return true;
    })()""")


def run_frame(browser, kind, op, arg=None, timeout=15):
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
        try:
            browser.js(send)
        except Exception:
            pass
        poll_end = min(deadline, time.time() + 0.45)
        while time.time() < poll_end:
            try:
                res = browser.js("window.__ptBridgeTest?.results[%s] || null" % json.dumps(rid))
            except Exception:
                res = None
            if res:
                if res.get("error"):
                    raise AssertionError(f"{kind} {op} failed: {res.get('error')}")
                return res.get("value")
            time.sleep(0.06)
    raise AssertionError(f"{kind} {op} timed out")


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


def wait_requests(lab, target, timeout=10):
    wait_until(lambda: lab.mock.requests >= target, f"upstream requests >= {target}", timeout)


def wait_settled(browser, timeout=12):
    browser.until("!document.querySelector('#btnSend')?.textContent.includes('停止')", "send settled", timeout)


def click_thread(browser, title):
    browser.js("""(() => {
      const b = [...document.querySelectorAll('.thread-title')].find(x => x.textContent.trim() === %s);
      if (!b) return false;
      b.click();
      return true;
    })()""" % json.dumps(title))
    browser.until(
        "[...document.querySelectorAll('.thread-item.is-active .thread-title')]"
        ".some(x => x.textContent.trim() === %s)" % json.dumps(title),
        "active thread " + title, 12)


def audit_entries(browser):
    return browser.js("window.__ptBridgeAudit || []") or []


def run_case(lab, card_id):
    browser = lab.browser
    fails = []
    tag = uuid.uuid4().hex[:6]
    title_a = "ptbridge-a-" + tag
    title_b = "ptbridge-b-" + tag
    sid_a = create_session(lab, card_id, title_a)
    sid_b = create_session(lab, card_id, title_b)
    fixtures.open_fixture(browser, {"name": "bridge", "title": title_a, "marker": MARKER})
    install_probe(browser)
    wait_until(lambda: browser.js("!!document.querySelector('#scriptHostFrame')?.srcdoc"), "script host mounted")
    wait_until(lambda: browser.js("!!document.querySelector('#messageList iframe[title=\"%s\"]')" % PANEL_TITLE),
               "inline panel mounted")
    wait_until(lambda: browser.js(
        "document.querySelector('#scriptButtonsBar')?.textContent.includes(%s)" % json.dumps(CARD_BUTTON)),
        "initial script button", 12)
    attempt(fails, "host ping", lambda: run_frame(browser, "host", "ping", timeout=8))
    attempt(fails, "panel ping", lambda: run_frame(browser, "panel", "ping", timeout=8))

    # --- Sandboxed (default): every paid script-host path must stay local. ---
    run_frame(browser, "host", "unrecognized", "SYNTHETIC-TYPE-MARKER")
    baseline = lab.mock.requests
    blocked_results = {}
    for op, arg, key in (
            ("send", "SECRET-SANDBOX-SEND", "send"),
            ("trigger", None, "trigger"),
            ("generateRaw", "SECRET-SANDBOX-RAW", "generateRaw"),
            ("slash", "/send SECRET-SANDBOX-SLASH", "slashSend"),
            ("slash", "/sendas Cafe hello", "slashSendAs"),
            ("slash", "/continue", "slashContinue"),
            ("slash", "/trigger | /echo test", "slashTrigger"),
            ("slash", "/continue|/echo test", "slashContinueChain"),
    ):
        def call(op=op, arg=arg, key=key):
            value = run_frame(browser, "host", op, arg)
            blocked_results[key] = value
            wait_settled(browser, 4)
            return value
        attempt(fails, f"sandboxed {op}", call)
    for key, value in blocked_results.items():
        if not (isinstance(value, dict) and value.get("blocked") is True and value.get("ok") is False):
            fails.append(f"sandboxed {key} was not blocked with a denied ack: {redact(json.dumps(value, ensure_ascii=False)[:160])}")
    # create-msgs + user persists the local turn but must not schedule an LLM trigger.
    before_user = len(turn_texts(lab, sid_a))
    created = attempt(fails, "sandboxed createUser", lambda: run_frame(browser, "host", "createUser", "SANDBOX-USER-SECRET"))
    if isinstance(created, dict) and created.get("blocked") is True:
        fails.append("sandboxed script-host create-msgs was blocked instead of preserving local CRUD")
    time.sleep(0.9)
    if lab.mock.requests != baseline:
        fails.append(f"sandboxed script-host paid paths reached upstream ({lab.mock.requests - baseline} requests)")
    if not any("SANDBOX-USER-SECRET" in t for t in turn_texts(lab, sid_a)):
        fails.append("sandboxed script-host user message was not persisted locally")
    elif len(turn_texts(lab, sid_a)) != before_user + 1:
        fails.append("sandboxed script-host user message changed turn count unexpectedly")

    audit = audit_entries(browser)
    caps = {(e.get("role"), e.get("capability")) for e in audit}
    for expected in (("script-host", "llm.send"), ("script-host", "llm.trigger"),
                     ("script-host", "llm.generate_raw"), ("script-host", "llm.slash"),
                     ("script-host", "llm.implicit_trigger")):
        if expected not in caps:
            fails.append(f"missing fixed audit category {expected}")
    fixed_keys = {"time", "sessionId", "role", "type", "capability", "detail"}
    for entry in audit:
        if set(entry.keys()) != fixed_keys:
            fails.append("bridge audit entry has non-fixed fields")
            break
    audit_dump = json.dumps(audit, ensure_ascii=False)
    for secret in ("SYNTHETIC-TYPE-MARKER", "SECRET-SANDBOX-SEND", "SECRET-SANDBOX-RAW", "SECRET-SANDBOX-SLASH", "SANDBOX-USER-SECRET"):
        if secret in audit_dump:
            fails.append("bridge audit leaked script content")

    # --- Preserved sandboxed positive capabilities. ---
    reply = attempt(fails, "host edit msg", lambda: run_frame(browser, "host", "setLatest", "SANDBOX-USER-EDITED"))
    if not reply:
        fails.append("sandboxed script-host setChatMessages failed")
    wait_until(lambda: any("SANDBOX-USER-EDITED" in t for t in turn_texts(lab, sid_a)), "edited msg persisted", 6)
    attempt(fails, "host delete msg", lambda: run_frame(browser, "host", "deleteLatest"))
    wait_until(lambda: all("SANDBOX-USER-EDITED" not in t for t in turn_texts(lab, sid_a)), "deleted msg removed", 6)
    attempt(fails, "host vars", lambda: run_frame(browser, "host", "vars", "HOST_VAR_OK"))
    wait_until(lambda: "HOST_VAR_OK" in session_field(lab, sid_a, "varsJson"), "host vars persisted", 6)
    lore_result = attempt(fails, "host worldbook", lambda: run_frame(browser, "host", "worldbook", "HOST_LORE_OK"))
    if not lore_result:
        fails.append("sandboxed script-host worldbook update did not succeed")
    wait_until(lambda: "HOST_LORE_OK" in session_field(lab, sid_a, "loreOverridesJson"), "host lore persisted", 6)
    attempt(fails, "host buttons", lambda: run_frame(browser, "host", "buttons", "BRIDGE-BTN-2"))
    wait_until(lambda: browser.js("document.querySelector('#scriptButtonsBar')?.textContent.includes('BRIDGE-BTN-2')"),
               "script button update", 6)
    attempt(fails, "panel vars", lambda: run_frame(browser, "panel", "vars", "PANEL_VAR_OK"))
    wait_until(lambda: "PANEL_VAR_OK" in session_field(lab, sid_a, "varsJson"), "panel vars persisted", 6)
    attempt(fails, "panel worldbook denied", lambda: run_frame(browser, "panel", "worldbook", "PANEL_LORE_BAD"))
    time.sleep(0.2)
    if "PANEL_LORE_BAD" in session_field(lab, sid_a, "loreOverridesJson"):
        fails.append("sandboxed inline panel changed worldbook overrides")
    panel_audit = audit_entries(browser)
    if not any(e.get("role") == "inline-frame" and e.get("capability") == "bridge.worldbook-update"
               for e in panel_audit):
        fails.append("sandboxed inline panel worldbook denial missing from fixed audit")
    if lab.mock.requests != baseline:
        fails.append("sandboxed non-LLM positive capabilities reached upstream")

    # --- Trusted via real settings UI: explicit authorization enables paid paths. ---
    attempt(fails, "set trusted UI", lambda: set_policy_ui(browser, lab, "trusted"))
    r0 = lab.mock.requests
    trusted_send = attempt(fails, "trusted send", lambda: run_frame(browser, "host", "send", "TRUSTED-SEND-OK"))
    if trusted_send is not True:
        fails.append("trusted send ack was not accepted")
    wait_requests(lab, r0 + 1)
    wait_settled(browser)
    attempt(fails, "trusted trigger", lambda: run_frame(browser, "host", "trigger"))
    wait_requests(lab, r0 + 2)
    wait_settled(browser)
    raw = attempt(fails, "trusted generateRaw", lambda: run_frame(browser, "host", "generateRaw", "TRUSTED-RAW-OK"))
    if not isinstance(raw, str) or not raw:
        fails.append("trusted generateRaw returned no text")
    wait_requests(lab, r0 + 3)
    attempt(fails, "trusted slash send", lambda: run_frame(browser, "host", "slash", "/send TRUSTED-SLASH-OK"))
    wait_requests(lab, r0 + 4)
    wait_settled(browser)
    attempt(fails, "trusted implicit user", lambda: run_frame(browser, "host", "createUser", "TRUSTED-IMPLICIT-OK"))
    wait_requests(lab, r0 + 5, 8)
    wait_settled(browser)
    if lab.mock.requests != r0 + 5:
        fails.append(f"trusted authorized paths made {lab.mock.requests - r0} requests instead of 5")

    # --- Revocation: in-flight 400ms implicit timer must not fire after revoke. ---
    open_settings_loaded(browser, lab)
    if browser.js("document.querySelector('#cfgCardScriptPolicy').value") != "trusted":
        fails.append("settings UI did not show trusted before revocation")
    browser.js("""(() => {
      const sel = document.querySelector('#cfgCardScriptPolicy');
      sel.value = 'sandboxed';
      sel.dispatchEvent(new Event('input', {bubbles: true}));
      sel.dispatchEvent(new Event('change', {bubbles: true}));
      return true;
    })()""")
    revoke_r = lab.mock.requests
    attempt(fails, "revoke createUser", lambda: run_frame(browser, "host", "createUser", "REVOKE-400MS-USER"))
    browser.js("document.querySelector('#btnSaveSettings').click(); true")
    wait_until(lambda: saved_policy(lab) == "sandboxed", "policy revoked", 8)
    time.sleep(0.9)
    if lab.mock.requests != revoke_r:
        fails.append("revoked 400ms implicit trigger still reached upstream")
    if not any("REVOKE-400MS-USER" in t for t in turn_texts(lab, sid_a)):
        fails.append("revoked session create-msgs no longer preserved local message")

    # --- Revocation: delayed already-mounted callback from a live script host. ---
    attempt(fails, "set trusted again", lambda: set_policy_ui(browser, lab, "trusted"))
    delay_id = "delay-" + uuid.uuid4().hex[:8]
    attempt(fails, "schedule delayed send", lambda: run_frame(browser, "host", "delayedSendTagged",
                                                             {"id": delay_id, "text": "SECRET-REVOKED-DELAY"}))
    wait_until(lambda: browser.js("!!window.__ptBridgeTest?.started[%s]" % json.dumps(delay_id)),
               "delayed send armed", 6)
    attempt(fails, "revoke while callback mounted", lambda: set_policy_ui(browser, lab, "sandboxed"))
    before_delay = lab.mock.requests
    time.sleep(2.2)
    if lab.mock.requests != before_delay:
        fails.append("already-mounted delayed callback fired after revocation")
    if any("SECRET-REVOKED-DELAY" in t for t in turn_texts(lab, sid_a)):
        fails.append("revoked delayed callback appended transcript content")

    # --- Cross-session stale 400ms implicit timer must not leak into session B. ---
    attempt(fails, "set trusted cross-session", lambda: set_policy_ui(browser, lab, "trusted"))
    cross_r = lab.mock.requests
    attempt(fails, "cross-session createUser", lambda: run_frame(browser, "host", "createUser", "CROSS-SESSION-USER"))
    click_thread(browser, title_b)
    time.sleep(0.9)
    if lab.mock.requests != cross_r:
        fails.append("cross-session stale 400ms implicit trigger reached upstream")
    if any("CROSS-SESSION-USER" in t for t in turn_texts(lab, sid_b)):
        fails.append("cross-session stale message leaked into session B")

    # --- Manual chat still works under the default sandboxed policy. ---
    attempt(fails, "restore sandboxed", lambda: set_policy_ui(browser, lab, "sandboxed"))
    manual_r = lab.mock.requests
    prompt = "PTBRIDGE-MANUAL-OK"
    browser.js("""(() => {
      const input = document.querySelector('#composerInput');
      input.value = %s;
      input.dispatchEvent(new Event('input', {bubbles: true}));
      document.querySelector('#btnSend').click();
      return true;
    })()""" % json.dumps(prompt))
    attempt(fails, "manual request count", lambda: wait_requests(lab, manual_r + 1))
    wait_settled(browser)
    if not any(prompt in t for t in turn_texts(lab, sid_b)):
        fails.append("manual composer message did not land in session B")
    if lab.mock.requests != manual_r + 1:
        fails.append("manual chat did not produce exactly one upstream request")
    return fails


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptbridge-build-")
    out = Path(tmp) / "pi-tavern-bridge.exe"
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
            fails = run_case(lab, card_id)
        result = {
            "ok": not fails,
            "suite": "COMP-4 bridge policy live regression",
            "mode": "desktop" if args.desktop else "headless-edge",
            "binary": {"provided": bool(args.binary), "sha256": sha},
            "failures": fails,
        }
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
        return 0 if result["ok"] else 1
    except Exception as exc:
        print(json.dumps({"ok": False, "suite": "COMP-4 bridge policy live regression",
                          "error": redact(str(exc))}, ensure_ascii=False, separators=(",", ":")))
        return 1
    finally:
        if build_dir:
            shutil.rmtree(build_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
