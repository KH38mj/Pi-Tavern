#!/usr/bin/env python3
"""Browser regression for the memory long-scroll context budget panel.

Uses an isolated ptdev Lab server/browser, a synthetic fixture and the real
memory panel UI. Verifies the contextWindow/contextRetry contract fields,
copy wording, validation, persistence across a normal settings save, reset
after changing model/endpoint, and the narrow-screen layout.

  python scripts/test-budget-panel.py
  python scripts/test-budget-panel.py --binary dist/pt-dev.exe --desktop
"""
import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import Lab  # noqa: E402


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptbudget-build-")
    out = Path(tmp) / "pi-tavern-budget.exe"
    env = dict(os.environ, CGO_ENABLED="0", PI_OFFLINE="1")
    proc = subprocess.run(
        ["go", "build", "-trimpath", "-o", str(out), "./cmd/pi-tavern"],
        cwd=str(ROOT), env=env, capture_output=True, text=True,
    )
    if proc.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("go build failed: " + redact((proc.stderr or proc.stdout)[-800:]))
    return out, tmp


def set_value(browser, selector, value):
    browser.js(
        "(()=>{const el=document.querySelector(%s);if(!el)throw new Error('missing %s');"
        "el.value=%s;el.dispatchEvent(new Event('input',{bubbles:true}));"
        "el.dispatchEvent(new Event('change',{bubbles:true}));return true;})()"
        % (json.dumps(selector), selector, json.dumps(str(value)))
    )


def set_checked(browser, selector, checked):
    browser.js(
        "(()=>{const el=document.querySelector(%s);if(!el)throw new Error('missing %s');"
        "el.checked=%s;el.dispatchEvent(new Event('change',{bubbles:true}));return true;})()"
        % (json.dumps(selector), selector, "true" if checked else "false")
    )


def read_settings(lab):
    data = lab.api("settings")
    return data.get("settings") or {}


def wait_settings(lab, predicate, timeout=6.0):
    latest = {}
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            latest = read_settings(lab)
            if predicate(latest):
                return latest, True
        except Exception:
            pass
        time.sleep(0.2)
    try:
        latest = read_settings(lab)
    except Exception:
        pass
    return latest, bool(predicate(latest))


def open_memory_panel(browser):
    browser.js(
        "(()=>{const tab=document.querySelector('.tab-btn[data-tab=\"memory\"]');"
        "if(tab)tab.click();const d=document.querySelector('.mem-cfg-details');"
        "if(d)d.open=true;return true;})()"
    )
    browser.until(
        "!document.querySelector('#panelMemory').hidden && "
        "!!document.querySelector('.mem-cfg-details').open && "
        "!!document.querySelector('#btnSaveMagicCfg')",
        "memory budget panel expanded",
        12,
    )


def save_policy(browser):
    browser.js("document.querySelector('#btnSaveMagicCfg').click(); true")


def open_settings_modal(browser):
    browser.js("document.querySelector('#btnOpenSettings').click(); true")
    browser.until(
        "!document.querySelector('#settingsModal').hidden && "
        "document.querySelector('#cfgBaseUrl').value.length > 0 && "
        "document.querySelector('#cfgDefaultModel').options.length > 0",
        "settings modal loaded",
        12,
    )
    time.sleep(0.25)


def save_settings_modal(browser):
    browser.js("document.querySelector('#btnSaveSettings').click(); true")
    browser.until("document.querySelector('#settingsModal').hidden", "settings modal saved", 12)


def check_copy_and_defaults(browser):
    failures = []
    state = browser.js(
        "(()=>{const details=document.querySelector('.mem-cfg-details');"
        "const panel=document.querySelector('#panelMemory');"
        "const win=document.querySelector('#memContextWindowInput');"
        "const retry=document.querySelector('#memContextRetryInput');"
        "const btn=document.querySelector('#btnSaveMagicCfg');"
        "return {text:(details?details.textContent:'')+' '+(panel?panel.textContent:''),"
        "hasWin:!!win,hasRetry:!!retry,retryType:retry&&retry.type,retryChecked:!!(retry&&retry.checked),"
        "winMin:win&&win.min,winMax:win&&win.max,winType:win&&win.type,"
        "btnText:btn?btn.textContent.trim():''};})()"
    )
    text = state.get("text", "")
    required = ["未知", "预估", "额外请求", "费用", "更换模型", "重新设置", "默认关", "保存策略"]
    for phrase in required:
        if phrase not in text:
            failures.append("copy missing: " + phrase)
    for banned in ("90%", "锁住", "KV 缓存"):
        if banned in text:
            failures.append("exaggerated copy remains: " + banned)
    if "不是上下文预算硬上限" not in text:
        failures.append("hot-window hard-cap clarification missing")
    if not state.get("hasWin") or state.get("winType") != "number":
        failures.append("memContextWindowInput missing or not a number input")
    else:
        if str(state.get("winMin")) != "0" or str(state.get("winMax")) != "10000000":
            failures.append("context window min/max not 0..10000000: %s..%s" % (state.get("winMin"), state.get("winMax")))
    if not state.get("hasRetry") or state.get("retryType") != "checkbox":
        failures.append("memContextRetryInput missing or not a checkbox")
    elif state.get("retryChecked"):
        failures.append("contextRetry checkbox is not default-off")
    if state.get("btnText") != "保存策略":
        failures.append("save policy button label changed: " + str(state.get("btnText")))
    return failures


