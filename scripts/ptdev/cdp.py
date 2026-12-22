"""Chrome DevTools Protocol client for Pi-Tavern development diagnostics.

Works against Edge or WebView2 targets discovered by the caller. One
serialized WebSocket connection handles interleaved CDP events and exposes
fixed diagnostic operations: theme switching, DOM/layout inspection,
redacted console/exception/network summaries and PNG screenshots.
"""
from __future__ import annotations

import binascii
import base64
import json
import re
import select
import threading
import time

import websocket

THEMES = ("dark", "light", "cassette", "crimson", "sky")
MAX_ENTRIES = 100
MAX_PENDING_REQUESTS = 4096
MAX_MESSAGE_CHARS = 400

_REDACTIONS = (
    (re.compile(r"data:[^\s\"'<>]+", re.I), "<data>"),
    (re.compile(r"(?:https?|wss?|file)://[^\s\"'<>]+", re.I), "<url>"),
    (re.compile(r"\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*"), "<jwt>"),
    (re.compile(r"\b(?:sk|pk|rk|ghp|gho|github_pat|xox[abp])[-_][A-Za-z0-9_-]{8,}"), "<token>"),
    (re.compile(r"\bBearer\s+[A-Za-z0-9._~+/=-]+", re.I), "Bearer <redacted>"),
    (
        re.compile(
            r"(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|bridge[_-]?token|token|secret|"
            r"authorization|password|passwd|cookie)\b([\"']?\s*[:=]\s*[\"']?)[^\s\"',;}]+"
        ),
        r"\1\2<redacted>",
    ),
    (
        re.compile(
            r"(?:\b[A-Za-z]:\\|\\\\[^\s\"'\\]+\\|/(?:Users|home|var/folders|tmp|private)/)[^\s\"']*"
        ),
        "<path>",
    ),
    (re.compile(r"\b[A-Za-z0-9+/_-]{32,}={0,2}\b"), "<token>"),
)


def redact(text):
    """Strip URLs, paths, data URLs, credentials and long tokens from text."""
    value = "" if text is None else str(text)
    for pattern, replacement in _REDACTIONS:
        value = pattern.sub(replacement, value)
    value = re.sub(r"\s+", " ", value).strip()
    if len(value) > MAX_MESSAGE_CHARS:
        value = value[: MAX_MESSAGE_CHARS - 1] + "…"
    return value


def _error_code(error_text):
    match = re.search(r"ERR_[A-Z0-9_]+", str(error_text or ""))
    return match.group(0) if match else "unknown"


class CDPError(RuntimeError):
    """CDP transport, protocol or evaluation failure."""


class CDPTimeout(TimeoutError):
    """CDP call or wait condition exceeded its deadline."""


