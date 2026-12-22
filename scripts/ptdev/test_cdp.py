"""Self-contained tests for scripts/ptdev/cdp.py using a local fake CDP server."""
from __future__ import annotations

import base64
import hashlib
import json
import re
import socket
import socketserver
import struct
import threading
import time
import unittest

try:
    from . import cdp
except ImportError:
    import cdp

WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
FAKE_PNG = b"\x89PNG\r\n\x1a\n" + b"fake-png-body"
INSPECT_PAYLOAD = {
    "layout": {
        "theme": "sky",
        "in_scene": True,
        "viewport": {"width": 1280, "height": 800, "dpr": 1},
        "document": {"scroll_width": 1280, "scroll_height": 800, "overflow_x": False},
        "sidebar": {"collapsed": True, "visible": False, "rect": {"x": 0, "y": 0, "width": 0, "height": 0}},
        "right_pane": {"collapsed": True, "visible": False, "rect": None},
        "message_viewport": {
            "rect": {"x": 100, "y": 80, "width": 1080, "height": 600},
            "scroll_top": 420,
            "scroll_height": 2000,
            "client_height": 600,
            "scroll_width": 1080,
            "client_width": 1080,
            "at_bottom": False,
            "overflow_x": False,
        },
        "composer": {"visible": True, "rect": {"x": 100, "y": 700, "width": 1080, "height": 80}, "send_disabled": False},
        "dialogs": {"sky_lobby": False, "ink_menu": False, "card_library": False, "settings": False, "popovers": 0},
        "toast": {"visible": False, "rect": None},
    },
    "floors": {
        "total": 12,
        "mounted": 2,
        "rows": [
            {"index": 10, "floor": 11, "role": "user", "top": 0, "height": 90, "visible": True, "iframes": 0, "sleeping_panels": 0},
            {"index": 11, "floor": 12, "role": "assistant", "top": 114, "height": 480, "visible": True, "iframes": 1, "sleeping_panels": 0},
        ],
    },
    "iframes": [
        {
            "kind": "message",
            "id": "",
            "class": "inline-iframe-live",
            "in_message_row": True,
            "visible": True,
            "width": 1000,
            "height": 420,
            "sandbox": "allow-scripts allow-modals",
            "has_srcdoc": True,
            "srcdoc_length": 512,
        },
        {
            "kind": "script_host",
            "id": "scriptHostFrame",
            "class": "script-host-frame",
            "in_message_row": False,
            "visible": False,
            "width": 0,
            "height": 0,
            "sandbox": "allow-scripts",
            "has_srcdoc": True,
            "srcdoc_length": 2048,
        },
    ],
    "performance": {
        "uptime_ms": 15230,
        "dom_nodes": 640,
        "iframe_count": 2,
        "row_count": 2,
        "resource_entries": 14,
        "js_heap_bytes": 10485760,
        "js_heap_available": True,
        "dom_content_loaded_ms": 320,
        "load_ms": 460,
    },
}


def _recv_exact(conn, count):
    chunks = []
    while count:
        chunk = conn.recv(count)
        if not chunk:
            raise ConnectionError("socket closed")
        chunks.append(chunk)
        count -= len(chunk)
    return b"".join(chunks)


def _read_frame(conn):
    head = _recv_exact(conn, 2)
    opcode = head[0] & 0x0F
    masked = bool(head[1] & 0x80)
    length = head[1] & 0x7F
    if length == 126:
        length = struct.unpack("!H", _recv_exact(conn, 2))[0]
    elif length == 127:
        length = struct.unpack("!Q", _recv_exact(conn, 8))[0]
    mask = _recv_exact(conn, 4) if masked else b""
    payload = bytearray(_recv_exact(conn, length))
    if masked:
        for i in range(length):
            payload[i] ^= mask[i % 4]
    return opcode, bytes(payload)


def _encode_frame(opcode, payload):
    length = len(payload)
    header = bytearray([0x80 | opcode])
    if length < 126:
        header.append(length)
    elif length < 65536:
        header.append(126)
        header.extend(struct.pack("!H", length))
    else:
        header.append(127)
        header.extend(struct.pack("!Q", length))
    return bytes(header) + payload