def check_invalid_rejected(browser, lab):
    failures = []
    before = read_settings(lab)
    set_value(browser, "#memContextWindowInput", "1023")
    save_policy(browser)
    try:
        browser.until(
            "!document.getElementById('toastBar').hidden && "
            "document.getElementById('toastBar').textContent.includes('上下文窗口')",
            "invalid context window rejected in UI",
            4,
        )
    except Exception as exc:
        failures.append("invalid 1023 did not show validation toast: " + redact(str(exc)))
    time.sleep(0.15)
    after = read_settings(lab)
    for key in ("contextWindow", "contextRetry", "hotWindowTurns", "rollupChunkTurns"):
        if before.get(key) != after.get(key):
            failures.append("invalid save mutated %s: %r -> %r" % (key, before.get(key), after.get(key)))
    return failures


def check_policy_save(browser, lab):
    failures = []
    set_value(browser, "#memHotTurnsInput", "26")
    set_value(browser, "#memChunkTurnsInput", "12")
    set_value(browser, "#memContextWindowInput", "128000")
    set_checked(browser, "#memContextRetryInput", True)
    save_policy(browser)
    settings, ok = wait_settings(
        lab,
        lambda s: s.get("hotWindowTurns") == 26
        and s.get("rollupChunkTurns") == 12
        and s.get("contextWindow") == 128000
        and s.get("contextRetry") is True,
    )
    if not ok:
        failures.append(
            "policy save did not persist contract fields: hot=%r chunk=%r contextWindow=%r contextRetry=%r"
            % (
                settings.get("hotWindowTurns"),
                settings.get("rollupChunkTurns"),
                settings.get("contextWindow"),
                settings.get("contextRetry"),
            )
        )
    return failures


def check_normal_settings_save_preserves(browser, lab):
    failures = []
    open_settings_modal(browser)
    save_settings_modal(browser)
    settings = read_settings(lab)
    if settings.get("contextWindow") != 128000 or settings.get("contextRetry") is not True:
        failures.append(
            "normal settings save cleared budget fields: contextWindow=%r contextRetry=%r"
            % (settings.get("contextWindow"), settings.get("contextRetry"))
        )
    return failures


def check_model_switch_resets(browser, lab):
    failures = []
    cur = read_settings(lab)
    payload = {
        "runtimeMode": "direct",
        "runtimeSource": cur.get("runtimeSource") or "auto",
        "runtimePolicyVersion": 1,
        "providerType": cur.get("providerType") or "openai",
        "baseUrl": cur.get("baseUrl") or "",
        "apiKey": "",
        "defaultModel": "ptdev",
        "models": ["ptdev", "ptdev-alt"],
        "temperature": cur.get("temperature", 0.85),
        "userName": cur.get("userName") or "Player",
        "thinkingLevel": cur.get("thinkingLevel") or "",
        "userPersona": cur.get("userPersona") or "",
        "activePresetName": cur.get("activePresetName") or "",
        "stylePrompt": cur.get("stylePrompt") or "",
        "enableZhuyinCodec": bool(cur.get("enableZhuyinCodec")),
        "cardScriptPolicy": cur.get("cardScriptPolicy") or "sandboxed",
        "magicContextEnabled": bool(cur.get("magicContextEnabled", True)),
        "hotWindowTurns": 26,
        "rollupChunkTurns": 12,
        "summaryModel": cur.get("summaryModel") or "",
        "contextWindow": 128000,
        "contextRetry": True,
    }
    lab.api("settings", payload)
    wait_settings(lab, lambda s: s.get("contextWindow") == 128000 and s.get("contextRetry") is True, timeout=3)

    open_settings_modal(browser)
    set_value(browser, "#cfgDefaultModel", "ptdev-alt")
    save_settings_modal(browser)
    settings = read_settings(lab)
    if settings.get("defaultModel") != "ptdev-alt":
        failures.append("model switch did not save defaultModel: %r" % (settings.get("defaultModel"),))
    if settings.get("contextWindow") not in (0, None) or settings.get("contextRetry") is not False:
        failures.append(
            "old budget values written back after model switch: contextWindow=%r contextRetry=%r"
            % (settings.get("contextWindow"), settings.get("contextRetry"))
        )
    return failures