class Browser:
    """Serialized CDP session bound to one page target WebSocket URL."""

    POLL_INTERVAL = 0.1

    def __init__(self, socket_url, timeout=20):
        if not isinstance(socket_url, str) or not socket_url.startswith(("ws://", "wss://")):
            raise ValueError("socket_url must be a ws:// or wss:// URL")
        self.socket_url = socket_url
        self.timeout = timeout
        self._lock = threading.RLock()
        self._seq = 0
        self._closed = False
        self._errors = []
        self._error_dropped = 0
        self._error_counts = {
            "exception": 0,
            "console_error": 0,
            "console_warning": 0,
            "log_error": 0,
            "log_warning": 0,
        }
        self._net_pending = {}
        self._net_total = 0
        self._net_states = {
            "pending": 0,
            "succeeded": 0,
            "http_error": 0,
            "failed": 0,
            "aborted": 0,
            "dropped": 0,
        }
        self._net_status_groups = {"2xx": 0, "3xx": 0, "4xx": 0, "5xx": 0, "other": 0}
        self._net_by_type = {}
        self._net_errors = {}
        try:
            self.ws = websocket.create_connection(
                socket_url, timeout=timeout, suppress_origin=True
            )
        except Exception as exc:
            raise CDPError(f"cannot connect CDP target: {type(exc).__name__}") from exc
        try:
            for domain, required in (
                ("Runtime", True),
                ("Page", True),
                ("Log", False),
                ("Network", False),
            ):
                try:
                    self.call(f"{domain}.enable")
                except CDPError:
                    if required:
                        raise
        except Exception:
            self._close_socket()
            raise

    # -- transport ---------------------------------------------------------

    def _close_socket(self):
        self._closed = True
        try:
            self.ws.close()
        except Exception:
            pass
        sock = getattr(self.ws, "sock", None)
        if sock is not None:
            try:
                sock.close()
            except Exception:
                pass

    def close(self):
        with self._lock:
            if self._closed:
                return
            self._close_socket()

    def __enter__(self):
        return self

    def __exit__(self, *exc_info):
        self.close()

    def call(self, method, **params):
        """Send one CDP command and return its result dict."""
        if not isinstance(method, str) or not method or "." not in method:
            raise ValueError("method must be a CDP domain.command name")
        with self._lock:
            if self._closed:
                raise CDPError("CDP connection is closed")
            self._seq += 1
            ident = self._seq
            payload = {"id": ident, "method": method}
            if params:
                payload["params"] = params
            try:
                self.ws.send(json.dumps(payload, ensure_ascii=False))
            except Exception as exc:
                raise CDPError(f"CDP send failed for {method}: {type(exc).__name__}") from exc
            deadline = time.monotonic() + self.timeout
            try:
                while True:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise CDPTimeout(f"CDP timeout waiting for {method}")
                    self.ws.settimeout(remaining)
                    try:
                        raw = self.ws.recv()
                    except websocket.WebSocketTimeoutException as exc:
                        raise CDPTimeout(f"CDP timeout waiting for {method}") from exc
                    except (websocket.WebSocketConnectionClosedException, OSError, ValueError) as exc:
                        raise CDPError(f"CDP connection lost during {method}") from exc
                    if not raw:
                        raise CDPError(f"CDP connection closed during {method}")
                    try:
                        message = json.loads(raw)
                    except (TypeError, ValueError):
                        continue
                    if not isinstance(message, dict):
                        continue
                    if "method" in message:
                        self._on_event(message["method"], message.get("params") or {})
                        continue
                    if message.get("id") != ident:
                        continue
                    if "error" in message:
                        error = message.get("error")
                        if isinstance(error, dict):
                            code = error.get("code", "")
                            text = redact(error.get("message", ""))
                        else:
                            code, text = "", redact(error)
                        raise CDPError(f"{method} failed ({code}): {text}")
                    result = message.get("result")
                    return result if isinstance(result, dict) else {}
            finally:
                try:
                    self.ws.settimeout(self.timeout)
                except Exception:
                    pass

    def _drain(self):
        """Consume already-buffered CDP events without blocking. Hold the lock."""
        if self._closed:
            return
        sock = getattr(self.ws, "sock", None)
        if sock is None:
            return
        for _ in range(1000):
            try:
                ready, _, _ = select.select([sock], [], [], 0)
            except (OSError, ValueError):
                return
            if not ready:
                return
            try:
                self.ws.settimeout(1)
                raw = self.ws.recv()
            except (
                websocket.WebSocketTimeoutException,
                websocket.WebSocketConnectionClosedException,
                OSError,
                ValueError,
            ):
                return
            finally:
                try:
                    self.ws.settimeout(self.timeout)
                except Exception:
                    pass
            if not raw:
                return
            try:
                message = json.loads(raw)
            except (TypeError, ValueError):
                continue
            if isinstance(message, dict) and "method" in message:
                self._on_event(message["method"], message.get("params") or {})

    def js(self, code):
        """Evaluate JS and return its value. Internal helper, not for CLI use."""
        if not isinstance(code, str) or not code:
            raise ValueError("code must be a non-empty string")
        result = self.call(
            "Runtime.evaluate", expression=code, returnByValue=True, awaitPromise=True
        )
        details = result.get("exceptionDetails")
        if details:
            exception = details.get("exception") if isinstance(details, dict) else None
            text = ""
            if isinstance(exception, dict):
                text = exception.get("description") or exception.get("value") or ""
            if not text and isinstance(details, dict):
                text = details.get("text") or ""
            lines = str(text).splitlines()
            raise CDPError("JS exception: " + redact(lines[0] if lines else "unknown"))
        remote = result.get("result")
        if not isinstance(remote, dict):
            return None
        return remote.get("value")

    def until(self, code, description, timeout=15):
        """Poll JS until it returns a truthy value; raise CDPTimeout otherwise."""
        if not isinstance(description, str) or not description:
            raise ValueError("description must be a non-empty string")
        deadline = time.monotonic() + max(0.0, float(timeout))
        last_error = None
        while True:
            try:
                value = self.js(code)
                if value:
                    return value
            except CDPError as exc:
                last_error = exc
            if time.monotonic() >= deadline:
                suffix = f" ({type(last_error).__name__})" if last_error else ""
                raise CDPTimeout(f"wait failed: {description} after {timeout}s{suffix}")
            time.sleep(min(self.POLL_INTERVAL, max(0.0, deadline - time.monotonic())))

    # -- event handlers ----------------------------------------------------

    def _on_event(self, method, params):
        if method == "Runtime.consoleAPICalled":
            self._on_console(params)
        elif method == "Runtime.exceptionThrown":
            self._on_exception(params)
        elif method == "Log.entryAdded":
            self._on_log_entry(params)
        elif method.startswith("Network."):
            self._on_network(method, params)

    def _record_error(self, kind, level, message):
        key = kind if kind == "exception" else f"{kind}_{level}"
        if key not in self._error_counts:
            return
        self._error_counts[key] += 1
        self._errors.append({"kind": kind, "level": level, "message": redact(message)})
        if len(self._errors) > MAX_ENTRIES:
            self._errors.pop(0)
            self._error_dropped += 1

    def _on_console(self, params):
        ctype = params.get("type", "log")
        if ctype in ("error", "assert"):
            level = "error"
        elif ctype == "warning":
            level = "warning"
        else:
            return
        parts = []
        for arg in params.get("args") or []:
            if not isinstance(arg, dict):
                parts.append(str(arg))
            elif "value" in arg:
                value = arg["value"]
                if isinstance(value, str):
                    parts.append(value)
                elif isinstance(value, (dict, list)):
                    parts.append(json.dumps(value, ensure_ascii=False, default=str))
                else:
                    parts.append(str(value))
            elif arg.get("description") is not None:
                parts.append(str(arg["description"]))
            elif arg.get("unserializableValue") is not None:
                parts.append(str(arg["unserializableValue"]))
        text = " ".join(part for part in parts if part) or f"console.{ctype}"
        self._record_error("console", level, text)

    def _on_exception(self, params):
        details = params.get("exceptionDetails") or {}
        exception = details.get("exception") or {}
        text = ""
        if isinstance(exception, dict):
            text = exception.get("description") or exception.get("value") or ""
        if not text:
            text = details.get("text") or "Uncaught exception"
        lines = str(text).splitlines()
        self._record_error("exception", "error", lines[0] if lines else "Uncaught exception")

    def _on_log_entry(self, params):
        entry = params.get("entry") or {}
        level = entry.get("level")
        if level == "error":
            name = "error"
        elif level == "warning":
            name = "warning"
        else:
            return
        self._record_error("log", name, entry.get("text") or f"log.{name}")

    def _net_bucket(self, request_type):
        return self._net_by_type.setdefault(
            request_type, {"total": 0, "http_error": 0, "failed": 0, "aborted": 0, "dropped": 0}
        )

    def _on_network(self, method, params):
        request_id = params.get("requestId")
        if not request_id:
            return
        if method == "Network.requestWillBeSent":
            if request_id in self._net_pending:
                return
            if len(self._net_pending) >= MAX_PENDING_REQUESTS:
                oldest = next(iter(self._net_pending))
                meta = self._net_pending.pop(oldest)
                self._net_states["pending"] -= 1
                self._net_states["dropped"] += 1
                self._net_bucket(meta["type"])["dropped"] += 1
            request_type = str(params.get("type") or "Other")
            request = params.get("request") or {}
            method_name = str(request.get("method") or "GET")[:12]
            self._net_pending[request_id] = {"type": request_type, "method": method_name, "status": None}
            self._net_total += 1
            self._net_states["pending"] += 1
            self._net_bucket(request_type)["total"] += 1
            return
        meta = self._net_pending.get(request_id)
        if meta is None:
            return
        if method == "Network.responseReceived":
            status = (params.get("response") or {}).get("status")
            if isinstance(status, (int, float)):
                meta["status"] = int(status)
        elif method == "Network.loadingFinished":
            self._net_pending.pop(request_id, None)
            self._net_states["pending"] -= 1
            status = meta.get("status")
            if status is None:
                state = "succeeded"
            else:
                group = f"{status // 100}xx" if status >= 100 else "other"
                if group not in ("2xx", "3xx", "4xx", "5xx"):
                    group = "other"
                self._net_status_groups[group] += 1
                state = "http_error" if group in ("4xx", "5xx") else "succeeded"
            self._net_states[state] += 1
            if state != "succeeded":
                self._net_bucket(meta["type"])[state] += 1
        elif method == "Network.loadingFailed":
            self._net_pending.pop(request_id, None)
            self._net_states["pending"] -= 1
            canceled = bool(params.get("canceled")) or _error_code(params.get("errorText")) == "ERR_ABORTED"
            state = "aborted" if canceled else "failed"
            self._net_states[state] += 1
            self._net_bucket(meta["type"])[state] += 1
            if not canceled:
                code = _error_code(params.get("errorText"))
                self._net_errors[code] = self._net_errors.get(code, 0) + 1

    # -- diagnostics -------------------------------------------------------

    _THEME_STATE_JS = r"""(() => { /* pt:theme-state */
  const shell = document.querySelector('#appShell');
  const panel = document.querySelector('#appearancePanel');
  const options = panel ? [...panel.querySelectorAll('[data-style]')].map(b => b.dataset.style) : [];
  if (!shell || !options.length) return null;
  const lobby = document.querySelector('#skyLobby');
  const menu = document.querySelector('#inkMenu');
  return {
    theme: shell.dataset.theme || '',
    inScene: shell.classList.contains('in-scene'),
    lobby: !!(lobby && lobby.open),
    menu: !!(menu && menu.open),
    options
  };
})()"""

    _THEME_DISMISS_JS = r"""(() => { /* pt:theme-dismiss */
  const lobby = document.querySelector('#skyLobby');
  if (lobby && lobby.open) {
    const back = lobby.querySelector('[data-sky="back"]');
    if (back) back.click(); else lobby.close();
  }
  const menu = document.querySelector('#inkMenu');
  if (menu && menu.open) {
    const back = document.querySelector('#inkBack');
    if (back) back.click(); else menu.close();
  }
  return true;
})()"""

    _THEME_PANEL_JS = r"""(() => { /* pt:theme-panel */
  const panel = document.querySelector('#appearancePanel');
  if (panel && !panel.matches(':popover-open')) {
    const button = document.querySelector('#btnAppearance');
    if (button) button.click();
  }
  return true;
})()"""

    _THEME_CRIMSON_JS = r"""(() => { /* pt:theme-crimson */
  const menu = document.querySelector('#inkMenu');
  if (!menu || !menu.open) return 'closed';
  const resume = document.querySelector('#inkResume');
  if (resume && !resume.hidden) { resume.click(); return 'resume'; }
  const back = document.querySelector('#inkBack');
  if (back) { back.click(); return 'back'; }
  menu.close();
  return 'closed';
})()"""

    _THEME_SKY_JS = r"""(() => { /* pt:theme-sky */
  const lobby = document.querySelector('#skyLobby');
  if (!lobby || !lobby.open) return 'closed';
  const start = document.querySelector('#skyStart');
  if (start && (start.textContent || '').includes('继续故事')) { start.click(); return 'start'; }
  const back = lobby.querySelector('[data-sky="back"]');
  if (back) { back.click(); return 'back'; }
  lobby.close();
  return 'closed';
})()"""

    def theme(self, name):
        """Switch appearance theme and enter the story view for that theme."""
        if name not in THEMES:
            raise ValueError(f"unknown theme: {name!r}; expected one of {', '.join(THEMES)}")
        state = self.until(self._THEME_STATE_JS, "theme controls ready", 15)
        if name not in state["options"]:
            raise CDPError(f"theme option unavailable: {name}")
        previous = state["theme"]
        changed = previous != name
        if changed:
            if state["lobby"] or state["menu"]:
                self.js(self._THEME_DISMISS_JS)
            self.js(self._THEME_PANEL_JS)
            clicked = self.js(
                "(() => { const b = document.querySelector('#appearancePanel [data-style="
                + json.dumps(name)
                + "]'); if (!b) return 'missing'; b.click(); return 'clicked'; })()"
            )
            if clicked != "clicked":
                raise CDPError(f"theme option unavailable: {name}")
            self.until(
                "document.querySelector('#appShell')?.dataset.theme === " + json.dumps(name),
                f"theme {name} applied",
                10,
            )
            state = self.js(self._THEME_STATE_JS)
        action = "none"
        if name == "crimson" and state["menu"]:
            action = self.js(self._THEME_CRIMSON_JS)
            self.until(
                "!document.querySelector('#inkMenu')?.open", "crimson story view", 10
            )
        elif name == "sky" and state["lobby"]:
            action = self.js(self._THEME_SKY_JS)
            self.until(
                "!document.querySelector('#skyLobby')?.open", "sky story view", 10
            )
        final = self.js(self._THEME_STATE_JS)
        if not isinstance(final, dict) or final.get("theme") != name:
            raise CDPError(f"theme changed unexpectedly: {final and final.get('theme')}")
        return {
            "ok": not final["lobby"] and not final["menu"],
            "theme": final["theme"],
            "previous": previous,
            "changed": changed,
            "action": action,
            "in_story": not final["lobby"] and not final["menu"],
            "in_scene": bool(final["inScene"]),
            "lobby_open": bool(final["lobby"]),
            "menu_open": bool(final["menu"]),
        }

    _INSPECT_JS = r"""(() => { /* pt:inspect */
  const round = v => Math.round(Number(v) || 0);
  const rectOf = el => {
    if (!el) return null;
    const r = el.getBoundingClientRect();
    return {x: round(r.x), y: round(r.y), width: round(r.width), height: round(r.height)};
  };
  const shown = el => !!el && !el.hidden && el.getClientRects().length > 0;
  const shell = document.querySelector('#appShell');
  const sidebar = document.querySelector('#leftSidebar');
  const right = document.querySelector('#rightPane');
  const viewport = document.querySelector('#messageViewport');
  const list = document.querySelector('#messageList');
  const form = document.querySelector('#composerForm');
  const send = document.querySelector('#btnSend');
  const toast = document.querySelector('#toastBar');
  const vpRect = viewport ? viewport.getBoundingClientRect() : null;
  const listRect = list ? list.getBoundingClientRect() : null;
  const rows = [...document.querySelectorAll('#messageList .msg-row')].map(row => {
    const r = row.getBoundingClientRect();
    const idx = Number(row.dataset.virtualIndex);
    const floor = Number(row.dataset.floor);
    return {
      index: Number.isFinite(idx) ? idx : null,
      floor: Number.isFinite(floor) && floor > 0 ? floor : null,
      role: row.classList.contains('msg-user') ? 'user' : 'assistant',
      top: listRect ? round(r.top - listRect.top) : 0,
      height: round(r.height),
      visible: !!vpRect && r.bottom > vpRect.top && r.top < vpRect.bottom,
      iframes: row.querySelectorAll('iframe').length,
      sleeping_panels: row.querySelectorAll('.inline-iframe-sleep').length
    };
  });
  const progress = document.querySelector('#storyProgress');
  const progressMatch = progress ? /(\d+)\s*楼/.exec(progress.textContent || '') : null;
  const tapeTotal = document.querySelector('#tapeTotal');
  const parsedTape = tapeTotal ? parseInt((tapeTotal.textContent || '').trim(), 10) : NaN;
  const maxFloor = rows.reduce((m, r) => Math.max(m, r.floor || 0), 0);
  const totalFloors = progressMatch ? Number(progressMatch[1]) : (Number.isFinite(parsedTape) ? parsedTape : maxFloor);
  const iframes = [...document.querySelectorAll('iframe')].map(el => {
    const name = el.getAttribute('name') || '';
    const kind = el.id === 'scriptHostFrame' ? 'script_host' : el.id === 'artifactFrame' ? 'artifact' :
      name.startsWith('TH-message') ? 'message' : name.startsWith('TH-script') ? 'script' : 'other';
    return {
      kind,
      id: el.id || '',
      class: String(el.className || ''),
      in_message_row: !!el.closest('#messageList'),
      visible: shown(el),
      width: round(el.getBoundingClientRect().width),
      height: round(el.getBoundingClientRect().height),
      sandbox: el.getAttribute('sandbox') || '',
      has_srcdoc: el.hasAttribute('srcdoc'),
      srcdoc_length: (el.getAttribute('srcdoc') || '').length
    };
  });
  const nav = performance.getEntriesByType ? performance.getEntriesByType('navigation')[0] : null;
  const mem = performance.memory;
  const scrollHeight = viewport ? viewport.scrollHeight : 0;
  const clientHeight = viewport ? viewport.clientHeight : 0;
  const scrollTop = viewport ? viewport.scrollTop : 0;
  return {
    layout: {
      theme: shell ? (shell.dataset.theme || '') : '',
      in_scene: !!(shell && shell.classList.contains('in-scene')),
      viewport: {width: round(innerWidth), height: round(innerHeight), dpr: Number(devicePixelRatio) || 1},
      document: {
        scroll_width: round(document.documentElement.scrollWidth),
        scroll_height: round(document.documentElement.scrollHeight),
        overflow_x: document.documentElement.scrollWidth > innerWidth + 1
      },
      sidebar: {
        collapsed: !!(shell && shell.classList.contains('left-collapsed')),
        visible: shown(sidebar),
        rect: rectOf(sidebar)
      },
      right_pane: {
        collapsed: !!(shell && shell.classList.contains('right-collapsed')),
        visible: shown(right),
        rect: rectOf(right)
      },
      message_viewport: {
        rect: rectOf(viewport),
        scroll_top: round(scrollTop),
        scroll_height: round(scrollHeight),
        client_height: round(clientHeight),
        scroll_width: round(viewport ? viewport.scrollWidth : 0),
        client_width: round(viewport ? viewport.clientWidth : 0),
        at_bottom: !!viewport && scrollHeight - clientHeight - scrollTop <= 96,
        overflow_x: !!viewport && viewport.scrollWidth > viewport.clientWidth + 1
      },
      composer: {visible: shown(form), rect: rectOf(form), send_disabled: !!(send && send.disabled)},
      dialogs: {
        sky_lobby: !!(document.querySelector('#skyLobby')?.open),
        ink_menu: !!(document.querySelector('#inkMenu')?.open),
        card_library: !!(document.querySelector('#cardLibraryModal') && !document.querySelector('#cardLibraryModal').hidden),
        settings: !!(document.querySelector('#settingsModal') && !document.querySelector('#settingsModal').hidden),
        popovers: document.querySelectorAll(':popover-open').length
      },
      toast: {visible: shown(toast), rect: rectOf(toast)}
    },
    floors: {total: totalFloors, mounted: rows.length, rows},
    iframes,
    performance: {
      uptime_ms: round(performance.now()),
      dom_nodes: document.getElementsByTagName('*').length,
      iframe_count: iframes.length,
      row_count: rows.length,
      resource_entries: performance.getEntriesByType ? performance.getEntriesByType('resource').length : 0,
      js_heap_bytes: mem ? round(mem.usedJSHeapSize) : 0,
      js_heap_available: !!mem,
      dom_content_loaded_ms: nav ? round(nav.domContentLoadedEventEnd) : 0,
      load_ms: nav ? round(nav.loadEventEnd) : 0
    }
  };
})()"""

    def inspect(self):
        """Return a fixed DOM/layout/floors/iframes/performance summary (no prose)."""
        result = self.js(self._INSPECT_JS)
        if not isinstance(result, dict):
            raise CDPError("inspect returned no data")
        result["ok"] = True
        return result

    def errors(self):
        """Return accumulated, redacted console and exception summaries."""
        with self._lock:
            self._drain()
            total = sum(self._error_counts.values())
            error_total = (
                self._error_counts["exception"]
                + self._error_counts["console_error"]
                + self._error_counts["log_error"]
            )
            return {
                "ok": error_total == 0,
                "total": total,
                "error_total": error_total,
                "counts": dict(self._error_counts),
                "entries": [dict(entry) for entry in self._errors],
                "truncated": self._error_dropped,
            }

    def network(self):
        """Return accumulated request state classification without URLs or bodies."""
        with self._lock:
            self._drain()
            pending_types = {}
            for meta in self._net_pending.values():
                pending_types[meta["type"]] = pending_types.get(meta["type"], 0) + 1
            states = dict(self._net_states)
            return {
                "ok": all(states[key] == 0 for key in ("http_error", "failed", "dropped")),
                "observed": self._net_total > 0,
                "total": self._net_total,
                "pending": states["pending"],
                "states": states,
                "status_groups": dict(self._net_status_groups),
                "by_type": {name: dict(counts) for name, counts in self._net_by_type.items()},
                "errors": dict(self._net_errors),
                "pending_types": pending_types,
            }

    def screenshot(self):
        """Capture the page as PNG bytes."""
        result = self.call("Page.captureScreenshot", format="png")
        data = result.get("data")
        if not isinstance(data, str) or not data:
            raise CDPError("screenshot returned no data")
        try:
            image = base64.b64decode(data, validate=True)
        except (ValueError, binascii.Error) as exc:
            raise CDPError("screenshot returned invalid base64") from exc
        if not image.startswith(b"\x89PNG\r\n\x1a\n"):
            raise CDPError("screenshot is not a PNG image")
        return image