class FakePage:
    """In-memory page state for the fixed JS fragments sent by cdp.Browser."""

    def __init__(self):
        self.options = list(cdp.THEMES)
        self.theme = "dark"
        self.lobby = False
        self.menu = False
        self.in_scene = False
        self.appearance_open = False
        self.click_count = 0
        self.dismiss_count = 0
        self.evaluated = []
        self.screenshot_bytes = FAKE_PNG
        self.slow_hook = None
        self.ready_after = 0

    def state(self):
        if not self.options:
            return None
        return {
            "theme": self.theme,
            "inScene": self.in_scene,
            "lobby": self.lobby,
            "menu": self.menu,
            "options": list(self.options),
        }

    def _click_option(self, expression):
        match = re.search(r'data-style="([^"]+)"', expression)
        if not match:
            return "missing"
        name = match.group(1)
        if name not in self.options:
            return "missing"
        self.click_count += 1
        self.appearance_open = False
        self.theme = name
        # Simulate real apply(): old dialogs are not auto-dismissed here.
        if name == "sky":
            self.lobby = True
            self.in_scene = True
        elif name == "crimson":
            self.menu = True
            self.in_scene = True
        else:
            self.in_scene = False
        return "clicked"

    def evaluate(self, expression):
        self.evaluated.append(expression)
        if "pt:theme-state" in expression:
            return self.state()
        if "pt:theme-dismiss" in expression:
            self.dismiss_count += 1
            self.lobby = False
            self.menu = False
            return True
        if "pt:theme-panel" in expression:
            self.appearance_open = True
            return True
        if "pt:theme-crimson" in expression:
            if not self.menu:
                return "closed"
            self.menu = False
            self.in_scene = True
            return "resume"
        if "pt:theme-sky" in expression:
            if not self.lobby:
                return "closed"
            self.lobby = False
            self.in_scene = True
            return "start"
        if "data-style=" in expression:
            return self._click_option(expression)
        if 'dataset.theme === "' in expression:
            expected = expression.split('dataset.theme === "', 1)[1].split('"', 1)[0]
            return self.theme == expected
        if "!document.querySelector('#inkMenu')?.open" in expression:
            return not self.menu
        if "!document.querySelector('#skyLobby')?.open" in expression:
            return not self.lobby
        if "pt:inspect" in expression:
            return json.loads(json.dumps(INSPECT_PAYLOAD))
        if expression == "false":
            return False
        if expression == "true":
            return True
        if expression == "eventually":
            if self.ready_after > 0:
                self.ready_after -= 1
                return False
            return True
        if expression == "throw boom":
            raise _JsException("TypeError: boom\n    at render (app.js:10:5)")
        if expression == "undefined value":
            return _Undefined()
        if expression == "slow":
            if self.slow_hook:
                self.slow_hook()
            return "slow-done"
        return None


class _Undefined:
    pass


class _JsException(Exception):
    pass


def _eval_result(value):
    if isinstance(value, _Undefined):
        return {"type": "undefined"}
    return {"type": "object" if isinstance(value, (dict, list)) or value is None else type(value).__name__, "value": value}


class _Handler(socketserver.BaseRequestHandler):
    def handle(self):
        conn = self.request
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = conn.recv(4096)
            if not chunk:
                return
            data += chunk
        key = ""
        for line in data.decode("latin1").split("\r\n"):
            if line.lower().startswith("sec-websocket-key:"):
                key = line.split(":", 1)[1].strip()
        accept = base64.b64encode(hashlib.sha1((key + WS_GUID).encode()).digest()).decode()
        conn.sendall(
            (
                "HTTP/1.1 101 Switching Protocols\r\n"
                "Upgrade: websocket\r\n"
                "Connection: Upgrade\r\n"
                f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
            ).encode()
        )
        server = self.server.fake
        with server.lock:
            server.conn = conn
        try:
            while True:
                opcode, payload = _read_frame(conn)
                if opcode == 0x8:
                    with server.lock:
                        conn.sendall(_encode_frame(0x8, b""))
                    break
                if opcode != 0x1:
                    continue
                message = json.loads(payload.decode())
                server.handle_command(message)
        except (ConnectionError, OSError, ValueError):
            pass
        finally:
            with server.lock:
                if server.conn is conn:
                    server.conn = None


