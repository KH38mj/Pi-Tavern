"""Synthetic Pt-Tavern DVT-3/DVT-4 fixtures and HUD observability helpers.

Only synthetic cards/turns/variables are written through the caller supplied API.
No production data, personal Pi configuration, credentials, or user card text is
read or returned by these helpers.
"""

import copy
import json
import time
import uuid
from urllib.parse import quote

FIXTURE_NAMES = ("cafe", "swipes", "long")
CAFE_SHOP = "PTDev Synthetic Cafe"
CAFE_LIVE_COINS = 118
CAFE_OWN_FLOOR_COINS = 118
CAFE_HISTORICAL_COINS = 100
CAFE_STEP = 7
LONG_TURNS = 602


def _decode(value):
    if isinstance(value, (bytes, bytearray)):
        value = value.decode("utf-8")
    if isinstance(value, str):
        return json.loads(value)
    return value


def _api(api, path, data=None):
    return _decode(api(path, data))


def _json_object(raw, default=None):
    if default is None:
        default = {}
    if isinstance(raw, dict):
        return raw
    if not raw:
        return default
    try:
        value = json.loads(raw)
    except Exception:
        return default
    return value if isinstance(value, dict) else default


def _coins(variables):
    if not isinstance(variables, dict):
        return None
    stat = variables.get("stat_data")
    if not isinstance(stat, dict):
        return None
    raw = stat.get("coins")
    if isinstance(raw, bool):
        return None
    try:
        number = int(raw)
    except (TypeError, ValueError):
        return None
    return number if number == raw or str(number) == str(raw).strip() else None


def _turn_snapshot_coins(turn):
    state = _json_object(turn.get("stateJson"))
    post = _json_object(state.get("postVarsJson"))
    if post:
        return _coins(post)
    swipes = state.get("swipes")
    if isinstance(swipes, list) and swipes:
        index = state.get("swipeIndex", 0)
        if not isinstance(index, int) or index < 0 or index >= len(swipes):
            index = 0
        candidate = swipes[index] if isinstance(swipes[index], dict) else {}
        return _coins(_json_object(candidate.get("postVarsJson")))
    return None


def _session_detail(api, session_id):
    return _api(api, "sessions/detail?id=" + quote(session_id, safe=""))


def _session_vars(api, session_id):
    detail = _session_detail(api, session_id)
    session = detail.get("session") or {}
    return _json_object(session.get("varsJson")), detail


def _append_turn(api, session_id, role, content, state=None):
    payload = {"sessionId": session_id, "role": role, "content": content}
    if state is not None:
        payload["stateJson"] = json.dumps(state, ensure_ascii=False)
    return _api(api, "sessions/turn", payload).get("turn") or {}


def _set_vars(api, session_id, variables, source="fixture"):
    _api(api, "sessions/vars", {
        "sessionId": session_id,
        "varsJson": json.dumps(variables, ensure_ascii=False),
        "source": source,
    })


def _new_session(api, title):
    data = _api(api, "sessions", {"cardId": "__scratch__", "title": title, "ephemeral": False})
    session = data.get("session") or data
    session_id = session.get("id")
    if not session_id:
        raise AssertionError("fixture session was not created")
    return session_id


