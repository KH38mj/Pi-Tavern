#!/usr/bin/env python3
"""COMP-2: four live interfaces against one synthetic legacy coffee-shop card.

Runs the real ptdev Lab (headless Edge or --desktop WebView) with isolated data
dirs, the synthetic card from ptdev.legacy_fixture and the local fake upstream.
Every interaction is a trusted CDP/browser pointer click or background script
button; business functions are not called directly. Output is one redacted JSON
document.
"""
import argparse
import hashlib
import json
import re
import sys
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures, legacy_fixture as lf  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import Lab  # noqa: E402

VW, VH = 1440, 900
SAFE_TOP = 0.18
SAFE_BOTTOM = 0.84


def q(value):
    return json.dumps(value)


def sha256(self_path):
    digest = hashlib.sha256()
    with open(self_path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


COLLECTOR_JS = r"""(function(){
  if (!window.__ptLegacyCollectorInstalled) {
    window.__ptLegacyCollectorInstalled = true;
    window.addEventListener('message', function(e){
      var d = e.data;
      if (!d || d.type !== 'pi-tavern-relay-event') return;
      var raw = Array.isArray(d.args) ? d.args[0] : '';
      if (typeof raw !== 'string') return;
      var data = null;
      try { data = JSON.parse(raw); } catch (err) { return; }
      var st = window.__ptLegacyState;
      if (!st || !data || !data.token) return;
      if (d.eventName === 'legacy_panel_report' && data.ptLegacy === 'panel') {
        st.panels[data.token] = data;
      } else if (d.eventName === 'legacy_host_probe' && data.ptLegacyHost) {
        st.host[data.token] = data;
      } else {
        return;
      }
      st.reports.push({kind: d.eventName, token: data.token, at: Date.now()});
      if (st.reports.length > 80) st.reports.splice(0, st.reports.length - 80);
    });
  }
  window.__ptLegacyState = {panels: {}, host: {}, reports: []};
  return true;
})()"""

REQUEST_REPORTS_JS = r"""(function(){
  var sent = 0;
  document.querySelectorAll('#messageList iframe.inline-iframe-embed').forEach(function(f){
    try { f.contentWindow.postMessage({ptLegacyCmd: 'report'}, '*'); sent++; } catch (err) {}
  });
  return sent;
})()"""

HOST_CSS_JS = r"""(function(){
  function rect(el){
    if (!el) return null;
    var b = el.getBoundingClientRect();
    return {left: Math.round(b.left), top: Math.round(b.top), width: Math.round(b.width), height: Math.round(b.height)};
  }
  var shell = document.querySelector('#appShell');
  var composer = document.querySelector('#composerForm');
  var input = document.querySelector('#composerInput') || document.querySelector('#composerForm textarea') || document.querySelector('#composerForm input');
  var chips = [].slice.call(document.querySelectorAll('#messageList .msg-prose .custom-legacy-chip, #messageList .msg-prose .legacy-chip'));
  var chipEl = chips.find(function(el){ return (el.textContent || '').indexOf('窗边第二桌') >= 0; }) || null;
  var chipStyle = chipEl ? getComputedStyle(chipEl) : null;
  var hostChips = [].slice.call(document.querySelectorAll('.custom-legacy-chip, .legacy-chip')).filter(function(el){ return !el.closest('.msg-prose'); });
  return {
    bodyBg: getComputedStyle(document.body).backgroundColor,
    bodyColor: getComputedStyle(document.body).color,
    htmlBg: getComputedStyle(document.documentElement).backgroundColor,
    shell: {display: shell ? getComputedStyle(shell).display : '', visibility: shell ? getComputedStyle(shell).visibility : '', rect: rect(shell)},
    composer: {display: composer ? getComputedStyle(composer).display : '', visibility: composer ? getComputedStyle(composer).visibility : '', rect: rect(composer), inputRect: rect(input)},
    hostChipCount: hostChips.length,
    rootPanelLeak: getComputedStyle(document.documentElement).getPropertyValue('--legacy-panel-leak').trim(),
    proseStyleCount: document.querySelectorAll('#messageList .msg-prose style').length,
    proseCssError: document.body.innerText.indexOf('CSS ERROR') >= 0,
    chip: chipEl ? {text: chipEl.textContent.trim(), visible: !!chipEl.getClientRects().length, color: chipStyle.color, fontWeight: chipStyle.fontWeight} : null,
    activePanelFrames: document.querySelectorAll('#messageList iframe.inline-iframe-embed').length,
    theme: shell ? shell.dataset.theme : ''
  };
})()"""

LAYOUT_JS = r"""(function(){
  var viewport = document.querySelector('#messageViewport');
  var list = document.querySelector('#messageList');
  var vr = viewport ? viewport.getBoundingClientRect() : null;
  var lr = list ? list.getBoundingClientRect() : null;
  var iframes = [].slice.call(document.querySelectorAll('#messageList iframe.inline-iframe-embed')).map(function(f){
    var r = f.getBoundingClientRect();
    return {title: f.title, height: Math.round(r.height * 100) / 100, top: Math.round(r.top), bottom: Math.round(r.bottom)};
  });
  var sleep = [].slice.call(document.querySelectorAll('#messageList .inline-iframe-sleep')).map(function(b){
    var r = b.getBoundingClientRect();
    return {text: (b.textContent || '').trim(), top: Math.round(r.top), bottom: Math.round(r.bottom), height: Math.round(r.height)};
  });
  return {
    rows: document.querySelectorAll('#messageList .msg-row').length,
    listHeight: list ? (parseFloat(list.style.height) || Math.round(lr ? lr.height : 0)) : 0,
    iframes: iframes,
    sleepButtons: sleep,
    sleepCount: sleep.length,
    activeCount: iframes.length,
    viewport: vr ? {top: vr.top, bottom: vr.bottom, height: vr.height, scrollTop: viewport.scrollTop, scrollHeight: viewport.scrollHeight, clientHeight: viewport.clientHeight} : null
  };
})()"""


def frame_info_js(title):
    return """(function(){
  var title = %s;
  var frames = [].slice.call(document.querySelectorAll('iframe')).filter(function(f){ return f.title === title && f.isConnected; });
  var f = frames[0] || null;
  var r = f ? f.getBoundingClientRect() : null;
  var viewport = document.querySelector('#messageViewport');
  var vr = viewport ? viewport.getBoundingClientRect() : null;
  return {
    found: !!f,
    count: frames.length,
    rect: r ? {left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height} : null,
    viewport: vr ? {top: vr.top, bottom: vr.bottom, height: vr.height, scrollTop: viewport.scrollTop, scrollHeight: viewport.scrollHeight, clientHeight: viewport.clientHeight} : null
  };
})()""" % q(title)


def target_point_js(title, local_x, local_y):
    return """(function(){
  var title = %s;
  var frames = [].slice.call(document.querySelectorAll('iframe')).filter(function(f){ return f.title === title && f.isConnected; });
  var f = frames[0] || null;
  if (!f) return null;
  var r = f.getBoundingClientRect();
  var viewport = document.querySelector('#messageViewport');
  var vr = viewport ? viewport.getBoundingClientRect() : null;
  return {
    x: r.left + %s,
    y: r.top + %s,
    iframe: {left: r.left, top: r.top, width: r.width, height: r.height},
    viewport: vr ? {top: vr.top, bottom: vr.bottom, height: vr.height, scrollTop: viewport.scrollTop, scrollHeight: viewport.scrollHeight} : null
  };
})()""" % (q(title), local_x, local_y)


def element_point_js(x, y):
    return """(function(){
  var el = document.elementFromPoint(%s, %s);
  if (!el) return null;
  return {
    tag: el.tagName || '',
    id: el.id || '',
    cls: typeof el.className === 'string' ? el.className : '',
    title: el.title || '',
    isIframe: el.tagName === 'IFRAME',
    isSleep: !!(el.closest && el.closest('.inline-iframe-sleep'))
  };
})()""" % (x, y)


def sleep_point_js(title):
    return """(function(){
  var title = %s;
  var buttons = [].slice.call(document.querySelectorAll('#messageList .inline-iframe-sleep')).filter(function(b){
    return (b.textContent || '').indexOf(title) >= 0;
  });
  var b = buttons[0] || null;
  if (!b) return null;
  var r = b.getBoundingClientRect();
  var viewport = document.querySelector('#messageViewport');
  var vr = viewport ? viewport.getBoundingClientRect() : null;
  return {
    x: r.left + r.width / 2,
    y: r.top + r.height / 2,
    rect: {left: r.left, top: r.top, width: r.width, height: r.height},
    viewport: vr ? {top: vr.top, bottom: vr.bottom, height: vr.height, scrollTop: viewport.scrollTop, scrollHeight: viewport.scrollHeight} : null
  };
})()""" % q(title)


# ---------------------------------------------------------------------------
# Collector / polling helpers
# ---------------------------------------------------------------------------

def install_collector(browser):
    browser.js(COLLECTOR_JS)


def request_reports(browser):
    try:
        return browser.js(REQUEST_REPORTS_JS) or 0
    except Exception:
        return 0


def panel_report(browser, token):
    return browser.js("(window.__ptLegacyState && window.__ptLegacyState.panels[%s]) || null" % q(token))


def host_report(browser, token):
    return browser.js("(window.__ptLegacyState && window.__ptLegacyState.host[%s]) || null" % q(token))


def wait_panel(browser, token, predicate, desc, timeout=12.0):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        request_reports(browser)
        try:
            rep = panel_report(browser, token)
        except Exception:
            rep = None
        if rep:
            last = rep
            try:
                if predicate(rep):
                    return rep
            except Exception:
                pass
        time.sleep(0.15)
    raise AssertionError("panel report timeout: %s (last=%s)" % (desc, "yes" if last else "missing"))


def wait_host(browser, token, predicate, desc, timeout=8.0):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            rep = host_report(browser, token)
        except Exception:
            rep = None
        if rep:
            last = rep
            try:
                if predicate(rep):
                    return rep
            except Exception:
                pass
        time.sleep(0.12)
    raise AssertionError("script-host report timeout: %s (last=%s)" % (desc, "yes" if last else "missing"))


def frame_info(browser, title):
    return browser.js(frame_info_js(title))


def wait_frame_height(browser, title, expected, desc, tolerance=3.0, timeout=8.0):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        info = frame_info(browser, title)
        if info and info.get("found") and info.get("rect"):
            last = info["rect"]["height"]
            if abs(last - expected) <= tolerance:
                return info
        time.sleep(0.12)
    raise AssertionError("iframe height mismatch: %s (last=%s expected=%s)" % (desc, last, expected))


# ---------------------------------------------------------------------------
# Truthful pointer helpers
# ---------------------------------------------------------------------------

def pointer_click(browser, x, y):
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=x, y=y, button="none", buttons=0)
    time.sleep(0.04)
    browser.call("Input.dispatchMouseEvent", type="mousePressed", x=x, y=y, button="left", buttons=1, clickCount=1)
    time.sleep(0.05)
    browser.call("Input.dispatchMouseEvent", type="mouseReleased", x=x, y=y, button="left", buttons=0, clickCount=1)