class FakeCDPServer(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, page):
        super().__init__(("127.0.0.1", 0), _Handler)
        self.fake = self
        self.page = page
        self.lock = threading.RLock()
        self.conn = None
        self.thread = threading.Thread(target=self.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True)
        self.thread.start()

    @property
    def socket_url(self):
        port = self.server_address[1]
        return f"ws://127.0.0.1:{port}/devtools/page/test"

    def stop(self):
        self.shutdown()
        self.server_close()
        with self.lock:
            if self.conn is not None:
                try:
                    self.conn.close()
                except OSError:
                    pass
                self.conn = None

    def send(self, payload):
        frame = _encode_frame(0x1, json.dumps(payload, ensure_ascii=False).encode())
        with self.lock:
            if self.conn is None:
                raise RuntimeError("no CDP client connected")
            self.conn.sendall(frame)

    def event(self, method, params):
        self.send({"method": method, "params": params})

    def respond(self, ident, result=None, error=None):
        payload = {"id": ident}
        if error is not None:
            payload["error"] = error
        else:
            payload["result"] = result if result is not None else {}
        self.send(payload)

    def handle_command(self, message):
        ident = message.get("id")
        method = message.get("method", "")
        params = message.get("params") or {}
        if method == "Runtime.evaluate":
            expression = params.get("expression", "")
            try:
                value = self.page.evaluate(expression)
            except _JsException as exc:
                self.respond(
                    ident,
                    result={"result": {"type": "object"}, "exceptionDetails": {"text": "Uncaught", "exception": {"description": str(exc)}}},
                )
                return
            self.respond(ident, result={"result": _eval_result(value)})
        elif method == "Page.captureScreenshot":
            data = base64.b64encode(self.page.screenshot_bytes).decode()
            self.respond(ident, result={"data": data})
        elif method in ("Runtime.enable", "Page.enable", "Log.enable", "Network.enable"):
            self.respond(ident, result={})
        else:
            self.respond(ident, error={"code": -32601, "message": f"Method not found: {method}"})