def _hud_html(title, token):
    js_title = json.dumps(title)
    js_token = json.dumps(token)
    return """<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>""" + title + """</title>
<style>body{font:13px/1.4 sans-serif;margin:4px;padding:4px;min-height:28px}#coins{font-weight:700}</style>
</head><body>
<div id="hud"><span id="shop">-</span> · <span id="coins">-</span></div>
<script>
(function(){
  var TITLE = """ + js_title + """;
  var TOKEN = """ + js_token + """;
  var state = {
    syncReceipts: 0, eventReceipts: 0, paintCount: 0, paintedCount: 0,
    lastSyncCoins: null, lastEventCoins: null, paintedCoins: null,
    floor: null, ownFloor: null, historicalFloor: null,
    error: null, snapshotError: null
  };
  function coin(v){
    try {
      var s = v && v.stat_data;
      if (!s) return null;
      var n = Number(s.coins);
      return Number.isFinite(n) ? n : null;
    } catch (e) { return null; }
  }
  function paint(){
    try {
      var live = getVariables();
      var c = coin(live);
      var shop = (live && live.stat_data && live.stat_data.shop) || '';
      document.getElementById('coins').textContent = c === null ? '-' : String(c);
      document.getElementById('shop').textContent = String(shop);
      state.paintCount += 1;
      var seq = state.paintCount;
      requestAnimationFrame(function(){
        if (seq === state.paintCount) {
          state.paintedCount += 1;
          state.paintedCoins = coin(getVariables());
        }
      });
    } catch (e) { state.error = 'paint:' + String((e && e.name) || 'error'); }
  }
  function readSnapshots(){
    try {
      state.floor = getCurrentMessageId();
      state.ownFloor = coin(getVariables({type: 'message'}));
      state.historicalFloor = coin(getVariables({type: 'message', message_id: 0}));
    } catch (e) {
      state.snapshotError = 'snapshot:' + String((e && e.name) || 'error');
    }
  }
  function report(reqId){
    readSnapshots();
    var visibleText = document.getElementById('coins').textContent;
    var visible = visibleText === '-' ? null : Number(visibleText);
    window.parent.postMessage({
      ptdevHud: true, kind: 'hud', reqId: reqId || null, token: TOKEN, title: TITLE,
      syncReceipts: state.syncReceipts, eventReceipts: state.eventReceipts,
      paintCount: state.paintCount, paintedCount: state.paintedCount,
      lastSyncCoins: state.lastSyncCoins, lastEventCoins: state.lastEventCoins,
      paintedCoins: state.paintedCoins, visibleCoins: visible,
      floor: state.floor, ownFloor: state.ownFloor,
      historicalFloor: state.historicalFloor,
      error: state.error, snapshotError: state.snapshotError
    }, '*');
  }
  window.addEventListener('message', function(e){
    var d = e.data || {};
    if (d.type === 'pi-tavern-sync-vars') {
      state.syncReceipts += 1;
      state.lastSyncCoins = coin(d.vars);
      paint();
    }
    if (d.ptdevCmd === 'report') report(d.reqId);
  });
  try {
    eventOn(Mvu.events.VARIABLE_UPDATE_ENDED, function(v){
      state.eventReceipts += 1;
      state.lastEventCoins = coin(v == null ? getVariables() : v);
      paint();
    });
  } catch (e) { state.error = 'eventOn:' + String((e && e.name) || 'error'); }
  paint();
})();
</script></body></html>"""


def _sentinel_html(title, token):
    js_title = json.dumps(title)
    js_token = json.dumps(token)
    return """<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>""" + title + """</title>
<style>body{font:12px/1.4 sans-serif;margin:4px;padding:4px;min-height:24px}</style>
</head><body>
<div id="sentinel">sentinel</div>
<script>
(function(){
  var TITLE = """ + js_title + """;
  var TOKEN = """ + js_token + """;
  var state = { syncReceipts: 0, eventReceipts: 0, lastCoins: null, error: null };
  function coin(v){
    try {
      var s = v && v.stat_data;
      if (!s) return null;
      var n = Number(s.coins);
      return Number.isFinite(n) ? n : null;
    } catch (e) { return null; }
  }
  window.addEventListener('message', function(e){
    var d = e.data || {};
    if (d.type === 'pi-tavern-sync-vars') {
      state.syncReceipts += 1;
      state.lastCoins = coin(d.vars);
    }
    if (d.ptdevCmd === 'report') {
      window.parent.postMessage({
        ptdevSentinel: true, kind: 'sentinel', reqId: d.reqId || null,
        token: TOKEN, title: TITLE, syncReceipts: state.syncReceipts,
        eventReceipts: state.eventReceipts, lastCoins: state.lastCoins,
        writes: 0, error: state.error
      }, '*');
    }
  });
  try {
    eventOn(Mvu.events.VARIABLE_UPDATE_ENDED, function(){
      state.eventReceipts += 1;
    });
  } catch (e) { state.error = 'eventOn:' + String((e && e.name) || 'error'); }
})();
</script></body></html>"""


def _create_cafe(api, title, token):
    session_id = _new_session(api, title)
    marker = "PTDEV_CAFE_" + token
    hud_title = "PTDev Cafe HUD " + token
    sentinel_title = "PTDev Cafe Sentinel " + token
    shop = CAFE_SHOP
    live_vars = {"stat_data": {"shop": shop, "coins": CAFE_LIVE_COINS, "note": "synthetic live cafe state"}}
    _set_vars(api, session_id, live_vars)
    floor_zero = {"stat_data": {"shop": shop, "coins": CAFE_HISTORICAL_COINS, "note": "synthetic floor-0 snapshot"}}
    own_floor = {"stat_data": {"shop": shop, "coins": CAFE_OWN_FLOOR_COINS, "note": "synthetic floor-1 snapshot"}}
    _append_turn(api, session_id, "user", "Synthetic cafe order request", {
        "postVarsJson": json.dumps(floor_zero, ensure_ascii=False),
    })
    body = (
        marker + "\n\n"
        "```html\n" + _hud_html(hud_title, token) + "\n```\n\n"
        "```html\n" + _sentinel_html(sentinel_title, token) + "\n```"
    )
    _append_turn(api, session_id, "assistant", body, {
        "postVarsJson": json.dumps(own_floor, ensure_ascii=False),
    })
    _set_vars(api, session_id, live_vars, source="fixture")
    return {
        "name": "cafe",
        "sessionId": session_id,
        "title": title,
        "marker": marker,
        "token": token,
        "frameTitle": hud_title,
        "sentinelTitle": sentinel_title,
        "expected": {"coins": CAFE_LIVE_COINS, "step": CAFE_STEP},
        "snapshots": {"ownFloor": CAFE_OWN_FLOOR_COINS, "historicalFloor": CAFE_HISTORICAL_COINS},
        "turnCount": 2,
    }