def neutral_move(browser):
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=VW - 24, y=VH - 24, button="none", buttons=0)
    time.sleep(0.06)


def host_pointer_events(browser):
    return browser.js("document.querySelector('#scriptHostFrame')?.style.pointerEvents || ''")


def ensure_script_host_passive(browser, timeout=4.0):
    neutral_move(browser)
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        last = host_pointer_events(browser)
        if last == "none":
            return True
        time.sleep(0.08)
    raise AssertionError("script host did not become pointer-events:none (got %r)" % last)


def disable_snap(browser):
    browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){if(typeof window.__ptLegacySnapSaved!=='string'){window.__ptLegacySnapSaved=v.style.scrollSnapType||'';} v.style.scrollSnapType='none';} return true;})()")


def restore_snap(browser):
    browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){v.style.scrollSnapType='';} window.__ptLegacySnapSaved=''; return true;})()")


def ensure_composer_open(browser):
    state = browser.js("(function(){var s=document.querySelector('#appShell'); var r=document.querySelector('#skyReply'); return {skyReading: !!(s&&s.classList.contains('sky-reading')), expanded: r ? r.getAttribute('aria-expanded') : null, hasReply: !!r};})()")
    if state and state.get("hasReply") and (state.get("skyReading") or state.get("expanded") == "false"):
        browser.js("(function(){var r=document.querySelector('#skyReply'); if(r){r.click();} return true;})()")
        deadline = time.monotonic() + 2.5
        while time.monotonic() < deadline:
            visible = browser.js("(function(){var c=document.querySelector('#composerForm'); if(!c) return false; var s=getComputedStyle(c); var r=c.getBoundingClientRect(); return s.display!=='none' && s.visibility!=='hidden' && r.width>100 && r.height>20;})()")
            if visible:
                return
            time.sleep(0.1)