def check_narrow_layout(browser):
    failures = []
    browser.call(
        "Emulation.setDeviceMetricsOverride",
        width=390, height=844, deviceScaleFactor=1, mobile=False,
    )
    try:
        time.sleep(0.3)
        browser.js(
            "(()=>{const tab=document.querySelector('.tab-btn[data-tab=\"memory\"]');"
            "if(tab)tab.click();const d=document.querySelector('.mem-cfg-details');if(d)d.open=true;return true;})()"
        )
        time.sleep(0.2)
        info = browser.js(
            "(()=>{const grid=document.querySelector('.mem-cfg-grid');"
            "if(!grid)return {missing:true};"
            "const style=getComputedStyle(grid);"
            "return {cols:style.gridTemplateColumns.split(' ').filter(Boolean).length,"
            "scrollWidth:grid.scrollWidth,clientWidth:grid.clientWidth,"
            "gridRight:grid.getBoundingClientRect().right,"
            "viewWidth:document.documentElement.clientWidth,"
            "checkRight:document.querySelector('.mem-cfg-check').getBoundingClientRect().right};})()"
        )
        if info.get("missing"):
            failures.append("narrow check: .mem-cfg-grid missing")
        else:
            if info.get("cols") != 1:
                failures.append("narrow layout not single column: cols=%r" % (info.get("cols"),))
            if info.get("scrollWidth", 0) > info.get("clientWidth", 0) + 1:
                failures.append(
                    "narrow layout overflows grid: scroll=%r client=%r"
                    % (info.get("scrollWidth"), info.get("clientWidth"))
                )
            if info.get("checkRight", 0) > info.get("viewWidth", 0) + 1:
                failures.append(
                    "narrow retry checkbox exceeds viewport: right=%r view=%r"
                    % (info.get("checkRight"), info.get("viewWidth"))
                )
    finally:
        browser.call("Emulation.clearDeviceMetricsOverride")
    return failures


def run(binary, desktop=False):
    failures = []
    cases = {}
    with Lab(binary, desktop=desktop) as lab:
        fixture = fixtures.create(lab.api, "cafe")
        fixtures.open_fixture(lab.browser, fixture)
        browser = lab.browser
        open_memory_panel(browser)

        def record(name, fn):
            try:
                found = fn()
            except Exception as exc:
                found = ["exception: " + redact("%s: %s" % (type(exc).__name__, exc))]
            cases[name] = "ok" if not found else "failed"
            for item in found:
                failures.append(name + ": " + item)

        record("copy-and-defaults", lambda: check_copy_and_defaults(browser))
        record("invalid-window-rejected", lambda: check_invalid_rejected(browser, lab))
        record("policy-save", lambda: check_policy_save(browser, lab))
        record("normal-settings-save-preserves", lambda: check_normal_settings_save_preserves(browser, lab))
        record("model-switch-resets", lambda: check_model_switch_resets(browser, lab))
        record("narrow-layout", lambda: check_narrow_layout(browser))
    return {
        "ok": not failures,
        "cases": cases,
        "failures": [redact(item) for item in failures],
    }


def main():
    parser = argparse.ArgumentParser(description="Memory long-scroll context budget panel UI regression")
    parser.add_argument("--binary", help="existing pi-tavern binary; builds a temp binary when omitted")
    parser.add_argument("--desktop", action="store_true", help="use desktop WebView2 instead of headless Edge")
    args = parser.parse_args()

    built_tmp = None
    binary = args.binary
    try:
        if not binary:
            binary, built_tmp = build_binary()
        result = run(binary, desktop=args.desktop)
    except Exception as exc:
        result = {"ok": False, "cases": {}, "failures": [redact("%s: %s" % (type(exc).__name__, exc))]}
    finally:
        if built_tmp:
            shutil.rmtree(built_tmp, ignore_errors=True)
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