def _create_swipes(api, title, token):
    session_id = _new_session(api, title)
    marker = "PTDEV_SWIPES_" + token
    now_ms = int(time.time() * 1000)
    swipe_markers = ["PTDEV_SWIPE_A_" + token, "PTDEV_SWIPE_B_" + token, "PTDEV_SWIPE_C_" + token]
    swipes = []
    for idx, entry in enumerate(swipe_markers):
        snap = {"stat_data": {"route": "swipe-" + str(idx), "coins": 10 + idx * 5}}
        swipes.append({
            "content": entry + " synthetic branch",
            "postVarsJson": json.dumps(snap, ensure_ascii=False),
            "createdAt": now_ms + idx,
        })
    state = {"swipes": swipes, "swipeIndex": 1, "postVarsJson": swipes[1]["postVarsJson"]}
    swipe_turn = _append_turn(api, session_id, "assistant", swipes[1]["content"], state)
    _append_turn(api, session_id, "user", "Synthetic follow-up after swipe floor")
    _append_turn(api, session_id, "assistant", marker + " synthetic latest reply")
    live_vars = {"stat_data": {"route": "swipe-1", "coins": 15}}
    _set_vars(api, session_id, live_vars, source="fixture")
    return {
        "name": "swipes",
        "sessionId": session_id,
        "title": title,
        "marker": marker,
        "token": token,
        "turnCount": 3,
        "swipeTurnId": swipe_turn.get("id"),
        "swipeCount": len(swipe_markers),
        "selectedSwipeIndex": 1,
        "swipeMarkers": swipe_markers,
        "expected": {"selectedCoins": 15},
    }


def _create_long(api, title, token):
    session_id = _new_session(api, title)
    marker = "PTDEV_LONG_" + token
    for index in range(LONG_TURNS):
        role = "assistant" if index % 2 else "user"
        if index == LONG_TURNS - 1:
            content = marker + " synthetic latest long-history floor " + str(index)
        else:
            content = "Synthetic long-history floor " + str(index) + " filler"
        _append_turn(api, session_id, role, content)
    return {
        "name": "long",
        "sessionId": session_id,
        "title": title,
        "marker": marker,
        "token": token,
        "turnCount": LONG_TURNS,
        "lastFloor": LONG_TURNS - 1,
        "expected": {"minTurns": 601},
    }


def create(api, name):
    """Create a synthetic fixture session through the host API and return metadata."""
    if name not in FIXTURE_NAMES:
        raise ValueError("unknown fixture name: " + str(name))
    token = uuid.uuid4().hex[:8]
    title = "ptdev-" + name + "-" + token
    if name == "cafe":
        return _create_cafe(api, title, token)
    if name == "swipes":
        return _create_swipes(api, title, token)
    return _create_long(api, title, token)


def _host_ready_expression():
    return "!!(document.querySelector('#projectTree') && document.querySelector('#composerInput'))"