def bring_point_into_band(browser, locate_fn, desc, max_steps=4):
    disable_snap(browser)
    for _ in range(max_steps):
        point = locate_fn()
        if not point:
            raise AssertionError("target not mounted: %s" % desc)
        vp = point.get("viewport") or {}
        x, y = point["x"], point["y"]
        top = vp.get("top", 0)
        bottom = vp.get("bottom", VH)
        safe_top = top + (bottom - top) * SAFE_TOP
        safe_bottom = top + (bottom - top) * SAFE_BOTTOM
        if safe_top <= y <= safe_bottom and 4 <= x <= VW - 4:
            return point
        delta = 0
        if y < safe_top:
            delta = y - safe_top - 20
        elif y > safe_bottom:
            delta = y - safe_bottom + 20
        if delta == 0:
            raise AssertionError("target outside horizontal viewport: %s" % desc)
        browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){v.scrollTop += %s;} return true;})()" % delta)
        time.sleep(0.28)
    point = locate_fn()
    if not point:
        raise AssertionError("target not mounted: %s" % desc)
    vp = point.get("viewport") or {}
    top = vp.get("top", 0)
    bottom = vp.get("bottom", VH)
    if not (top + (bottom - top) * SAFE_TOP <= point["y"] <= top + (bottom - top) * SAFE_BOTTOM):
        raise AssertionError("target did not enter safe band: %s" % desc)
    return point


