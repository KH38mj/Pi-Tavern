"""Synthetic legacy coffee-shop fixture for the four-interface layout matrix.

Everything here is generated in-process: no real card, chat, credential or model
is read, and every session lives in the isolated Lab data directory.
"""
from urllib.parse import quote
import json
import uuid

CARD_NAME = "PTDev Legacy Coffee Shop"
INTERFACES = ("dark", "cassette", "crimson", "sky")
LONG_TURNS = 602
CHIP_TEXT = "窗边第二桌"
CHIP_RGB = "rgb(0, 128, 96)"
PANEL_PREFIX = "PtLegacyPanel"
FLOAT_TOKEN_PREFIX = "HOST"


def _svg_data_uri(width, height, body):
    svg = (
        '<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">%s</svg>'
        % (width, height, width, height, body)
    )
    return "data:image/svg+xml," + quote(svg, safe="")


LANDSCAPE_SRC = _svg_data_uri(
    240,
    135,
    '<rect width="240" height="135" fill="#8b5a2b"/>'
    '<rect x="20" y="25" width="80" height="85" fill="#f4d35e"/>'
    '<circle cx="170" cy="68" r="42" fill="#d1495b"/>',
)
PORTRAIT_SRC = _svg_data_uri(
    140,
    210,
    '<rect width="140" height="210" fill="#2a6f97"/>'
    '<rect x="25" y="30" width="90" height="60" fill="#f4d35e"/>'
    '<rect x="35" y="115" width="70" height="65" fill="#d1495b"/>',
)

# Card CSS: every selector is written to hit the host if the renderer ever
# stops scoping card styles to the message bubble.
CARD_CSS = (
    "<style>"
    "html{background:rgb(255, 0, 255) !important;}"
    "body{background:rgb(255, 0, 255) !important;color:rgb(0, 255, 0) !important;}"
    "#appShell{display:none !important;}"
    "#composerForm{display:none !important;visibility:hidden !important;}"
    ".legacy-chip{color:rgb(0, 128, 96) !important;font-weight:700 !important;}"
    "</style>"
)

_HIDDEN_OLD_PANEL = (
    "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>PtLegacyOld</title></head>"
    "<body><p>old panel</p></body></html>"
)

FLOATING_SCRIPT_TEMPLATE = r"""(function(){
  var TOKEN = __TOKEN_JS__;
  var clicks = 0;
  var bootCount = (window.__ptLegacyHostBoot = (window.__ptLegacyHostBoot || 0) + 1);
  function snapshot(){
    var b = document.getElementById('ptLegacyFloatingButton');
    var t = document.getElementById('ptLegacyFloatingToast');
    var r = b ? b.getBoundingClientRect() : null;
    return {
      ptLegacyHost: true,
      token: TOKEN,
      bootCount: bootCount,
      clicks: clicks,
      text: b ? b.textContent : '',
      background: b ? getComputedStyle(b).backgroundColor : '',
      toast: t ? t.textContent : '',
      toastVisible: !!(t && t.getClientRects().length),
      buttonRect: r ? {
        left: Math.round(r.left * 100) / 100,
        top: Math.round(r.top * 100) / 100,
        width: Math.round(r.width * 100) / 100,
        height: Math.round(r.height * 100) / 100,
        cx: Math.round((r.left + r.width / 2) * 100) / 100,
        cy: Math.round((r.top + r.height / 2) * 100) / 100
      } : null
    };
  }
  function send(){
    try {
      window.parent.postMessage({
        type: 'pi-tavern-relay-event',
        eventName: 'legacy_host_probe',
        args: [JSON.stringify(snapshot())]
      }, '*');
    } catch (e) {}
  }
  function init(){
    var btn = document.createElement('button');
    btn.id = 'ptLegacyFloatingButton';
    btn.type = 'button';
    btn.textContent = 'PT 悬浮脚本控件';
    btn.style.cssText = 'position:fixed;left:12px;top:96px;width:160px;height:40px;' +
      'z-index:2147483000;pointer-events:auto;cursor:pointer;' +
      'background:rgb(24,96,72);color:rgb(255,255,255);border:2px solid rgb(255,255,255);' +
      'border-radius:6px;font:600 13px sans-serif;padding:0;';
    btn.addEventListener('click', function(e){
      if (!e.isTrusted) return;
      clicks += 1;
      btn.textContent = 'PT 已点击';
      btn.style.background = 'rgb(180,70,20)';
      btn.setAttribute('data-clicked', '1');
      var toast = document.createElement('div');
      toast.id = 'ptLegacyFloatingToast';
      toast.textContent = '悬浮控件反馈';
      toast.style.cssText = 'position:fixed;left:12px;top:144px;width:160px;height:28px;' +
        'line-height:28px;text-align:center;background:rgb(255,214,102);' +
        'color:rgb(40,30,10);border-radius:4px;font:600 12px sans-serif;' +
        'pointer-events:none;z-index:2147483001;';
      document.body.appendChild(toast);
      send();
      setTimeout(send, 60);
    });
    document.body.appendChild(btn);
    window.__ptLegacyHostSnapshot = snapshot;
    send();
    setTimeout(send, 180);
    setInterval(send, 400);
  }
  if (document.body) init();
  else window.addEventListener('DOMContentLoaded', init);
})();"""