def open_fixture(browser, fixture):
    """Enter the fixture session through the visible session tree UI."""
    if not isinstance(fixture, dict) or not fixture.get("title") or not fixture.get("marker"):
        raise ValueError("fixture metadata is missing title/marker")
    title = fixture["title"]
    marker = fixture["marker"]
    browser.until(_host_ready_expression(), "host shell loaded", 20)
    click = (
        "(function(){var title=" + json.dumps(title) + ";"
        "var active=[].slice.call(document.querySelectorAll('.thread-item.is-active .thread-title'))"
        ".some(function(x){return x.textContent.trim()===title;});if(active)return true;"
        "var b=[].slice.call(document.querySelectorAll('.thread-title'))"
        ".find(function(x){return x.textContent.trim()===title;});"
        "if(!b)return false;b.click();return true})()"
    )
    force_click = (
        "(function(){var b=[].slice.call(document.querySelectorAll('.thread-title'))"
        ".find(function(x){return x.textContent.trim()===" + json.dumps(title) + ";});"
        "if(!b)return false;b.click();return true})()"
    )
    marker_ready = (
        "!!(document.querySelector('#messageList') && "
        "document.querySelector('#messageList').textContent.includes(" + json.dumps(marker) + "))"
    )

    def reload_host():
        try:
            browser.js("window.__ptdevReloadGuard = true; true")
        except Exception:
            pass
        try:
            browser.call("Page.reload")
        except Exception:
            browser.js("location.reload()")
        browser.until(
            "window.__ptdevReloadGuard !== true && " + _host_ready_expression(),
            "host shell reloaded",
            20,
        )

    if not browser.js(click):
        reload_host()
        browser.until(click, "fixture session listed and selected", 20)
    try:
        browser.until(marker_ready, "fixture turn marker rendered", 12)
    except AssertionError:
        # Boot may auto-select/refresh concurrently while the tree first renders.
        browser.until(force_click, "fixture session re-selected", 10)
        try:
            browser.until(marker_ready, "fixture turn marker rendered", 12)
        except AssertionError:
            reload_host()
            browser.until(force_click, "fixture session re-selected after reload", 15)
            browser.until(marker_ready, "fixture turn marker rendered", 15)
    browser.until(
        "!!(document.querySelector('#cacheStatusBadge') && "
        "document.querySelector('#cacheStatusBadge').textContent.includes('已就绪'))",
        "fixture session ready",
        20,
    )
    if fixture["name"] == "cafe":
        for title_value in (fixture["frameTitle"], fixture["sentinelTitle"]):
            browser.until(
                "!!([].slice.call(document.querySelectorAll('iframe')).find(function(f){return f.title==="
                + json.dumps(title_value) + " && f.isConnected;}))",
                "synthetic panel mounted",
                20,
            )
    return None


_HOOK_JS = """(function(){
  if (!window.__ptdevReports || !Array.isArray(window.__ptdevReports.messages)) {
    window.__ptdevReports = {messages: [], seq: 0};
  }
  if (!window.__ptdevHooksInstalled) {
    window.__ptdevHooksInstalled = true;
    window.addEventListener('message', function(e){
      var d = e.data || {};
      if (d.ptdevHud || d.ptdevSentinel) {
        try {
          window.__ptdevReports.messages.push({
            ptdevHud: !!d.ptdevHud, ptdevSentinel: !!d.ptdevSentinel,
            reqId: d.reqId || null, token: d.token || '', kind: d.kind || '',
            syncReceipts: d.syncReceipts || 0, eventReceipts: d.eventReceipts || 0,
            paintCount: d.paintCount || 0, paintedCount: d.paintedCount || 0,
            lastSyncCoins: d.lastSyncCoins, lastEventCoins: d.lastEventCoins,
            paintedCoins: d.paintedCoins, visibleCoins: d.visibleCoins,
            floor: d.floor, ownFloor: d.ownFloor, historicalFloor: d.historicalFloor,
            lastCoins: d.lastCoins, writes: d.writes || 0,
            error: d.error || null, snapshotError: d.snapshotError || null,
            at: Date.now()
          });
          if (window.__ptdevReports.messages.length > 300) window.__ptdevReports.messages.shift();
        } catch (err) {}
      }
    });
  }
  return true;
})()"""


def _next_req_id(browser, tag):
    return browser.js(
        "(function(){window.__ptdevReports=window.__ptdevReports||{messages:[],seq:0};"
        "window.__ptdevReports.seq=(window.__ptdevReports.seq||0)+1;"
        "return " + json.dumps(tag) + " + '-' + window.__ptdevReports.seq;})()"
    )


def _request_report(browser, flag, frame_title, timeout=6):
    browser.js(_HOOK_JS)
    if not frame_title:
        return None
    req_id = _next_req_id(browser, "hud")
    js_req = json.dumps(req_id)
    js_title = json.dumps(frame_title)
    probe = (
        "(function(){var msgs=window.__ptdevReports&&window.__ptdevReports.messages||[];"
        "if(msgs.some(function(m){return m.reqId===" + js_req + " && m." + flag + ";}))return true;"
        "var f=[].slice.call(document.querySelectorAll('iframe')).find(function(x){return x.title===" + js_title + "});"
        "if(f&&f.contentWindow){try{f.contentWindow.postMessage({ptdevCmd:'report',reqId:" + js_req + "},'*');}catch(e){}}"
        "return false;})()"
    )
    try:
        browser.until(probe, "panel observation report", timeout)
    except Exception:
        return None
    raw = browser.js(
        "(function(){var msgs=window.__ptdevReports&&window.__ptdevReports.messages||[];"
        "var hit=null;msgs.forEach(function(m){if(m.reqId===" + js_req + " && m." + flag + ")hit=m;});"
        "return hit?JSON.stringify(hit):'null';})()"
    )
    try:
        return _decode(raw)
    except Exception:
        return None