def verify_point_node(browser, x, y, expect, desc):
    node = browser.js(element_point_js(x, y))
    if not node:
        raise AssertionError("no elementFromPoint for %s" % desc)
    if expect == "iframe":
        ok = bool(node.get("isIframe")) and node.get("title") == desc
    elif expect == "sleep":
        ok = bool(node.get("isSleep"))
    else:
        ok = False
    if not ok:
        raise AssertionError("unexpected hit target for %s: %s" % (desc, node))
    return node


def click_iframe_local(browser, title, local_x, local_y, desc):
    ensure_script_host_passive(browser)
    locate = lambda: browser.js(target_point_js(title, local_x, local_y))
    try:
        # Host scrolling and iframe resize are asynchronous. Never press at a
        # position sampled while the panel is moving, or retry a sent click.
        deadline = time.monotonic() + 4.0
        while time.monotonic() < deadline:
            point = bring_point_into_band(browser, locate, desc)
            time.sleep(0.1)
            latest = locate()
            if latest and all(abs(latest[k] - point[k]) < 1 for k in ("x", "y")):
                verify_point_node(browser, latest["x"], latest["y"], "iframe", title)
                pointer_click(browser, latest["x"], latest["y"])
                return latest
        raise AssertionError("iframe target did not settle: %s" % desc)
    finally:
        restore_snap(browser)


# ---------------------------------------------------------------------------
# Case checks
# ---------------------------------------------------------------------------