PANEL_TEMPLATE = r"""<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>__TITLE__</title>
<style>
:root{--legacy-panel-leak:1;}
html,body{margin:0;padding:0;background:#fff8ef;color:#31241c;font:14px/1.4 sans-serif;}
#legacyPanel{padding:12px;display:flex;flex-direction:column;gap:10px;}
#legacyPanel header{display:flex;justify-content:space-between;align-items:center;gap:8px;}
#legacyPanel h2{font-size:16px;margin:0;}
#legacyPanel p{margin:0;}
#legacyPanel .actions{display:flex;gap:8px;}
#legacyPanel .actions button{height:32px;padding:0 12px;font:600 13px sans-serif;cursor:pointer;}
#legacyPanel .photos{display:flex;gap:12px;align-items:flex-start;}
#legacyPanel figure{margin:0;padding:0;background:#f1dfc9;border-radius:8px;overflow:hidden;}
#legacyPanel img{display:block;cursor:zoom-in;}
#landscapePhoto{width:220px;height:auto;}
#portraitPhoto{width:130px;height:auto;}
#growRow{height:0;overflow:hidden;background:#ead4bc;transition:none;}
#growRow .grow-inner{height:160px;padding:8px;}
</style>
</head>
<body>
<main id="legacyPanel">
  <header><h2>PTDev 咖啡店</h2><span id="panelToken">__TOKEN_HTML__</span></header>
  <p id="legacyNote">今日烘焙已上架，横竖两张豆单照片可点开放大。</p>
  <div class="actions">
    <button id="growBtn" type="button">加高面板</button>
    <button id="resetBtn" type="button">复原高度</button>
  </div>
  <div id="growRow"><div class="grow-inner">加高内容区 160px</div></div>
  <section class="photos">
    <figure class="photo-landscape"><img id="landscapePhoto" alt="横图：今日烘焙豆单" width="240" height="135" src="__LANDSCAPE_SRC__"></figure>
    <figure class="photo-portrait"><img id="portraitPhoto" alt="竖图：手冲咖啡壶" width="140" height="210" src="__PORTRAIT_SRC__"></figure>
  </section>
</main>
<script>
(function(){
  var TOKEN = __TOKEN_JS__;
  var clicks = { grow: 0, reset: 0 };
  var trusted = { grow: null, reset: null };
  var imgClicks = [];
  var imgTrusted = {};
  var bootCount = (window.__ptLegacyPanelBoot = (window.__ptLegacyPanelBoot || 0) + 1);
  var errors = (window.__ptLegacyPanelErrors = window.__ptLegacyPanelErrors || []);
  var pending = 0;
  function pushError(msg){ if (errors.length < 8) errors.push(String(msg).slice(0, 160)); }
  window.addEventListener('error', function(e){ pushError((e && e.message) || 'error'); });
  function round(v){ return Math.round(v * 100) / 100; }
  function rectOf(el){
    if (!el) return null;
    var r = el.getBoundingClientRect();
    return {
      left: round(r.left), top: round(r.top), width: round(r.width), height: round(r.height),
      cx: round(r.left + r.width / 2), cy: round(r.top + r.height / 2)
    };
  }
  function photo(id){
    var img = document.getElementById(id);
    if (!img) return null;
    var r = img.getBoundingClientRect();
    var cs = getComputedStyle(img);
    return {
      id: id, srcOk: !!img.currentSrc, complete: !!img.complete,
      naturalWidth: img.naturalWidth, naturalHeight: img.naturalHeight,
      clientWidth: round(img.clientWidth), clientHeight: round(img.clientHeight),
      naturalRatio: img.naturalHeight ? round(img.naturalWidth / img.naturalHeight) : null,
      boxRatio: img.clientHeight ? round(r.width / r.height) : null,
      objectFit: cs.objectFit, cursor: cs.cursor
    };
  }
  function expectedHeight(){
    var body = document.body;
    var h = 0;
    if (body) {
      var padB = parseFloat(getComputedStyle(body).paddingBottom) || 0;
      for (var i = 0; i < body.children.length; i++) {
        var el = body.children[i];
        var tag = el.tagName;
        if (el.hidden || tag === 'SCRIPT' || tag === 'STYLE' || tag === 'TEXTAREA') continue;
        var est = getComputedStyle(el);
        if (est.display === 'none' || est.position === 'absolute' || est.position === 'fixed') continue;
        var r = el.getBoundingClientRect();
        if (r.height > 0) h = Math.max(h, Math.ceil(r.bottom + padB));
      }
      if (!h) h = body.scrollHeight || 48;
    }
    if (!h) h = 36;
    var dialog = document.querySelector('dialog[aria-label="查看完整图片"]');
    if (dialog) {
      var vh = parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--TH-viewport-height')) || 640;
      h = Math.max(h, Math.round(vh * 0.68));
    }
    return Math.max(32, Math.min(h, 1400));
  }
  function previewReport(){
    var dialog = document.querySelector('dialog[aria-label="查看完整图片"]');
    if (!dialog) return { open: false };
    var img = dialog.querySelector('img');
    var close = dialog.querySelector('button');
    return {
      open: true,
      label: dialog.getAttribute('aria-label'),
      dialogRect: rectOf(dialog),
      closeRect: rectOf(close),
      imgRect: rectOf(img),
      imgNaturalWidth: img ? img.naturalWidth : 0,
      imgNaturalHeight: img ? img.naturalHeight : 0,
      imgObjectFit: img ? getComputedStyle(img).objectFit : '',
      imgSrcOk: !!(img && img.currentSrc)
    };
  }
  function report(){
    var growRow = document.getElementById('growRow');
    return {
      ptLegacy: 'panel', token: TOKEN, bootCount: bootCount,
      messageId: typeof getCurrentMessageId === 'function' ? getCurrentMessageId() : -1,
      clicks: clicks, trusted: trusted,
      imgClicks: imgClicks.slice(-8), imgTrusted: imgTrusted,
      growHeight: growRow ? round(growRow.getBoundingClientRect().height) : 0,
      expectedHeight: expectedHeight(),
      frameViewport: { width: round(window.innerWidth), height: round(window.innerHeight) },
      thViewportHeight: round(parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--TH-viewport-height')) || window.innerHeight),
      growButton: rectOf(document.getElementById('growBtn')),
      resetButton: rectOf(document.getElementById('resetBtn')),
      photoButtons: {
        landscape: rectOf(document.getElementById('landscapePhoto')),
        portrait: rectOf(document.getElementById('portraitPhoto'))
      },
      landscape: photo('landscapePhoto'),
      portrait: photo('portraitPhoto'),
      preview: previewReport(),
      errors: errors.slice(-8)
    };
  }
  function send(){
    try {
      window.parent.postMessage({
        type: 'pi-tavern-relay-event',
        eventName: 'legacy_panel_report',
        args: [JSON.stringify(report())]
      }, '*');
    } catch (e) { pushError('post:' + (e && e.name)); }
  }
  function schedule(){
    if (pending) return;
    pending = setTimeout(function(){ pending = 0; send(); }, 45);
  }
  function snap(){ schedule(); setTimeout(send, 140); }
  window.__ptLegacyPanelReport = report;
  window.__ptLegacyPanelSend = send;
  window.addEventListener('message', function(e){
    if (e.source !== window && e.data && e.data.ptLegacyCmd === 'report') send();
  });
  window.addEventListener('resize', snap);
  window.addEventListener('load', function(){ send(); setTimeout(send, 180); });
  function setGrow(h){ document.getElementById('growRow').style.height = h + 'px'; snap(); }
  function wire(id, key, h){
    var b = document.getElementById(id);
    b.addEventListener('click', function(e){
      clicks[key] += 1;
      trusted[key] = !!e.isTrusted;
      setGrow(h);
    });
  }
  wire('growBtn', 'grow', 160);
  wire('resetBtn', 'reset', 0);
  window.addEventListener('click', function(e){
    var t = e.target;
    var img = t && t.closest ? t.closest('img') : null;
    if (!img) return;
    imgClicks.push({ id: img.id, trusted: !!e.isTrusted });
    imgTrusted[img.id] = !!e.isTrusted;
    snap();
  }, true);
  window.addEventListener('click', function(){ setTimeout(send, 180); }, false);
  try {
    var mo = new MutationObserver(function(){ snap(); });
    var observe = function(){
      mo.observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ['open', 'style'] });
    };
    if (document.body) observe(); else window.addEventListener('DOMContentLoaded', observe);
  } catch (e) {}
  if (typeof ResizeObserver !== 'undefined') {
    try { new ResizeObserver(schedule).observe(document.body); } catch (e) {}
  }
})();
</script>
</body></html>"""