def _frame_visibility(browser, frame_title):
    if not frame_title:
        return {"mounted": False, "visible": False}
    raw = browser.js(
        "(function(){var f=[].slice.call(document.querySelectorAll('iframe')).find(function(x){return x.title==="
        + json.dumps(frame_title) + "});"
        "if(!f)return JSON.stringify({mounted:false,visible:false});"
        "var r=f.getBoundingClientRect();var st=getComputedStyle(f);"
        "return JSON.stringify({mounted:!!f.isConnected,width:Math.round(r.width),height:Math.round(r.height),"
        "hidden:!!f.hidden,visible:!!f.isConnected&&r.width>0&&r.height>0&&!f.hidden&&st.display!=='none'&&st.visibility!=='hidden'});"
        "})()"
    )
    try:
        value = _decode(raw)
    except Exception:
        return {"mounted": False, "visible": False}
    return value if isinstance(value, dict) else {"mounted": False, "visible": False}


def _backend_observation(api, fixture):
    session_id = fixture["sessionId"]
    variables, detail = _session_vars(api, session_id)
    turns = detail.get("turns") if isinstance(detail.get("turns"), list) else []
    events_raw = _api(api, "sessions/vars/events?sessionId=" + quote(session_id, safe="") + "&limit=50")
    events = events_raw.get("events") if isinstance(events_raw, dict) else []
    if not isinstance(events, list):
        events = []
    event_ids = [e.get("id") for e in events if isinstance(e, dict) and isinstance(e.get("id"), int)]
    last_source = ""
    if events and isinstance(events[0], dict):
        last_source = str(events[0].get("source") or "")
    snapshot_list = [_turn_snapshot_coins(t) for t in turns if isinstance(t, dict)]
    return {
        "turnCount": len(turns),
        "sessionCoins": _coins(variables),
        "eventCount": len(events),
        "lastEventId": max(event_ids) if event_ids else None,
        "lastEventSource": last_source,
        "turnSnapshotCoins": snapshot_list[:3] + (snapshot_list[-1:] if len(snapshot_list) > 3 else []),
        "lastFloorSnapshotCoins": snapshot_list[-1] if snapshot_list else None,
        "historicalSnapshotCoins": snapshot_list[0] if snapshot_list else None,
        "participants": [t.get("role") for t in turns[:4] if isinstance(t, dict)],
    }


def _missing_points(hud, sentinel, visibility):
    missing = ["host_internal_dispatch_call", "pixel_compositor_paint"]
    if hud is None:
        missing.append("hud_panel_report")
    elif hud.get("snapshotError"):
        missing.append("hud_message_snapshot")
    if sentinel is None:
        missing.append("sentinel_sibling_report")
    if not visibility.get("visible"):
        missing.append("hud_frame_visibility")
    return missing