def check_short(browser, session, metrics):
    title = session["panelTitle"]
    token = session["panelToken"]
    float_token = session["floatToken"]

    # 1. card CSS does not pollute the host chrome
    ensure_composer_open(browser)
    css = browser.js(HOST_CSS_JS)
    metrics["css"] = css
    if css["bodyBg"] == "rgb(255, 0, 255)" or css["htmlBg"] == "rgb(255, 0, 255)":
        raise AssertionError("card CSS polluted host background: %s/%s" % (css["bodyBg"], css["htmlBg"]))
    if css["bodyColor"] == "rgb(0, 255, 0)":
        raise AssertionError("card CSS polluted host text color: %s" % css["bodyColor"])
    if css["shell"]["display"] == "none" or css["shell"]["visibility"] == "hidden":
        raise AssertionError("card CSS hid the host shell: %s" % css["shell"])
    if not css["shell"]["rect"] or css["shell"]["rect"]["width"] < 400 or css["shell"]["rect"]["height"] < 300:
        raise AssertionError("host shell collapsed: %s" % css["shell"])
    if css["composer"]["display"] == "none" or css["composer"]["visibility"] == "hidden":
        raise AssertionError("card CSS hid the host composer: %s" % css["composer"])
    if not css["composer"]["rect"] or css["composer"]["rect"]["width"] < 100 or css["composer"]["rect"]["height"] < 20:
        raise AssertionError("host composer collapsed: %s" % css["composer"])
    if css["hostChipCount"] != 0:
        raise AssertionError("card chip escaped message prose: %s" % css["hostChipCount"])
    if css["rootPanelLeak"]:
        raise AssertionError("panel custom property leaked to host root: %r" % css["rootPanelLeak"])
    if css["proseStyleCount"] < 1 or css["proseCssError"]:
        raise AssertionError("card style missing or failed in prose: %s/%s" % (css["proseStyleCount"], css["proseCssError"]))
    chip = css.get("chip")
    if not chip or not chip["visible"] or chip["text"] != lf.CHIP_TEXT:
        raise AssertionError("scoped card chip missing: %s" % chip)
    if chip["color"] != lf.CHIP_RGB or int(chip["fontWeight"]) < 600:
        raise AssertionError("scoped card style did not apply to chip: %s" % chip)

    # 2. iframe auto height + aspect-ratio squares
    def panel_rendered(r):
        # A load report can precede the first nonzero image layout. Still
        # check the actual proportions separately (not part of readiness).
        vp = r.get("frameViewport") or {}
        return (vp.get("width", 0) > 100 and vp.get("height", 0) > 50
                and all((r.get(key) or {}).get("clientHeight", 0) > 0
                        for key in ("landscape", "portrait")))

    rep = wait_panel(browser, token, panel_rendered, "short panel image layout")
    base_height = rep["expectedHeight"]
    info = wait_frame_height(browser, title, base_height, "short panel initial height")
    if info["rect"]["width"] < 100:
        raise AssertionError("short iframe width collapsed: %s" % info["rect"])
    landscape = rep.get("landscape") or {}
    portrait = rep.get("portrait") or {}
    for name, photo, expect_ratio in (("landscape", landscape, (1.0, 2.5)), ("portrait", portrait, (0.3, 1.0))):
        if not photo.get("srcOk") or not photo.get("complete") or not photo.get("naturalWidth"):
            raise AssertionError("%s photo not loaded: %s" % (name, photo))
        ratio = photo.get("naturalRatio")
        box_ratio = photo.get("boxRatio")
        if not ratio or not (expect_ratio[0] <= ratio <= expect_ratio[1]):
            raise AssertionError("%s natural ratio off: %s" % (name, ratio))
        if not box_ratio or abs(box_ratio - ratio) > 0.08:
            raise AssertionError("%s rendered aspect ratio distorted: natural=%s box=%s" % (name, ratio, box_ratio))
        if name == "landscape" and not (box_ratio > 1 and photo["clientWidth"] > photo["clientHeight"]):
            raise AssertionError("landscape photo not wider than tall: %s" % photo)
        if name == "portrait" and not (box_ratio < 1 and photo["clientHeight"] > photo["clientWidth"]):
            raise AssertionError("portrait photo not taller than wide: %s" % photo)
    metrics["frameBaseHeight"] = base_height
    metrics["landscapeRatio"] = landscape.get("naturalRatio")
    metrics["portraitRatio"] = portrait.get("naturalRatio")

    # 3. grow / reset heights via trusted clicks inside the iframe
    grow_btn = rep.get("growButton")
    if not grow_btn:
        raise AssertionError("grow button missing")
    click_iframe_local(browser, title, grow_btn["cx"], grow_btn["cy"], "grow-button")
    rep = wait_panel(browser, token, lambda r: r["clicks"]["grow"] == 1 and r["trusted"]["grow"] is True and r["growHeight"] >= 158, "grow click feedback")
    grown_expected = rep["expectedHeight"]
    if grown_expected < base_height + 120:
        raise AssertionError("grow did not raise expected height: %s -> %s" % (base_height, grown_expected))
    wait_frame_height(browser, title, grown_expected, "grow iframe height")
    metrics["frameGrownHeight"] = grown_expected

    rep = wait_panel(browser, token, lambda r: abs(r["frameViewport"]["height"] - grown_expected) <= 3
                     and r["clicks"]["grow"] == 1 and r["clicks"]["reset"] == 0,
                     "resized panel button coordinates")
    reset_btn = rep.get("resetButton")
    click_iframe_local(browser, title, reset_btn["cx"], reset_btn["cy"], "reset-button")
    rep = wait_panel(browser, token, lambda r: r["clicks"]["reset"] == 1 and r["trusted"]["reset"] is True and r["growHeight"] <= 1, "reset click feedback")
    reset_expected = rep["expectedHeight"]
    wait_frame_height(browser, title, reset_expected, "reset iframe height")
    metrics["frameResetHeight"] = reset_expected

    # 4. zoom landscape + portrait via trusted clicks, dialog fits viewport
    for name in ("landscape", "portrait"):
        rep = wait_panel(browser, token, lambda r: bool(r["photoButtons"].get(name)), "%s photo button" % name)
        btn = rep["photoButtons"][name]
        click_iframe_local(browser, title, btn["cx"], btn["cy"], "%s-photo" % name)
        rep = wait_panel(browser, token, lambda r: bool(r.get("preview", {}).get("open")) and r["preview"]["imgNaturalWidth"] == (240 if name == "landscape" else 140), "%s preview open" % name)
        preview = rep["preview"]
        if preview.get("label") != "查看完整图片" or not preview.get("imgSrcOk") or preview.get("imgObjectFit") != "contain":
            raise AssertionError("%s preview content wrong: %s" % (name, preview))
        expected_ratio = 240 / 135 if name == "landscape" else 140 / 210
        if abs(preview["imgNaturalWidth"] / preview["imgNaturalHeight"] - expected_ratio) > 0.02:
            raise AssertionError("%s preview natural aspect off" % name)
        frame_vp = rep["frameViewport"]
        dlg = preview["dialogRect"]
        if not dlg or dlg["left"] > 1 or dlg["top"] > 1 or dlg["left"] + dlg["width"] < frame_vp["width"] - 1 or dlg["top"] + dlg["height"] < frame_vp["height"] - 1:
            raise AssertionError("%s preview dialog clipped: dlg=%s vp=%s" % (name, dlg, frame_vp))
        expanded_expected = rep["expectedHeight"]
        if expanded_expected < round(rep["thViewportHeight"] * 0.68) - 2:
            raise AssertionError("%s preview did not expand iframe: %s vs th=%s" % (name, expanded_expected, rep["thViewportHeight"]))
        wait_frame_height(browser, title, expanded_expected, "%s preview expanded height" % name)
        close = preview.get("closeRect")
        if not close:
            raise AssertionError("%s preview close button missing" % name)
        click_iframe_local(browser, title, close["cx"], close["cy"], "%s-preview-close" % name)
        rep = wait_panel(browser, token, lambda r: not r.get("preview", {}).get("open") and r["expectedHeight"] <= base_height + 3, "%s preview closed" % name)
        wait_frame_height(browser, title, rep["expectedHeight"], "%s preview closed height" % name)
        metrics["%sZoom" % name] = {
            "dialogWidth": round(dlg["width"], 1),
            "dialogHeight": round(dlg["height"], 1),
            "expandedHeight": expanded_expected,
            "closedHeight": rep["expectedHeight"],
        }

    # 5. floating script-control hover activates the script host, real click gives feedback
    host = wait_host(browser, float_token, lambda r: r["clicks"] == 0 and bool(r.get("buttonRect")), "floating script initial report")
    if "PT" not in host.get("text", ""):
        raise AssertionError("floating script button text missing: %s" % host.get("text"))
    if host_pointer_events(browser) != "none":
        raise AssertionError("script host started active instead of passive")
    br = host["buttonRect"]
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=br["cx"], y=br["cy"], button="none", buttons=0)
    deadline = time.monotonic() + 4.0
    activated = ""
    while time.monotonic() < deadline:
        activated = host_pointer_events(browser)
        if activated == "auto":
            break
        time.sleep(0.08)
    if activated != "auto":
        raise AssertionError("hovering floating control did not activate script host (got %r)" % activated)
    browser.call("Input.dispatchMouseEvent", type="mouseMoved", x=br["cx"], y=br["cy"], button="none", buttons=0)
    time.sleep(0.06)
    pointer_click(browser, br["cx"], br["cy"])
    host = wait_host(browser, float_token, lambda r: r["clicks"] == 1, "floating script click feedback")
    if not host.get("toastVisible") or host.get("toast") != "悬浮控件反馈":
        raise AssertionError("floating script toast missing: %s" % host)
    if host.get("background") == "rgb(24, 96, 72)":
        raise AssertionError("floating control did not change visual state: %s" % host.get("background"))
    metrics["floating"] = {
        "clicks": host["clicks"],
        "toast": host["toast"],
        "toastVisible": host["toastVisible"],
        "background": host["background"],
        "activatedByHover": True,
    }
    ensure_script_host_passive(browser)
    return metrics