def panel_title(token, suffix):
    return "%s %s %s" % (PANEL_PREFIX, suffix, token)


def panel_token(token, suffix):
    return "%s-%s" % (suffix, token)


def panel_html(title, token):
    html = PANEL_TEMPLATE.replace("__TITLE__", title)
    html = html.replace("__TOKEN_HTML__", token)
    html = html.replace("__TOKEN_JS__", json.dumps(token))
    html = html.replace("__LANDSCAPE_SRC__", LANDSCAPE_SRC)
    html = html.replace("__PORTRAIT_SRC__", PORTRAIT_SRC)
    return html


def float_token(base_token):
    return "%s-%s" % (FLOAT_TOKEN_PREFIX, base_token)


def float_script(base_token):
    return FLOATING_SCRIPT_TEMPLATE.replace("__TOKEN_JS__", json.dumps(float_token(base_token)))


def build_card(base_token):
    short_marker = "PTLEGACY-SHORT-%s" % base_token
    short_title = panel_title(base_token, "SHORT")
    short_token = panel_token(base_token, "SHORT")
    first_mes = "\n\n".join([
        short_marker,
        CARD_CSS,
        '手冲耶加雪菲 <span class="legacy-chip">%s</span> 已备好。' % CHIP_TEXT,
        "```html\n" + panel_html(short_title, short_token) + "\n```",
    ])
    return {
        "spec": "chara_card_v2",
        "spec_version": "2.0",
        "data": {
            "name": CARD_NAME,
            "description": "Synthetic neighborhood coffee-shop card for legacy layout checks.",
            "personality": "Warm and concise.",
            "scenario": "A small coffee shop counter.",
            "first_mes": first_mes,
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
                        "type": "script",
                        "id": "ptlegacy-float-%s" % base_token,
                        "name": "PT Legacy Floating Control",
                        "content": float_script(base_token),
                        "enabled": True,
                    }],
                    "variables": {},
                }
            },
        },
    }