def _observation_payload(fixture, backend, hud, sentinel, visibility, extra_stages=None):
    name = fixture.get("name")
    frame_mounted = bool(visibility.get("mounted"))
    frame_visible = bool(visibility.get("visible"))
    live = backend.get("sessionCoins")
    hud_live = hud.get("lastSyncCoins") if isinstance(hud, dict) else None
    hud_event = hud.get("lastEventCoins") if isinstance(hud, dict) else None
    sent_live = sentinel.get("lastCoins") if isinstance(sentinel, dict) else None
    visible_coins = hud.get("visibleCoins") if isinstance(hud, dict) else None
    painted_coins = hud.get("paintedCoins") if isinstance(hud, dict) else None

    if isinstance(hud, dict):
        panel = {
            "syncReceipts": int(hud.get("syncReceipts") or 0),
            "eventReceipts": int(hud.get("eventReceipts") or 0),
            "paintCount": int(hud.get("paintCount") or 0),
            "paintedCount": int(hud.get("paintedCount") or 0),
            "lastSyncCoins": hud_live,
            "lastEventCoins": hud_event,
            "visibleCoins": visible_coins,
            "paintedCoins": painted_coins,
            "floor": hud.get("floor"),
            "ownFloorSnapshotCoins": hud.get("ownFloor"),
            "historicalSnapshotCoins": hud.get("historicalFloor"),
            "error": hud.get("error"),
            "snapshotError": hud.get("snapshotError"),
        }
    else:
        panel = None
    if isinstance(sentinel, dict):
        sentinel_out = {
            "syncReceipts": int(sentinel.get("syncReceipts") or 0),
            "eventReceipts": int(sentinel.get("eventReceipts") or 0),
            "lastCoins": sent_live,
            "writes": int(sentinel.get("writes") or 0),
            "error": sentinel.get("error"),
        }
    else:
        sentinel_out = None

    if extra_stages is not None:
        stages = extra_stages
    else:
        stages = {
            "backend_committed": {
                "observed": live is not None,
                "evidence": {"channel": "GET sessions/detail", "sessionCoins": live},
            },
            "event_dispatched": {
                "observed": bool(sentinel_out and sentinel_out["syncReceipts"] > 0 and sent_live == live),
                "evidence": {
                    "channel": "sibling_sentinel_iframe",
                    "syncReceipts": sentinel_out["syncReceipts"] if sentinel_out else 0,
                    "lastCoins": sent_live,
                    "note": "sibling panel only observes host broadcast; it never writes variables",
                },
            },
            "panel_received": {
                "observed": bool(
                    panel and panel["syncReceipts"] > 0 and panel["eventReceipts"] > 0
                    and hud_live == live and hud_event == live
                ),
                "evidence": {
                    "syncReceipts": panel["syncReceipts"] if panel else 0,
                    "eventReceipts": panel["eventReceipts"] if panel else 0,
                    "lastSyncCoins": hud_live,
                    "lastEventCoins": hud_event,
                },
            },
            "visible_repaint": {
                "observed": bool(
                    panel and frame_visible and visible_coins == live
                    and painted_coins == live and panel["paintCount"] > 0
                ),
                "evidence": {
                    "domTextCoins": visible_coins,
                    "rafPaintedCoins": painted_coins,
                    "paintCount": panel["paintCount"] if panel else 0,
                    "frameVisible": frame_visible,
                },
            },
        }

    own_snapshot = panel["ownFloorSnapshotCoins"] if panel else backend.get("lastFloorSnapshotCoins")
    historical_snapshot = panel["historicalSnapshotCoins"] if panel else backend.get("historicalSnapshotCoins")
    expected_snapshots = fixture.get("snapshots") or {}
    historical_scope = {
        "liveScope": "session live variables",
        "currentFloorId": panel["floor"] if panel else None,
        "ownFloorSnapshotCoins": own_snapshot,
        "historicalFloorId": 0,
        "historicalFloorSnapshotCoins": historical_snapshot,
        "backendHistoricalSnapshotCoins": backend.get("historicalSnapshotCoins"),
        "backendLatestSnapshotCoins": backend.get("lastFloorSnapshotCoins"),
        "snapshotsMatchFixture": (
            not expected_snapshots
            or (own_snapshot == expected_snapshots.get("ownFloor")
                and historical_snapshot == expected_snapshots.get("historicalFloor"))
        ),
        "differsFromLiveIsExpected": True,
        "note": "floor snapshots are immutable historical message scope; differing from live session vars is not a desync",
    }

    return {
        "fixture": name,
        "sessionId": fixture.get("sessionId"),
        "token": fixture.get("token"),
        "sanitized": True,
        "backend": {
            "committed": live is not None,
            "sessionCoins": live,
            "turnCount": backend.get("turnCount"),
            "eventCount": backend.get("eventCount"),
            "lastEventId": backend.get("lastEventId"),
            "lastEventSource": backend.get("lastEventSource"),
            "historicalSnapshotCoins": backend.get("historicalSnapshotCoins"),
            "latestSnapshotCoins": backend.get("lastFloorSnapshotCoins"),
        },
        "frame": dict(visibility),
        "panel": panel,
        "sentinel": sentinel_out,
        "stages": stages,
        "missing_observation_points": _missing_points(hud, sentinel, visibility),
        "observation_channels": {
            "backend": "api sessions/detail + sessions/vars/events",
            "event_dispatch": "synthetic sibling sentinel iframe postMessage receipt",
            "panel_receipt": "synthetic HUD iframe raw sync + Mvu VARIABLE_UPDATE_ENDED counters",
            "visible_repaint": "HUD DOM text + requestAnimationFrame paint + parent iframe visibility",
            "historical_scope": "HUD getVariables({type:'message'})/backend turn postVarsJson",
        },
        "historical_message_scope": historical_scope,
        "scopes": {
            "session": fixture.get("sessionId"),
            "live": "session live variables",
            "floor": panel["floor"] if panel else None,
            "swipeIndex": None,
            "messageSnapshot": "immutable per-floor postVarsJson; not live session state",
        },
    }