class CDPBrowserTest(unittest.TestCase):
    def setUp(self):
        self.page = FakePage()
        self.server = FakeCDPServer(self.page)
        self.browser = cdp.Browser(self.server.socket_url, timeout=5)

    def tearDown(self):
        self.browser.close()
        self.server.stop()

    def flush_events(self):
        self.browser.call("Runtime.evaluate", expression="noop")

    def test_theme_crimson_enters_story_and_is_idempotent(self):
        first = self.browser.theme("crimson")
        self.assertTrue(first["ok"])
        self.assertEqual(first["theme"], "crimson")
        self.assertEqual(first["previous"], "dark")
        self.assertTrue(first["changed"])
        self.assertEqual(first["action"], "resume")
        self.assertTrue(first["in_story"])
        self.assertTrue(first["in_scene"])
        self.assertEqual(self.page.click_count, 1)
        self.assertFalse(self.page.menu)

        again = self.browser.theme("crimson")
        self.assertTrue(again["ok"])
        self.assertEqual(again["theme"], "crimson")
        self.assertFalse(again["changed"])
        self.assertEqual(again["action"], "none")
        self.assertTrue(again["in_story"])
        self.assertEqual(self.page.click_count, 1)
        self.assertEqual(self.page.dismiss_count, 0)

    def test_theme_sky_enters_story_and_leaving_closes_open_dialog(self):
        first = self.browser.theme("sky")
        self.assertEqual(first["theme"], "sky")
        self.assertTrue(first["changed"])
        self.assertEqual(first["action"], "start")
        self.assertTrue(first["in_story"])
        self.assertFalse(self.page.lobby)

        self.page.lobby = True  # user returned to the sky lobby while theme stays sky
        again = self.browser.theme("sky")
        self.assertFalse(again["changed"])
        self.assertEqual(again["action"], "start")
        self.assertTrue(again["in_story"])
        self.assertEqual(self.page.click_count, 1)
        self.assertFalse(self.page.lobby)

        self.page.lobby = True
        left = self.browser.theme("light")
        self.assertEqual(left["theme"], "light")
        self.assertEqual(left["previous"], "sky")
        self.assertTrue(left["changed"])
        self.assertEqual(left["action"], "none")
        self.assertTrue(left["in_story"])
        self.assertFalse(self.page.lobby)
        self.assertEqual(self.page.dismiss_count, 1)
        self.assertEqual(self.page.click_count, 2)

    def test_theme_crimson_dialog_is_dismissed_before_switching(self):
        self.page.theme = "crimson"
        self.page.menu = True
        result = self.browser.theme("cassette")
        self.assertEqual(result["theme"], "cassette")
        self.assertEqual(result["previous"], "crimson")
        self.assertTrue(result["changed"])
        self.assertTrue(result["in_story"])
        self.assertFalse(self.page.menu)
        self.assertEqual(self.page.dismiss_count, 1)

    def test_theme_validates_name_and_option(self):
        with self.assertRaises(ValueError):
            self.browser.theme("neon")
        self.page.options = ["dark", "light"]
        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.theme("sky")
        self.assertIn("theme option unavailable", str(ctx.exception))
        self.assertEqual(self.page.click_count, 0)
        result = self.browser.theme("light")
        self.assertEqual(result["theme"], "light")
        self.assertEqual(result["previous"], "dark")

    def test_inspect_returns_fixed_summary(self):
        result = self.browser.inspect()
        self.assertTrue(result["ok"])
        self.assertEqual(result["layout"], INSPECT_PAYLOAD["layout"])
        self.assertEqual(result["floors"], INSPECT_PAYLOAD["floors"])
        self.assertEqual(result["iframes"], INSPECT_PAYLOAD["iframes"])
        self.assertEqual(result["performance"], INSPECT_PAYLOAD["performance"])
        self.assertIn("pt:inspect", self.page.evaluated[-1])
        text = json.dumps(result, ensure_ascii=False)
        self.assertNotIn("innerText", text)

    def test_errors_redacts_console_exceptions_and_logs(self):
        self.server.event(
            "Runtime.consoleAPICalled",
            {
                "type": "error",
                "args": [
                    {"type": "string", "value": "fetch http://127.0.0.1:8080/api?token=abc failed"},
                    {"type": "object", "value": {"apiKey": "sk-supersecret123456", "path": "C:\\Users\\me\\secret.txt"}},
                ],
            },
        )
        self.server.event(
            "Runtime.consoleAPICalled",
            {"type": "warning", "args": [{"type": "string", "value": "slow layout at /Users/me/app.js"}]},
        )
        self.server.event("Runtime.consoleAPICalled", {"type": "log", "args": [{"type": "string", "value": "ignored"}]})
        self.server.event(
            "Runtime.exceptionThrown",
            {
                "exceptionDetails": {
                    "text": "Uncaught",
                    "exception": {"description": "Error: boom at file:///C:/Users/me/app.js\n    at render (app.js:1)"},
                }
            },
        )
        self.server.event(
            "Log.entryAdded",
            {"entry": {"level": "error", "text": "GET https://example.test/a?key=1 -> 401 token=abcdef", "url": "https://example.test/a"}},
        )
        self.server.event("Log.entryAdded", {"entry": {"level": "info", "text": "ignored info url https://example.test/"}})
        self.flush_events()

        snap = self.browser.errors()
        self.assertFalse(snap["ok"])
        self.assertEqual(snap["total"], 4)
        self.assertEqual(snap["error_total"], 3)
        self.assertEqual(
            snap["counts"],
            {"exception": 1, "console_error": 1, "console_warning": 1, "log_error": 1, "log_warning": 0},
        )
        self.assertEqual(len(snap["entries"]), 4)
        self.assertEqual(snap["truncated"], 0)
        dump = json.dumps(snap, ensure_ascii=False)
        for secret in (
            "supersecret",
            "sk-supersecret",
            "http://",
            "https://",
            "file://",
            "example.test",
            "/Users/me",
            "C:\\\\Users",
            "api?token=abc",
            "at render (app.js:1)",
        ):
            self.assertNotIn(secret, dump)
        self.assertTrue(any("<url>" in entry["message"] for entry in snap["entries"]))
        self.assertTrue(any("<path>" in entry["message"] for entry in snap["entries"]))
        self.assertTrue(any("<redacted>" in entry["message"] for entry in snap["entries"]))
        self.assertTrue(any(entry["message"].startswith("Error: boom") for entry in snap["entries"]))

    def test_errors_caps_retained_entries(self):
        original = cdp.MAX_ENTRIES
        cdp.MAX_ENTRIES = 3
        try:
            for index in range(5):
                self.server.event(
                    "Runtime.consoleAPICalled",
                    {"type": "warning", "args": [{"type": "string", "value": f"warn {index}"}]},
                )
            self.flush_events()
            snap = self.browser.errors()
        finally:
            cdp.MAX_ENTRIES = original
        self.assertTrue(snap["ok"])
        self.assertEqual(snap["error_total"], 0)
        self.assertEqual(snap["total"], 5)
        self.assertEqual(snap["counts"]["console_warning"], 5)
        self.assertEqual(len(snap["entries"]), 3)
        self.assertEqual(snap["truncated"], 2)
        self.assertEqual([entry["message"] for entry in snap["entries"]], ["warn 2", "warn 3", "warn 4"])

    def test_network_classifies_requests_without_urls_or_bodies(self):
        def requested(rid, req_type, method="GET", url="http://127.0.0.1:1/secret?token=abc"):
            self.server.event(
                "Network.requestWillBeSent",
                {"requestId": rid, "type": req_type, "request": {"url": url, "method": method, "postData": "secret-body"}},
            )

        def response(rid, status):
            self.server.event(
                "Network.responseReceived",
                {"requestId": rid, "type": "Fetch", "response": {"url": "http://127.0.0.1:1/x", "status": status}},
            )

        requested("r1", "Fetch", "POST")
        response("r1", 200)
        self.server.event("Network.loadingFinished", {"requestId": "r1"})
        requested("r2", "Document")
        response("r2", 404)
        self.server.event("Network.loadingFinished", {"requestId": "r2"})
        requested("r3", "XHR")
        response("r3", 500)
        self.server.event("Network.loadingFinished", {"requestId": "r3"})
        requested("r4", "Script")
        self.server.event("Network.loadingFailed", {"requestId": "r4", "errorText": "net::ERR_CONNECTION_REFUSED at http://127.0.0.1:1/x"})
        requested("r5", "Fetch")
        self.server.event("Network.loadingFailed", {"requestId": "r5", "errorText": "net::ERR_ABORTED", "canceled": True})
        requested("r6", "WebSocket", url="ws://127.0.0.1:1/ws")
        requested("r7", "Fetch")
        requested("r7", "Fetch")  # redirect reuses the same requestId
        response("r7", 204)
        self.server.event("Network.loadingFinished", {"requestId": "r7"})
        self.flush_events()

        net = self.browser.network()
        self.assertFalse(net["ok"])
        self.assertTrue(net["observed"])
        self.assertEqual(net["total"], 7)
        self.assertEqual(net["pending"], 1)
        self.assertEqual(
            net["states"],
            {"pending": 1, "succeeded": 2, "http_error": 2, "failed": 1, "aborted": 1, "dropped": 0},
        )
        self.assertEqual(net["status_groups"], {"2xx": 2, "3xx": 0, "4xx": 1, "5xx": 1, "other": 0})
        self.assertEqual(net["errors"], {"ERR_CONNECTION_REFUSED": 1})
        self.assertEqual(net["pending_types"], {"WebSocket": 1})
        self.assertEqual(net["by_type"]["Fetch"]["total"], 3)
        self.assertEqual(net["by_type"]["Fetch"]["failed"], 0)
        self.assertEqual(net["by_type"]["Document"]["http_error"], 1)
        self.assertEqual(net["by_type"]["XHR"]["http_error"], 1)
        self.assertEqual(net["by_type"]["Script"]["failed"], 1)
        dump = json.dumps(net, ensure_ascii=False)
        for forbidden in ("secret", "http://", "ws://", "127.0.0.1", "postData", "token", "requestId", "url"):
            self.assertNotIn(forbidden, dump)

    def test_network_pending_overflow_and_clean_state(self):
        clean = self.browser.network()
        self.assertTrue(clean["ok"])
        self.assertFalse(clean["observed"])
        self.assertEqual(clean["total"], 0)

        original = cdp.MAX_PENDING_REQUESTS
        cdp.MAX_PENDING_REQUESTS = 2
        try:
            for rid in ("p1", "p2", "p3"):
                self.server.event(
                    "Network.requestWillBeSent",
                    {"requestId": rid, "type": "Fetch", "request": {"method": "GET", "url": "http://127.0.0.1/x"}},
                )
            self.flush_events()
            net = self.browser.network()
        finally:
            cdp.MAX_PENDING_REQUESTS = original
        self.assertFalse(net["ok"])
        self.assertEqual(net["total"], 3)
        self.assertEqual(net["pending"], 2)
        self.assertEqual(net["states"]["dropped"], 1)
        self.assertEqual(net["by_type"]["Fetch"]["dropped"], 1)
        self.assertEqual(net["pending_types"], {"Fetch": 2})

    def test_screenshot_returns_png_bytes_and_rejects_invalid(self):
        self.assertEqual(self.browser.screenshot(), FAKE_PNG)
        self.assertTrue(self.browser.screenshot().startswith(b"\x89PNG\r\n\x1a\n"))
        self.page.screenshot_bytes = b"not a png"
        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.screenshot()
        self.assertIn("not a PNG", str(ctx.exception))
        self.page.screenshot_bytes = b""
        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.screenshot()
        self.assertIn("no data", str(ctx.exception))

    def test_call_handles_interleaved_event_and_protocol_errors(self):
        self.page.slow_hook = lambda: self.server.event(
            "Runtime.consoleAPICalled", {"type": "error", "args": [{"type": "string", "value": "during call"}]}
        )
        self.assertEqual(self.browser.js("slow"), "slow-done")
        snap = self.browser.errors()
        self.assertEqual(snap["total"], 1)
        self.assertEqual(snap["entries"][0]["message"], "during call")

        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.call("Nope.nope")
        self.assertIn("Nope.nope failed (-32601)", str(ctx.exception))
        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.js("throw boom")
        self.assertIn("JS exception: TypeError: boom", str(ctx.exception))
        self.assertNotIn("app.js:10", str(ctx.exception))
        self.assertIsNone(self.browser.js("undefined value"))
        with self.assertRaises(ValueError):
            self.browser.call("")
        with self.assertRaises(ValueError):
            cdp.Browser("http://127.0.0.1:1/devtools/page/x")

    def test_until_polls_then_succeeds_and_times_out_cleanly(self):
        self.page.ready_after = 2
        self.assertEqual(self.browser.until("eventually", "eventually ready", timeout=2), True)
        started = time.monotonic()
        with self.assertRaises(cdp.CDPTimeout) as ctx:
            self.browser.until("false", "never true", timeout=0.25)
        elapsed = time.monotonic() - started
        self.assertIn("never true", str(ctx.exception))
        self.assertNotIn("false", str(ctx.exception))
        self.assertGreaterEqual(elapsed, 0.2)
        self.assertLess(elapsed, 2.0)
        self.assertTrue(self.browser.until("true", "true ready", timeout=1))

    def test_close_is_idempotent_and_snapshot_survives(self):
        self.server.event(
            "Runtime.consoleAPICalled", {"type": "error", "args": [{"type": "string", "value": "kept after close"}]}
        )
        self.flush_events()
        self.browser.close()
        self.browser.close()
        with self.assertRaises(cdp.CDPError) as ctx:
            self.browser.call("Runtime.evaluate", expression="true")
        self.assertIn("closed", str(ctx.exception))
        self.assertEqual(self.browser.errors()["total"], 1)
        self.assertIsNotNone(self.browser.network())


if __name__ == "__main__":
    unittest.main(verbosity=2)