def check_long(browser, session, metrics):
    frames = session["frames"]
    f601, f602, f1 = frames["f601"], frames["f602"], frames["f1"]
    marker = session["marker"]
    browser.until("document.body.innerText.includes(%s)" % q(marker), "long fixture tail marker", 20)
    ensure_script_host_passive(browser)
    install_collector(browser)
    browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){v.scrollTop=v.scrollHeight;} return true;})()")

    def bottom_layout_ok():
        layout = browser.js(LAYOUT_JS)
        titles = [f["title"] for f in layout["iframes"]]
        if not (1 <= layout["rows"] <= 30):
            return None
        if layout["listHeight"] < 20000:
            return None
        if layout["activeCount"] != 2:
            return None
        if f601["title"] not in titles or f602["title"] not in titles:
            return None
        if layout["sleepCount"] != 0:
            return None
        return layout

    deadline = time.monotonic() + 20.0
    bottom = None
    while time.monotonic() < deadline:
        bottom = bottom_layout_ok()
        if bottom:
            break
        time.sleep(0.2)
    if not bottom:
        raise AssertionError("long bottom layout did not converge: %s" % redact(str(browser.js(LAYOUT_JS))))
    metrics["bottom"] = {
        "rows": bottom["rows"],
        "listHeight": bottom["listHeight"],
        "activeIframes": bottom["activeCount"],
        "sleepButtons": bottom["sleepCount"],
        "vpScrollTop": bottom["viewport"]["scrollTop"],
        "vpScrollHeight": bottom["viewport"]["scrollHeight"],
    }
    rep601 = wait_panel(browser, f601["token"], lambda r: bool(r.get("frameViewport")), "floor 601 panel report")
    rep602 = wait_panel(browser, f602["token"], lambda r: bool(r.get("frameViewport")), "floor 602 panel report")
    if rep601.get("messageId") != f601["messageId"]:
        raise AssertionError("floor 601 panel message id wrong: %s" % rep601.get("messageId"))
    if rep602.get("messageId") != f602["messageId"]:
        raise AssertionError("floor 602 panel message id wrong: %s" % rep602.get("messageId"))
    wait_frame_height(browser, f601["title"], rep601["expectedHeight"], "floor 601 frame height")
    wait_frame_height(browser, f602["title"], rep602["expectedHeight"], "floor 602 frame height")
    metrics["bottomFrames"] = {
        "floor601Height": rep601["expectedHeight"],
        "floor602Height": rep602["expectedHeight"],
        "floor601MessageId": rep601["messageId"],
        "floor602MessageId": rep602["messageId"],
    }

    # Scroll to top: old panels collapse into sleep buttons, only virtual rows exist.
    ensure_script_host_passive(browser)
    browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){v.scrollTop=0;} return true;})()")
    deadline = time.monotonic() + 12.0
    top = None
    while time.monotonic() < deadline:
        layout = browser.js(LAYOUT_JS)
        sleeps = [b["text"] for b in layout["sleepButtons"]]
        if any(f1["title"] in text for text in sleeps) and layout["activeCount"] == 0 and 1 <= layout["rows"] <= 30:
            top = layout
            break
        time.sleep(0.2)
    if not top:
        raise AssertionError("top sleep button did not appear: %s" % redact(str(browser.js(LAYOUT_JS))))
    if panel_report(browser, f1["token"]):
        raise AssertionError("floor 1 panel was live before waking")
    metrics["topBeforeWake"] = {
        "rows": top["rows"],
        "activeIframes": top["activeCount"],
        "sleepButtons": top["sleepCount"],
        "sleepingFloor1": True,
    }

    # Trusted click on the sleep button wakes the floor 1 panel on demand.
    ensure_script_host_passive(browser)
    locate = lambda: browser.js(sleep_point_js(f1["title"]))
    point = bring_point_into_band(browser, locate, "sleep-floor1")
    verify_point_node(browser, point["x"], point["y"], "sleep", "sleep-floor1")
    pointer_click(browser, point["x"], point["y"])
    restore_snap(browser)
    info = None
    deadline = time.monotonic() + 12.0
    while time.monotonic() < deadline:
        info = frame_info(browser, f1["title"])
        if info and info.get("found"):
            break
        time.sleep(0.15)
    if not info or not info.get("found"):
        raise AssertionError("floor 1 iframe did not mount after wake click")
    rep1 = wait_panel(browser, f1["token"], lambda r: bool(r.get("frameViewport")) and r.get("bootCount", 0) >= 1, "floor 1 report after wake")
    if rep1.get("messageId") != f1["messageId"]:
        raise AssertionError("floor 1 panel message id wrong after wake: %s" % rep1.get("messageId"))
    wait_frame_height(browser, f1["title"], rep1["expectedHeight"], "floor 1 frame height after wake")
    layout = browser.js(LAYOUT_JS)
    if layout["activeCount"] > 2:
        raise AssertionError("waking floor 1 exceeded active iframe cap: %s" % layout["activeCount"])
    if any(f1["title"] in b["text"] for b in layout["sleepButtons"]):
        raise AssertionError("floor 1 sleep button remained after wake")
    metrics["topAfterWake"] = {
        "rows": layout["rows"],
        "activeIframes": layout["activeCount"],
        "sleepButtons": layout["sleepCount"],
        "floor1Height": rep1["expectedHeight"],
        "floor1MessageId": rep1["messageId"],
        "floor1BootCount": rep1["bootCount"],
    }

    # Return to bottom: floor 1 disposes, newest panel re-mounts and keeps height.
    ensure_script_host_passive(browser)
    browser.js("(function(){var v=document.querySelector('#messageViewport'); if(v){v.scrollTop=v.scrollHeight;} return true;})()")
    deadline = time.monotonic() + 12.0
    back = None
    while time.monotonic() < deadline:
        layout = browser.js(LAYOUT_JS)
        titles = [f["title"] for f in layout["iframes"]]
        if f602["title"] in titles and f1["title"] not in titles and layout["activeCount"] <= 2 and layout["sleepCount"] == 0:
            back = layout
            break
        time.sleep(0.2)
    if not back:
        raise AssertionError("bottom did not restore after returning from top: %s" % redact(str(browser.js(LAYOUT_JS))))
    rep602b = wait_panel(browser, f602["token"], lambda r: bool(r.get("frameViewport")), "floor 602 report after return")
    wait_frame_height(browser, f602["title"], rep602b["expectedHeight"], "floor 602 height after return")
    metrics["bottomReturn"] = {
        "rows": back["rows"],
        "activeIframes": back["activeCount"],
        "floor602Height": rep602b["expectedHeight"],
        "floor1Disposed": True,
    }
    return metrics