def inspect_hud(browser, api, fixture):
    """Read the current cafe HUD observation state without mutating the session."""
    if not isinstance(fixture, dict) or not fixture.get("sessionId"):
        raise ValueError("fixture metadata is missing sessionId")
    if fixture.get("name") != "cafe":
        backend = _backend_observation(api, fixture)
        return _observation_payload(
            fixture, backend, None, None,
            {"mounted": False, "visible": False},
            extra_stages={
                "backend_committed": {
                    "observed": backend.get("sessionCoins") is not None,
                    "evidence": {"channel": "GET sessions/detail", "sessionCoins": backend.get("sessionCoins")},
                },
                "event_dispatched": {"observed": False, "evidence": {"channel": "not_applicable"}},
                "panel_received": {"observed": False, "evidence": {"channel": "not_applicable"}},
                "visible_repaint": {"observed": False, "evidence": {"channel": "not_applicable"}},
            },
        )
    backend = _backend_observation(api, fixture)
    hud = _request_report(browser, "ptdevHud", fixture.get("frameTitle"))
    sentinel = _request_report(browser, "ptdevSentinel", fixture.get("sentinelTitle"))
    visibility = _frame_visibility(browser, fixture.get("frameTitle"))
    return _observation_payload(fixture, backend, hud, sentinel, visibility)