def upload_card(lab, base_token):
    card = build_card(base_token)
    boundary = "----ptlegacy" + uuid.uuid4().hex
    payload = json.dumps(card, ensure_ascii=False).encode("utf-8")
    head = (
        "--" + boundary + "\r\n"
        "Content-Disposition: form-data; name=\"files\"; filename=\"ptlegacy-coffee.json\"\r\n"
        "Content-Type: application/json\r\n\r\n"
    ).encode("utf-8")
    tail = ("\r\n--" + boundary + "--\r\n").encode("utf-8")
    body = head + payload + tail
    with lab.request("cards/upload", body, {"Content-Type": "multipart/form-data; boundary=" + boundary}) as resp:
        result = json.load(resp)
    found = next((c for c in (result.get("imported") or []) if c.get("name") == CARD_NAME), None)
    if not found:
        raise AssertionError("synthetic legacy card upload failed")
    return found["id"]


def _api(api, path, data=None):
    return api(path, data)


def _append_turn(api, session_id, role, content):
    return _api(api, "sessions/turn", {
        "sessionId": session_id,
        "role": role,
        "content": content,
    }).get("turn") or {}


def _create_session(api, card_id, title):
    created = api("sessions", {
        "cardId": card_id,
        "title": title,
        "greetingIndex": 0,
        "ephemeral": False,
    })
    sid = (created.get("session") or {}).get("id")
    if not sid:
        raise AssertionError("legacy session was not created")
    return sid