def run_case(browser, api, card_id, base_token, theme):
    case = {"id": theme, "ok": True, "failures": [], "short": {}, "long": {}}
    short_session = lf.create_short_session(api, card_id, base_token, theme)
    browser.theme("dark")
    fixtures.open_fixture(browser, {
        "name": "legacy-short",
        "sessionId": short_session["sessionId"],
        "title": short_session["title"],
        "marker": short_session["marker"],
    })
    browser.theme(theme)
    install_collector(browser)
    try:
        check_short(browser, short_session, case["short"])
    except Exception as exc:
        case["ok"] = False
        case["failures"].append("short: " + redact(str(exc)))

    long_session = lf.create_long_session(api, card_id, base_token)
    browser.theme("dark")
    fixtures.open_fixture(browser, {
        "name": "legacy-long",
        "sessionId": long_session["sessionId"],
        "title": long_session["title"],
        "marker": long_session["marker"],
        "turnCount": long_session["turnCount"],
    })
    browser.theme(theme)
    install_collector(browser)
    try:
        check_long(browser, long_session, case["long"])
    except Exception as exc:
        case["ok"] = False
        case["failures"].append("long: " + redact(str(exc)))
    return case


def main():
    parser = argparse.ArgumentParser(description="Run COMP-2 legacy layout checks on four live interfaces.")
    parser.add_argument("--binary", default="", help="fresh temporary pi-tavern executable")
    parser.add_argument("--desktop", action="store_true", help="use the WebView2 desktop window instead of headless Edge")
    parser.add_argument("--interface", action="append", choices=lf.INTERFACES, help="limit to one interface (repeatable)")
    args = parser.parse_args()
    binary = args.binary or str(ROOT / "dist" / "pi-tavern-dev.exe")
    interfaces = tuple(args.interface) if args.interface else lf.INTERFACES
    output = {
        "ok": False,
        "suite": "COMP-2 synthetic legacy layout matrix",
        "mode": "desktop" if args.desktop else "headless-edge",
        "binaryProvided": bool(args.binary),
        "binarySha256": sha256(binary),
        "viewport": "%dx%d" % (VW, VH),
        "card": {"name": lf.CARD_NAME, "synthetic": True},
        "requestedInterfaces": list(interfaces),
        "longTurns": lf.LONG_TURNS,
        "cases": [],
        "failures": [],
    }
    lab = Lab(binary, desktop=args.desktop)
    entered = False
    try:
        lab.__enter__()
        entered = True
        # WebView2 maps input in the native display scale. Forcing 1 on a
        # scaled display can send pointer events to a different child frame.
        scale = lab.browser.js("devicePixelRatio")
        output["deviceScaleFactor"] = scale
        lab.browser.call("Emulation.setDeviceMetricsOverride", width=VW, height=VH, deviceScaleFactor=scale, mobile=False)
        try:
            lab.browser.call("Emulation.setFocusEmulationEnabled", enabled=True)
        except Exception:
            pass
        try:
            lab.browser.call("Page.bringToFront")
        except Exception:
            pass
        base_token = uuid.uuid4().hex[:8]
        card_id = lf.upload_card(lab, base_token)
        output["card"]["uploaded"] = True
        for theme in interfaces:
            case = run_case(lab.browser, lab.api, card_id, base_token, theme)
            if not case["ok"]:
                output["failures"].extend("%s/%s" % (theme, item) for item in case["failures"])
            output["cases"].append(case)
        output["interfaces"] = [case["id"] for case in output["cases"]]
        output["mockRequests"] = lab.mock.requests
        output["errors"] = [
            {"kind": e.get("kind"), "level": e.get("level")}
            for e in (lab.browser.errors().get("entries") or [])[:20]
        ]
        output["ok"] = not output["failures"]
    except Exception as exc:
        output["failures"].append("runner: " + redact(str(exc)))
        output["ok"] = False
    finally:
        if entered:
            try:
                lab.browser.call("Browser.close")
            except Exception:
                pass
            time.sleep(0.4)
            try:
                lab.__exit__(None, None, None)
            except Exception as exc:
                output["teardownWarning"] = redact(str(exc))
    encoded = (json.dumps(output, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    sys.stdout.buffer.write(encoded)
    sys.stdout.buffer.flush()
    return 0 if output["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