def exercise_hud(browser, api, fixture):
    """Apply one real UI-applied variable change and require every HUD stage."""
    if not isinstance(fixture, dict) or fixture.get("name") != "cafe":
        raise ValueError("exercise_hud requires the cafe fixture")
    open_fixture(browser, fixture)
    baseline_view = inspect_hud(browser, api, fixture)
    if baseline_view.get("panel") is None or baseline_view.get("sentinel") is None:
        missing = baseline_view.get("missing_observation_points") or []
        raise AssertionError("cafe HUD unavailable before exercise; missing=" + ",".join(missing))
    if baseline_view["frame"].get("visible") is not True:
        raise AssertionError("cafe HUD frame is not visible before exercise")
    baseline_coins = baseline_view["backend"].get("sessionCoins")
    if baseline_coins is None:
        raise AssertionError("cafe backend variables have no coins value")
    base_hud = copy.deepcopy(baseline_view["panel"])
    base_sentinel = copy.deepcopy(baseline_view["sentinel"])
    base_backend = copy.deepcopy(baseline_view["backend"])
    base_snapshots = copy.deepcopy(baseline_view["historical_message_scope"])
    target = baseline_coins + CAFE_STEP

    variables, _ = _session_vars(api, fixture["sessionId"])
    next_vars = copy.deepcopy(variables)
    stat = next_vars.get("stat_data")
    if not isinstance(stat, dict):
        stat = {}
        next_vars["stat_data"] = stat
    stat["coins"] = target
    vars_json = json.dumps(next_vars, ensure_ascii=False, indent=2)
    editor_js = (
        "(function(){var e=document.getElementById('varsEditor');var b=document.getElementById('btnApplyVars');"
        "if(!e||!b)return false;e.value=" + json.dumps(vars_json) + ";b.click();return true;})()"
    )
    if not browser.js(editor_js):
        raise AssertionError("vars editor controls are missing")

    deadline = time.time() + 12
    committed_backend = None
    while time.time() < deadline:
        try:
            current_vars, _detail = _session_vars(api, fixture["sessionId"])
            if _coins(current_vars) == target:
                committed_backend = _backend_observation(api, fixture)
                break
        except Exception:
            pass
        time.sleep(0.15)
    if committed_backend is None:
        raise AssertionError("backend variable commit not observed for cafe HUD exercise")

    new_event = committed_backend.get("lastEventId") != base_backend.get("lastEventId")
    committed_ok = committed_backend.get("sessionCoins") == target and new_event

    hud = None
    sentinel = None
    visibility = {"mounted": False, "visible": False}
    stages = {}
    loop_deadline = time.time() + 10
    while time.time() < loop_deadline:
        hud = _request_report(browser, "ptdevHud", fixture.get("frameTitle"), timeout=3)
        sentinel = _request_report(browser, "ptdevSentinel", fixture.get("sentinelTitle"), timeout=3)
        visibility = _frame_visibility(browser, fixture.get("frameTitle"))
        panel = hud if isinstance(hud, dict) else {}
        sent = sentinel if isinstance(sentinel, dict) else {}
        sent_sync_delta = int(sent.get("syncReceipts") or 0) - int(base_sentinel.get("syncReceipts") or 0)
        sent_event_delta = int(sent.get("eventReceipts") or 0) - int(base_sentinel.get("eventReceipts") or 0)
        hud_sync_delta = int(panel.get("syncReceipts") or 0) - int(base_hud.get("syncReceipts") or 0)
        hud_event_delta = int(panel.get("eventReceipts") or 0) - int(base_hud.get("eventReceipts") or 0)
        paint_delta = int(panel.get("paintCount") or 0) - int(base_hud.get("paintCount") or 0)
        painted_delta = int(panel.get("paintedCount") or 0) - int(base_hud.get("paintedCount") or 0)
        stages = {
            "backend_committed": {
                "observed": bool(committed_ok),
                "evidence": {
                    "channel": "varsEditor + btnApplyVars -> POST sessions/vars -> GET sessions/detail",
                    "fromCoins": baseline_coins,
                    "toCoins": committed_backend.get("sessionCoins"),
                    "newEventId": committed_backend.get("lastEventId"),
                },
            },
            "event_dispatched": {
                "observed": bool(sent_sync_delta > 0 and sent.get("lastCoins") == target),
                "evidence": {
                    "channel": "sibling_sentinel_iframe",
                    "syncReceiptDelta": sent_sync_delta,
                    "eventReceiptDelta": sent_event_delta,
                    "lastCoins": sent.get("lastCoins"),
                    "writes": int(sent.get("writes") or 0),
                },
            },
            "panel_received": {
                "observed": bool(
                    hud_sync_delta > 0 and hud_event_delta > 0
                    and panel.get("lastSyncCoins") == target
                    and panel.get("lastEventCoins") == target
                ),
                "evidence": {
                    "syncReceiptDelta": hud_sync_delta,
                    "eventReceiptDelta": hud_event_delta,
                    "lastSyncCoins": panel.get("lastSyncCoins"),
                    "lastEventCoins": panel.get("lastEventCoins"),
                },
            },
            "visible_repaint": {
                "observed": bool(
                    visibility.get("visible") is True
                    and paint_delta > 0 and painted_delta > 0
                    and panel.get("visibleCoins") == target
                    and panel.get("paintedCoins") == target
                ),
                "evidence": {
                    "domTextCoins": panel.get("visibleCoins"),
                    "rafPaintedCoins": panel.get("paintedCoins"),
                    "paintDelta": paint_delta,
                    "paintedDelta": painted_delta,
                    "frameVisible": visibility.get("visible") is True,
                },
            },
        }
        if all(stage["observed"] for stage in stages.values()):
            break
        time.sleep(0.15)

    result = _observation_payload(fixture, committed_backend, hud, sentinel, visibility, extra_stages=stages)
    final_vars, _ = _session_vars(api, fixture["sessionId"])
    snapshots_after = result["historical_message_scope"]
    historical_unchanged = bool(
        snapshots_after.get("ownFloorSnapshotCoins") == base_snapshots.get("ownFloorSnapshotCoins")
        and snapshots_after.get("historicalFloorSnapshotCoins") == base_snapshots.get("historicalFloorSnapshotCoins")
        and snapshots_after.get("backendHistoricalSnapshotCoins") == base_snapshots.get("backendHistoricalSnapshotCoins")
        and snapshots_after.get("backendLatestSnapshotCoins") == base_snapshots.get("backendLatestSnapshotCoins")
        and snapshots_after.get("ownFloorSnapshotCoins") == fixture.get("snapshots", {}).get("ownFloor")
        and snapshots_after.get("historicalFloorSnapshotCoins") == fixture.get("snapshots", {}).get("historicalFloor")
    )
    result["historical_message_scope"]["snapshotsUnchangedByLiveEdit"] = historical_unchanged
    result["historical_message_scope"]["liveCoinsAfter"] = _coins(final_vars)
    result["baseline"] = {"coins": baseline_coins, "targetCoins": target}
    result["sentinelNoWrites"] = bool(
        isinstance(sentinel, dict) and int(sentinel.get("writes") or 0) == 0
        and final_vars == next_vars
    )
    result["ok"] = bool(
        all(stage["observed"] for stage in stages.values())
        and historical_unchanged
        and result["sentinelNoWrites"]
    )
    if not result["ok"]:
        failed = [name for name, stage in stages.items() if not stage["observed"]]
        if not historical_unchanged:
            failed.append("historical_message_scope")
        if not result["sentinelNoWrites"]:
            failed.append("sentinel_no_writes")
        detail = {
            "failed": failed,
            "baselineCoins": baseline_coins,
            "targetCoins": target,
            "backendCoins": committed_backend.get("sessionCoins"),
            "hudDeltaSync": stages.get("panel_received", {}).get("evidence", {}).get("syncReceiptDelta"),
            "hudDeltaEvent": stages.get("panel_received", {}).get("evidence", {}).get("eventReceiptDelta"),
            "visibleCoins": stages.get("visible_repaint", {}).get("evidence", {}).get("domTextCoins"),
            "frameVisible": visibility.get("visible"),
        }
        raise AssertionError("cafe HUD exercise failed: " + json.dumps(detail, ensure_ascii=False, sort_keys=True))
    return result