def create_short_session(api, card_id, base_token, theme):
    title = "ptlegacy-short-%s-%s" % (theme, base_token)
    sid = _create_session(api, card_id, title)
    return {
        "name": "legacy-short",
        "sessionId": sid,
        "title": title,
        "theme": theme,
        "marker": "PTLEGACY-SHORT-%s" % base_token,
        "panelTitle": panel_title(base_token, "SHORT"),
        "panelToken": panel_token(base_token, "SHORT"),
        "floatToken": float_token(base_token),
    }


def create_long_session(api, card_id, base_token):
    title = "ptlegacy-long-%s" % base_token
    sid = _create_session(api, card_id, title)
    f1_title = panel_title(base_token, "F1")
    f601_title = panel_title(base_token, "F601")
    f602_title = panel_title(base_token, "F602")
    f1_token = panel_token(base_token, "F1")
    f601_token = panel_token(base_token, "F601")
    f602_token = panel_token(base_token, "F602")
    f1_marker = "PTLEGACY-F1-%s" % base_token
    last_marker = "PTLEGACY-F602-%s" % base_token
    # Turn 0 is the card greeting. Turns 1..599 are synthetic filler, turn 600
    # is the second-newest interactive panel and turn 601 is the newest one.
    _append_turn(api, sid, "assistant",
                 f1_marker + "\n\n```html\n" + panel_html(f1_title, f1_token) + "\n```")
    for index in range(2, LONG_TURNS - 2):
        role = "assistant" if index % 2 else "user"
        _append_turn(api, sid, role, "Synthetic legacy cafe floor %d filler." % (index + 1))
    _append_turn(api, sid, "assistant",
                 "Floor 601 synthetic coffee note.\n\n```html\n" + panel_html(f601_title, f601_token) + "\n```")
    _append_turn(api, sid, "assistant",
                 last_marker + "\n\n```html\n" + panel_html(f602_title, f602_token) + "\n```")
    detail = _api(api, "sessions/detail?id=" + sid)
    turn_count = len(detail.get("turns") or [])
    if turn_count != LONG_TURNS:
        raise AssertionError("legacy long session turn count mismatch: %s" % turn_count)
    return {
        "name": "legacy-long",
        "sessionId": sid,
        "title": title,
        "turnCount": turn_count,
        "marker": last_marker,
        "floor1Marker": f1_marker,
        "frames": {
            "f1": {"title": f1_title, "token": f1_token, "floor": 1, "messageId": 1},
            "f601": {"title": f601_title, "token": f601_token, "floor": 601, "messageId": 600},
            "f602": {"title": f602_title, "token": f602_token, "floor": 602, "messageId": 601},
        },
        "floatToken": float_token(base_token),
    }
