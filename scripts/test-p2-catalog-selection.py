#!/usr/bin/env python3
"""P2 Dual-Loopback E2E Acceptance Suite (Catalog & Model Selection).

Verifies P2 end-to-end against a real pi-tavern binary with:
  - 0 external model requests, $0 cost
  - Two isolated 127.0.0.1 loopback receivers (Route A & Route B) sharing the
    same model name (`p2-shared-model`) with distinct synthetic keys
  - Synthetic V2 character card & isolated --data-dir
  - Positive flow: catalog 4-state (0 outbound) -> Route A recall_history tool
    continuation & archive commit -> switch to Route B (same model name) ->
    server restart persistence -> Route B turn
  - Negative / edge flow:
      1. Stale selection (409 revision_conflict + 409 stale_selection)
      2. Delayed return CAS (older configVersion cannot overwrite newer select)
      3. Unknown model (400 model_not_found + SSE code=model_not_found, 0 packets)
      4. Dual-session interleaving (per-turn route freezing mid-tool-call)
      5. Mid-turn credential revocation (0 continuation, 0 fallback, 0 commit)
"""
from __future__ import annotations

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import Any
import urllib.error
import urllib.request

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT / "scripts" / "fixtures"))

from p0_loopback_upstream import (  # noqa: E402
    HOST,
    P0LoopbackUpstream,
    ProviderRouteSpec,
    TurnScenario,
)

KEY_A = "sk-p2-synthetic-route-a-only"
KEY_B = "sk-p2-synthetic-route-b-only"
SHARED_MODEL = "p2-shared-model"
RECALL_MARKER = "P2_RECALL_MARKER_2026"


def find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind((HOST, 0))
        return int(s.getsockname()[1])


def http_json(
    base_url: str,
    method: str,
    path: str,
    body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = 20.0,
) -> tuple[int, dict[str, Any]]:
    data = json.dumps(body).encode("utf-8") if body is not None else None
    req_headers = {"Origin": base_url}
    if data is not None:
        req_headers["Content-Type"] = "application/json"
    if headers:
        req_headers.update(headers)
    req = urllib.request.Request(
        base_url + path, data=data, headers=req_headers, method=method
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return resp.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw)
        except Exception:
            parsed = {"raw": raw}
        return e.code, parsed


def http_sse(
    base_url: str,
    path: str,
    body: dict[str, Any],
    timeout: float = 30.0,
) -> tuple[int, list[dict[str, Any]], dict[str, Any] | None]:
    data = json.dumps(body).encode("utf-8")
    req = urllib.request.Request(
        base_url + path,
        data=data,
        headers={
            "Content-Type": "application/json",
            "Origin": base_url,
            "Accept": "text/event-stream",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            events: list[dict[str, Any]] = []
            for raw_line in resp:
                line = raw_line.decode("utf-8", errors="replace").strip()
                if not line.startswith("data:"):
                    continue
                payload = line[5:].strip()
                if not payload or payload == "[DONE]":
                    continue
                try:
                    events.append(json.loads(payload))
                except Exception:
                    events.append({"raw": payload})
            return resp.status, events, None
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw)
        except Exception:
            parsed = {"raw": raw}
        return e.code, [], parsed


class ServerProcess:
    def __init__(
        self,
        binary: Path,
        data_dir: Path,
        port: int,
        pi_runtime: Path | None = None,
        pi_bin: Path | None = None,
    ) -> None:
        self.binary = binary
        self.data_dir = data_dir
        self.port = port
        self.pi_runtime = pi_runtime
        self.pi_bin = pi_bin
        self.base_url = f"http://{HOST}:{port}"
        self.proc: subprocess.Popen[str] | None = None
        self.log_path = data_dir / f"server_{port}.log"

    def start(self) -> None:
        log_f = open(self.log_path, "ab")
        self._log_f = log_f
        cmd = [
            str(self.binary),
            "--web",
            f"{HOST}:{self.port}",
            "--data-dir",
            str(self.data_dir),
            "--allow-loopback-upstream",
        ]
        env = dict(os.environ)
        env["PI_CODING_AGENT_DIR"] = str(self.data_dir / "pi")
        if self.pi_runtime is not None:
            env["PI_TAVERN_PI_RUNTIME"] = str(self.pi_runtime.resolve())
            if self.pi_bin is None:
                env.pop("PI_TAVERN_PI_BIN", None)
        elif self.pi_bin is not None:
            env["PI_TAVERN_PI_BIN"] = str(self.pi_bin.resolve())
            env.pop("PI_TAVERN_PI_RUNTIME", None)
        self.proc = subprocess.Popen(
            cmd,
            stdout=log_f,
            stderr=subprocess.STDOUT,
            cwd=str(REPO_ROOT),
            env=env,
        )
        deadline = time.time() + 20.0
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(
                    f"pi-tavern exited early (code={self.proc.returncode}); see {self.log_path}"
                )
            try:
                status, _ = http_json(self.base_url, "GET", "/api/routes", timeout=2.0)
                if status == 200:
                    return
            except Exception:
                pass
            time.sleep(0.15)
        raise RuntimeError(f"pi-tavern did not become ready on {self.base_url}")

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=8.0)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=3.0)
        self.proc = None
        if hasattr(self, "_log_f") and self._log_f:
            self._log_f.close()


def assistant_turn_count(base_url: str, session_id: str) -> int:
    status, data = http_json(base_url, "GET", f"/api/sessions/detail?id={session_id}")
    assert status == 200, f"GET session detail failed: {status} {data}"
    turns = data.get("turns") or []
    return sum(1 for t in turns if t.get("role") == "assistant")


def total_turn_count(base_url: str, session_id: str) -> int:
    status, data = http_json(base_url, "GET", f"/api/sessions/detail?id={session_id}")
    assert status == 200, f"GET session detail failed: {status} {data}"
    return len(data.get("turns") or [])


def all_records_auth_ok(upstream: P0LoopbackUpstream, start_idx: int, expected_key: str) -> bool:
    recs = upstream.records()[start_idx:]
    if not recs:
        return True
    # P0LoopbackUpstream verifies expected_api_key inside TurnScenario (returns 401 on mismatch)
    # and validator_a/validator_b assert exact Authorization header match.
    return all(bool(r.get("authPresent")) and r.get("status", 200) == 200 for r in recs)


PNG_1X1_B64 = (
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
)


class ReviewLoopbackServer:
    """Minimal 127.0.0.1 OpenAI-compatible loopback recorder for P2 review E2E cases."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.requests: list[dict[str, Any]] = []
        self.mode: str = "ok"  # ok | tool_once | fallback_responses | fail_both
        self._tool_emitted = False
        parent = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(length).decode("utf-8", errors="replace")
                try:
                    parsed = json.loads(raw) if raw else {}
                except Exception:
                    parsed = {}
                auth = self.headers.get("Authorization") or ""
                with parent._lock:
                    parent.requests.append(
                        {
                            "path": self.path,
                            "auth": auth,
                            "raw": raw,
                            "json": parsed,
                        }
                    )
                    mode = parent.mode
                    emit_tool = False
                    if mode == "tool_once" and not parent._tool_emitted:
                        parent._tool_emitted = True
                        emit_tool = True

                if mode == "fail_both":
                    self.send_response(400)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(b'{"error":{"message":"both endpoints failed"}}')
                    return

                if mode == "fallback_responses" and self.path.endswith("/chat/completions"):
                    self.send_response(400)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(
                        b'{"error":{"message":"This model requires /v1/responses endpoint"}}'
                    )
                    return

                if self.path.endswith("/responses"):
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.end_headers()
                    body = (
                        'event: response.output_text.delta\n'
                        'data: {"type":"response.output_text.delta","delta":"REVIEW_RESPONSES_OK"}\n\n'
                        'event: response.completed\n'
                        'data: {"type":"response.completed","response":{"status":"completed"}}\n\n'
                    )
                    self.wfile.write(body.encode("utf-8"))
                    return

                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                if emit_tool:
                    chunk = (
                        'data: {"id":"cmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_rev_1","type":"function","function":{"name":"recall_history","arguments":"{\\"start_floor\\":1,\\"end_floor\\":2}"}}]},"finish_reason":"tool_calls"}]}\n\n'
                        'data: [DONE]\n\n'
                    )
                elif mode == "rollup_chapter":
                    chapter_xml = (
                        "<chapter_card>"
                        "<title>旧港回溯</title>"
                        "<summary>合成测试旧港归档摘要，记录了六楼关键线索与约定。</summary>"
                        "<state>旧港灯塔旁</state>"
                        "<hooks>暂无</hooks>"
                        "<memories><item category=\\\"fact\\\">旧港归档记忆锚点</item></memories>"
                        "</chapter_card>"
                    )
                    chunk = (
                        f'data: {{"id":"cmpl-rollup","object":"chat.completion.chunk","choices":[{{"index":0,"delta":{{"role":"assistant","content":"{chapter_xml}"}},"finish_reason":null}}]}}\n\n'
                        'data: {"id":"cmpl-rollup","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'
                        'data: [DONE]\n\n'
                    )
                else:
                    chunk = (
                        'data: {"id":"cmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"REVIEW_CHAT_OK"},"finish_reason":null}]}\n\n'
                        'data: {"id":"cmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'
                        'data: [DONE]\n\n'
                    )
                self.wfile.write(chunk.encode("utf-8"))

        self._httpd = ThreadingHTTPServer((HOST, 0), Handler)
        self.base_url = f"http://{HOST}:{self._httpd.server_address[1]}"
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()

    def set_mode(self, mode: str) -> None:
        with self._lock:
            self.mode = mode
            self._tool_emitted = False

    def snapshot_len(self) -> int:
        with self._lock:
            return len(self.requests)

    def since(self, idx: int) -> list[dict[str, Any]]:
        with self._lock:
            return list(self.requests[idx:])

    def close(self) -> None:
        self._httpd.shutdown()
        self._httpd.server_close()


def run_suite(
    binary: Path,
    runtime_mode: str = "direct",
    pi_runtime: Path | None = None,
    pi_bin: Path | None = None,
) -> int:
    tmp_root = Path(tempfile.mkdtemp(prefix="pi-tavern-p2-e2e-"))
    results: list[dict[str, Any]] = []
    skipped: list[dict[str, str]] = []

    def sanitize_diag(text: str) -> str:
        s = str(text or "")
        for secret in (KEY_A, KEY_B, str(tmp_root)):
            if secret:
                s = s.replace(secret, "[redacted]")
        return s[:220]

    def record_skip(case_id: str, reason: str) -> None:
        skipped.append({"case": case_id, "reason": reason})
        results.append(
            {
                "case": case_id,
                "status": "SKIP",
                "a_packets": "-",
                "b_packets": "-",
                "auth_ok": "-",
                "error_code": "-",
                "commit_delta": "-",
                "note": reason,
            }
        )

    def record_case(
        case_id: str,
        passed: bool,
        exp_a: int,
        got_a: int,
        exp_b: int,
        got_b: int,
        auth_ok: bool,
        err_code: str,
        commit_delta: int,
        note: str = "",
    ) -> None:
        results.append(
            {
                "case": case_id,
                "status": "PASS" if passed else "FAIL",
                "a_packets": f"{got_a}/{exp_a}",
                "b_packets": f"{got_b}/{exp_b}",
                "auth_ok": auth_ok,
                "error_code": err_code or "-",
                "commit_delta": commit_delta,
                "note": note,
            }
        )
        if not passed:
            raise AssertionError(f"Case {case_id} failed: {results[-1]}")

    # Synchronization primitives for P2-08 (dual-session interleaving) & P2-09 (mid-turn revoke)
    interleave_armed = threading.Event()
    interleave_step1_seen = threading.Event()
    interleave_step2_waiting = threading.Event()
    interleave_release_step2 = threading.Event()
    interleave_a_count = [0]
    interleave_sync_lock = threading.Lock()
    interleave_sync_events: list[str] = []

    def mark_interleave(event_name: str) -> None:
        with interleave_sync_lock:
            interleave_sync_events.append(event_name)

    revoke_armed = threading.Event()
    revoke_step1_seen = threading.Event()
    revoke_done = threading.Event()

    def validator_a(
        spec: ProviderRouteSpec,
        parsed: dict[str, Any],
        raw_body: dict[str, Any],
        headers: dict[str, str],
    ) -> tuple[int, dict[str, Any]] | None:
        auth = headers.get("Authorization") or headers.get("authorization") or ""
        if auth != f"Bearer {KEY_A}":
            return 401, {"error": {"message": "route_a auth mismatch"}}
        if interleave_armed.is_set():
            interleave_a_count[0] += 1
            if interleave_a_count[0] == 1:
                mark_interleave("s1_step1_hit")
                interleave_step1_seen.set()
            elif interleave_a_count[0] == 2:
                mark_interleave("s1_step2_waiting")
                interleave_step2_waiting.set()
                released = interleave_release_step2.wait(timeout=15.0)
                mark_interleave("s1_step2_released" if released else "s1_step2_timeout")
        return None

    def validator_b(
        spec: ProviderRouteSpec,
        parsed: dict[str, Any],
        raw_body: dict[str, Any],
        headers: dict[str, str],
    ) -> tuple[int, dict[str, Any]] | None:
        auth = headers.get("Authorization") or headers.get("authorization") or ""
        if auth != f"Bearer {KEY_B}":
            return 401, {"error": {"message": "route_b auth mismatch"}}
        if revoke_armed.is_set() and not revoke_step1_seen.is_set():
            # Step 1 arrived at B; signal main thread to revoke B before returning step 1 SSE!
            # Wait briefly after signaling so revocation completes before Pi-Tavern sends step 2.
            revoke_step1_seen.set()
            revoke_done.wait(timeout=10.0)
        return None

    spec_a = ProviderRouteSpec(
        provider="route-a",
        api="openai-completions",
        base_path="/route-a/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=(SHARED_MODEL,),
    )
    spec_b = ProviderRouteSpec(
        provider="route-b",
        api="openai-completions",
        base_path="/route-b/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=(SHARED_MODEL,),
    )

    upstream_a = P0LoopbackUpstream(specs=(spec_a,), request_validator=validator_a)
    upstream_b = P0LoopbackUpstream(specs=(spec_b,), request_validator=validator_b)
    upstream_a.set_scenario(
        "route-a",
        TurnScenario(
            mode="recall_and_reply",
            tool_name="recall_history",
            tool_args={"start_floor": 1, "end_floor": 2, "query": RECALL_MARKER},
            expected_marker=RECALL_MARKER,
            reply_template="P2_ROUTE_A_OK:{marker}",
            expected_api_key=KEY_A,
        ),
    )
    upstream_b.set_scenario(
        "route-b",
        TurnScenario(
            mode="recall_and_reply",
            tool_name="recall_history",
            tool_args={"start_floor": 1, "end_floor": 2, "query": RECALL_MARKER},
            expected_marker=RECALL_MARKER,
            reply_template="P2_ROUTE_B_OK:{marker}",
            expected_api_key=KEY_B,
        ),
    )

    data_dir = tmp_root / "data"
    cards_dir = data_dir / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card_path = cards_dir / "p2_synthetic_card.json"
    card_path.write_text(
        json.dumps(
            {
                "spec": "chara_card_v2",
                "spec_version": "2.0",
                "data": {
                    "name": "P2 Synthetic Guide",
                    "description": "Synthetic V2 card for P2 loopback verification.",
                    "first_mes": f"Welcome to the tavern. Secret archive cue: {RECALL_MARKER}.",
                },
            }
        ),
        encoding="utf-8",
    )

    port = find_free_port()
    srv = ServerProcess(binary, data_dir, port, pi_runtime=pi_runtime, pi_bin=pi_bin)
    review_upstream = ReviewLoopbackServer()
    review_upstream_b = ReviewLoopbackServer()

    try:
        srv.start()

        # Configure requested runtimeMode ("direct" or "pi_rpc").
        st, cur_cfg = http_json(srv.base_url, "GET", "/api/settings")
        assert st == 200
        settings_payload = dict(cur_cfg.get("settings") or {})
        settings_payload["runtimeMode"] = runtime_mode
        st, _ = http_json(srv.base_url, "POST", "/api/settings", settings_payload)
        assert st == 200

        # Refresh cards & create synthetic session 1.
        st, cards_resp = http_json(srv.base_url, "GET", "/api/cards")
        assert st == 200
        cards = cards_resp.get("cards") or []
        assert cards, "expected synthetic V2 card"
        card_id = cards[0]["id"]

        st, sess1_resp = http_json(
            srv.base_url,
            "POST",
            "/api/sessions",
            {"cardId": card_id, "title": "P2 Session 1"},
        )
        assert st == 200, f"create session 1 failed: {st} {sess1_resp}"
        sess1_id = sess1_resp["session"]["id"]

        # Create Route A & Route B (both with same model name SHARED_MODEL).
        st, routes_state = http_json(srv.base_url, "GET", "/api/routes")
        assert st == 200
        cfg_ver = int(routes_state["configVersion"])

        st, res_a = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Loopback Route A",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{upstream_a.base_url}/route-a/v1",
                "authMode": "required",
                "defaultModel": SHARED_MODEL,
                "models": [{"id": SHARED_MODEL, "name": "Shared Model"}],
                "apiKey": KEY_A,
            },
        )
        assert st == 200, f"create route A failed: {st} {res_a}"
        route_a = res_a["route"]
        cfg_ver = int(res_a["configVersion"])

        st, res_b = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Loopback Route B",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{upstream_b.base_url}/route-b/v1",
                "authMode": "required",
                "defaultModel": SHARED_MODEL,
                "models": [{"id": SHARED_MODEL, "name": "Shared Model"}],
                "apiKey": KEY_B,
            },
        )
        assert st == 200, f"create route B failed: {st} {res_b}"
        route_b = res_b["route"]
        cfg_ver = int(res_b["configVersion"])

        # ---- CASE P2-01: Catalog 4-state & 0 outbound on GET /api/pi/models ----
        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        st, cat = http_json(srv.base_url, "GET", "/api/pi/models")
        assert st == 200, f"GET /api/pi/models failed: {st} {cat}"
        pi_models = cat.get("piModels") or []
        entry_a = next(
            (m for m in pi_models if m.get("routeId") == route_a["routeId"] and m.get("modelId") == SHARED_MODEL),
            None,
        )
        entry_b = next(
            (m for m in pi_models if m.get("routeId") == route_b["routeId"] and m.get("modelId") == SHARED_MODEL),
            None,
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        ok_p2_01 = (
            da == 0
            and db == 0
            and entry_a is not None
            and entry_b is not None
            and entry_a["id"] != entry_b["id"]
            and entry_a.get("catalogVisible") is True
            and entry_a.get("credentialReady") is True
            and entry_a.get("selectable") is True
            and entry_b.get("catalogVisible") is True
            and entry_b.get("credentialReady") is True
            and entry_b.get("selectable") is True
            and int(cat.get("configVersion", 0)) == cfg_ver
        )
        record_case("P2-01_catalog_4state_zero_outbound", ok_p2_01, 0, da, 0, db, True, "", 0, "distinct same-model entries")

        # ---- CASE P2-02: Select Route A -> recall_history tool continuation & archive readback ----
        st, sel_a = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver,
                "routeId": route_a["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        assert st == 200, f"select A failed: {st} {sel_a}"
        cfg_ver = int(sel_a["configVersion"])

        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess1_id)
        st, evs, err_obj = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Recall the opening archive marker on Route A.",
                "routeId": route_a["routeId"],
                "configVersion": cfg_ver,
            },
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess1_id) - c0
        done_ev = next((e for e in evs if e.get("type") == "done"), None)
        turn_route = (done_ev or {}).get("turnRoute") or {}
        deltas = "".join(e.get("delta", "") for e in evs if e.get("type") == "delta")
        auth_ok = all_records_auth_ok(upstream_a, a0, KEY_A)
        ok_p2_02 = (
            st == 200
            and da == 2
            and db == 0
            and dc == 1
            and auth_ok
            and turn_route.get("routeId") == route_a["routeId"]
            and f"P2_ROUTE_A_OK:{RECALL_MARKER}" in deltas
        )
        record_case("P2-02_route_a_recall_tool_commit", ok_p2_02, 2, da, 0, db, auth_ok, "", dc, "2-step recall_history")

        # ---- CASE P2-03: Switch to Route B (same model name) -> 2 packets on B, 0 on A ----
        st, sel_b = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver,
                "routeId": route_b["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        assert st == 200, f"select B failed: {st} {sel_b}"
        cfg_ver = int(sel_b["configVersion"])

        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess1_id)
        st, evs, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Recall the opening archive marker on Route B.",
                "routeId": route_b["routeId"],
                "configVersion": cfg_ver,
            },
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess1_id) - c0
        done_ev = next((e for e in evs if e.get("type") == "done"), None)
        turn_route = (done_ev or {}).get("turnRoute") or {}
        deltas = "".join(e.get("delta", "") for e in evs if e.get("type") == "delta")
        auth_ok = all_records_auth_ok(upstream_b, b0, KEY_B)
        ok_p2_03 = (
            st == 200
            and da == 0
            and db == 2
            and dc == 1
            and auth_ok
            and turn_route.get("routeId") == route_b["routeId"]
            and f"P2_ROUTE_B_OK:{RECALL_MARKER}" in deltas
        )
        record_case("P2-03_switch_route_b_same_model", ok_p2_03, 0, da, 2, db, auth_ok, "", dc, "same model name routed to B")

        # ---- CASE P2-04: Restart server -> Route B selection persisted & active ----
        srv.stop()
        srv.start()
        st, after_restart = http_json(srv.base_url, "GET", "/api/routes")
        assert st == 200
        persisted_sel = after_restart.get("activeSelection") or {}
        cfg_ver = int(after_restart["configVersion"])

        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess1_id)
        st, evs, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Verify Route B persists after server restart.",
                "routeId": route_b["routeId"],
                "configVersion": cfg_ver,
            },
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess1_id) - c0
        auth_ok = all_records_auth_ok(upstream_b, b0, KEY_B)
        ok_p2_04 = (
            st == 200
            and persisted_sel.get("routeId") == route_b["routeId"]
            and persisted_sel.get("modelId") == SHARED_MODEL
            and da == 0
            and db == 2
            and dc == 1
            and auth_ok
        )
        record_case("P2-04_restart_persistence_route_b", ok_p2_04, 0, da, 2, db, auth_ok, "", dc, "persisted across restart")

        # ---- CASE P2-05: Stale selection (409 revision_conflict + 409 stale_selection) ----
        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        t0 = total_turn_count(srv.base_url, sess1_id)
        st_sel_stale, body_sel_stale = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver - 1,
                "routeId": route_a["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        st_stream_ver, _, body_stream_ver = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Should be rejected as stale version.",
                "configVersion": cfg_ver - 1,
            },
        )
        st_stream_rt, _, body_stream_rt = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Should be rejected as stale route.",
                "routeId": route_a["routeId"],
            },
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dt = total_turn_count(srv.base_url, sess1_id) - t0
        ok_p2_05 = (
            st_sel_stale == 409
            and body_sel_stale.get("error") == "revision_conflict"
            and st_stream_ver == 409
            and (body_stream_ver or {}).get("code") == "stale_selection"
            and st_stream_rt == 409
            and (body_stream_rt or {}).get("code") == "stale_selection"
            and da == 0
            and db == 0
            and dt == 0
        )
        record_case("P2-05_stale_selection_409", ok_p2_05, 0, da, 0, db, True, "stale_selection", 0, "0 user/assistant commits")

        # ---- CASE P2-06: Delayed return CAS cannot overwrite newer selection ----
        old_ver = cfg_ver
        st, sel_newer = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": old_ver,
                "routeId": route_a["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        assert st == 200
        cfg_ver = int(sel_newer["configVersion"])

        st_delayed, body_delayed = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": old_ver,
                "routeId": route_b["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess1_id)
        st, evs, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Confirm newer Route A selection wins over delayed B.",
                "routeId": route_a["routeId"],
                "configVersion": cfg_ver,
            },
        )
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess1_id) - c0
        auth_ok = all_records_auth_ok(upstream_a, a0, KEY_A)
        ok_p2_06 = (
            st_delayed == 409
            and body_delayed.get("error") == "revision_conflict"
            and st == 200
            and da == 2
            and db == 0
            and dc == 1
            and auth_ok
        )
        record_case("P2-06_delayed_return_cas", ok_p2_06, 2, da, 0, db, auth_ok, "revision_conflict", dc, "newer A wins")

        # ---- CASE P2-07: Unknown model rejected (400 + SSE model_not_found, 0 packets) ----
        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess1_id)
        st_unk_sel, body_unk_sel = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver,
                "routeId": route_a["routeId"],
                "modelId": "nonexistent-model-xyz",
            },
        )
        st_unk_sse, evs_unk, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess1_id,
                "content": "Try unknown model override.",
                "model": f"pt-{route_a['routeId']}/nonexistent-model-xyz",
            },
        )
        err_ev = next((e for e in evs_unk if e.get("type") == "error"), None)
        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess1_id) - c0
        ok_p2_07 = (
            st_unk_sel == 400
            and body_unk_sel.get("error") == "model_not_found"
            and st_unk_sse == 200
            and (err_ev or {}).get("code") == "model_not_found"
            and da == 0
            and db == 0
            and dc == 0
        )
        record_case("P2-07_unknown_model_rejected", ok_p2_07, 0, da, 0, db, True, "model_not_found", dc, "0 outbound packets")

        # ---- CASE P2-08: Dual-session interleaving (per-turn route freezing) ----
        st, sess2_resp = http_json(
            srv.base_url,
            "POST",
            "/api/sessions",
            {"cardId": card_id, "title": "P2 Session 2"},
        )
        assert st == 200
        sess2_id = sess2_resp["session"]["id"]

        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c1_0 = assistant_turn_count(srv.base_url, sess1_id)
        c2_0 = assistant_turn_count(srv.base_url, sess2_id)

        interleave_a_count[0] = 0
        interleave_step1_seen.clear()
        interleave_step2_waiting.clear()
        interleave_release_step2.clear()
        with interleave_sync_lock:
            interleave_sync_events.clear()
        interleave_armed.set()

        sess1_out: dict[str, Any] = {}

        def run_sess1() -> None:
            st1, evs1, err1 = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {
                    "sessionId": sess1_id,
                    "content": "Interleaved Session 1 turn frozen on Route A.",
                },
            )
            sess1_out["status"] = st1
            sess1_out["events"] = evs1
            sess1_out["err"] = err1

        t1 = threading.Thread(target=run_sess1, daemon=True)
        t1.start()
        assert interleave_step1_seen.wait(timeout=15.0), "Session 1 step 1 did not hit Route A"

        # Switch global active selection to Route B while Session 1 is mid-turn!
        st, sel_b2 = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver,
                "routeId": route_b["routeId"],
                "modelId": SHARED_MODEL,
            },
        )
        assert st == 200
        cfg_ver = int(sel_b2["configVersion"])
        mark_interleave("select_b_ok")

        # Complete Session 2 on Route B while Session 1 is still paused!
        st2, evs2, err2 = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess2_id,
                "content": "Interleaved Session 2 turn on Route B.",
                "routeId": route_b["routeId"],
                "configVersion": cfg_ver,
            },
        )
        mark_interleave(f"s2_http_{st2}")
        # Release Session 1 step 2 -> must continue on Route A with Key A!
        interleave_release_step2.set()
        t1.join(timeout=20.0)
        interleave_armed.clear()

        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc1 = assistant_turn_count(srv.base_url, sess1_id) - c1_0
        dc2 = assistant_turn_count(srv.base_url, sess2_id) - c2_0
        auth_ok = all_records_auth_ok(upstream_a, a0, KEY_A) and all_records_auth_ok(upstream_b, b0, KEY_B)
        s1_events = sess1_out.get("events", [])
        s1_deltas = "".join(e.get("delta", "") for e in s1_events if e.get("type") == "delta")
        s2_deltas = "".join(e.get("delta", "") for e in evs2 if e.get("type") == "delta")
        s1_err_ev = next((e for e in s1_events if e.get("type") == "error"), None)
        s2_err_ev = next((e for e in evs2 if e.get("type") == "error"), None)
        s1_err_str = sanitize_diag(
            (s1_err_ev or {}).get("code") or (s1_err_ev or {}).get("error") or (sess1_out.get("err") or "")
        )
        s2_err_str = sanitize_diag(
            (s2_err_ev or {}).get("code") or (s2_err_ev or {}).get("error") or (err2 or "")
        )
        with interleave_sync_lock:
            sync_trace = "->".join(interleave_sync_events)
        p2_08_note = (
            f"S1 frozen A, S2 ran B; sync=[{sync_trace}]"
            + (f" s1_err={s1_err_str}" if s1_err_str else "")
            + (f" s2_err={s2_err_str}" if s2_err_str else "")
        )
        p2_08_err_code = s1_err_str or s2_err_str
        ok_p2_08 = (
            sess1_out.get("status") == 200
            and st2 == 200
            and da == 2
            and db == 2
            and dc1 == 1
            and dc2 == 1
            and auth_ok
            and f"P2_ROUTE_A_OK:{RECALL_MARKER}" in s1_deltas
            and f"P2_ROUTE_B_OK:{RECALL_MARKER}" in s2_deltas
        )
        record_case("P2-08_dual_session_interleaving", ok_p2_08, 2, da, 2, db, auth_ok, p2_08_err_code, dc1 + dc2, p2_08_note)

        # ---- CASE P2-09: Mid-turn credential revocation on Route B ----
        # Refresh route_b version before revoking.
        st, rstate_pre = http_json(srv.base_url, "GET", "/api/routes")
        assert st == 200
        rb_cur = next(r for r in rstate_pre["routes"] if r["routeId"] == route_b["routeId"])
        rb_ver = int(rb_cur["version"])

        a0, b0 = upstream_a.record_count(), upstream_b.record_count()
        c0 = assistant_turn_count(srv.base_url, sess2_id)

        revoke_step1_seen.clear()
        revoke_done.clear()
        revoke_armed.set()
        upstream_b.clear_pending("route-b")

        revoke_sse_out: dict[str, Any] = {}

        def run_revoke_turn() -> None:
            st_r, evs_r, err_r = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {
                    "sessionId": sess2_id,
                    "content": "Turn that will be revoked mid-tool-continuation.",
                },
            )
            revoke_sse_out["status"] = st_r
            revoke_sse_out["events"] = evs_r
            revoke_sse_out["err"] = err_r

        t_rev = threading.Thread(target=run_revoke_turn, daemon=True)
        t_rev.start()
        assert revoke_step1_seen.wait(timeout=15.0), "Route B step 1 did not arrive"

        st_rev, body_rev = http_json(
            srv.base_url,
            "POST",
            "/api/routes/credentials",
            {
                "routeId": route_b["routeId"],
                "version": rb_ver,
                "action": "revoke",
            },
        )
        assert st_rev == 200, f"revoke route B failed: {st_rev} {body_rev}"
        revoke_done.set()
        t_rev.join(timeout=20.0)
        revoke_armed.clear()

        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc = assistant_turn_count(srv.base_url, sess2_id) - c0
        rev_err_ev = next((e for e in revoke_sse_out.get("events", []) if e.get("type") == "error"), None)

        # Verify GET /api/pi/models reflects revoked state cleanly.
        st_cat_after, cat_after = http_json(srv.base_url, "GET", "/api/pi/models")
        assert st_cat_after == 200
        entry_b_after = next(
            (m for m in cat_after.get("piModels", []) if m.get("routeId") == route_b["routeId"] and m.get("modelId") == SHARED_MODEL),
            None,
        )
        ok_p2_09 = (
            da == 0
            and db == 1
            and dc == 0
            and (rev_err_ev or {}).get("code") == "credential_revoked"
            and entry_b_after is not None
            and entry_b_after.get("credentialStatus") == "revoked"
            and entry_b_after.get("credentialReady") is False
            and entry_b_after.get("selectable") is False
            and entry_b_after.get("unselectableReason") == "credential_revoked"
        )
        record_case("P2-09_mid_turn_credential_revoke", ok_p2_09, 0, da, 1, db, True, "credential_revoked", dc, "0 continuation, 0 fallback")

        # =====================================================================
        # P2 Independent Review Regression Cases (P2-10 .. P2-14)
        # =====================================================================
        st, sess_rev_resp = http_json(
            srv.base_url,
            "POST",
            "/api/sessions",
            {"cardId": card_id, "title": "P2 Review Session"},
        )
        assert st == 200
        sess_rev_id = sess_rev_resp["session"]["id"]

        # Refresh cfg_ver before review cases.
        st, rstate_cur = http_json(srv.base_url, "GET", "/api/routes")
        assert st == 200
        cfg_ver = int(rstate_cur["configVersion"])

        # ---- CASE P2-10: Native deepseek catalog inheritance, dual-account isolation, switch & restart ----
        has_pi_runtime = (
            pi_runtime is not None
            or bool(os.environ.get("PI_TAVERN_PI_RUNTIME", "").strip())
            or pi_bin is not None
            or bool(os.environ.get("PI_TAVERN_PI_BIN", "").strip())
            or (binary.resolve().parent / "runtime").is_dir()
        )
        if not has_pi_runtime:
            record_skip(
                "P2-10_native_deepseek_dual_acct",
                "no PI_TAVERN_PI_RUNTIME / --runtime / PI_TAVERN_PI_BIN / --pi-bin configured",
            )
        if has_pi_runtime:
            KEY_DS1 = "sk-p2-native-ds-acct-1"
            KEY_DS2 = "sk-p2-native-ds-acct-2"
            st, ds1_res = http_json(
                srv.base_url,
                "POST",
                "/api/routes",
                {
                    "configVersion": cfg_ver,
                    "displayName": "DeepSeek Native Acct 1",
                    "kind": "native",
                    "nativeProvider": "deepseek",
                    "api": "openai-completions",
                    "baseUrl": f"{review_upstream.base_url}/ds1/v1",
                    "authMode": "required",
                    "defaultModel": "deepseek-v4-pro",
                    "apiKey": KEY_DS1,
                },
            )
            assert st == 200, f"create DS1 failed: {st} {ds1_res}"
            ds1 = ds1_res["route"]
            cfg_ver = int(ds1_res["configVersion"])

            st, ds2_res = http_json(
                srv.base_url,
                "POST",
                "/api/routes",
                {
                    "configVersion": cfg_ver,
                    "displayName": "DeepSeek Native Acct 2 Empty",
                    "kind": "native",
                    "nativeProvider": "deepseek",
                    "api": "openai-completions",
                    "baseUrl": f"{review_upstream.base_url}/ds2/v1",
                    "authMode": "required",
                    "apiKey": KEY_DS2,
                },
            )
            assert st == 200, f"create DS2 failed: {st} {ds2_res}"
            ds2 = ds2_res["route"]
            cfg_ver = int(ds2_res["configVersion"])

            r0 = review_upstream.snapshot_len()
            st, cat_ds = http_json(srv.base_url, "GET", "/api/pi/models")
            assert st == 200
            cat_reqs = len(review_upstream.since(r0))
            pi_models_ds = cat_ds.get("piModels") or []
            ds1_v4 = next((m for m in pi_models_ds if m.get("routeId") == ds1["routeId"] and m.get("modelId") == "deepseek-v4-pro"), None)
            ds1_fl = next((m for m in pi_models_ds if m.get("routeId") == ds1["routeId"] and m.get("modelId") == "deepseek-flash"), None)
            ds2_v4 = next((m for m in pi_models_ds if m.get("routeId") == ds2["routeId"] and m.get("modelId") == "deepseek-v4-pro"), None)
            ds2_fl = next((m for m in pi_models_ds if m.get("routeId") == ds2["routeId"] and m.get("modelId") == "deepseek-flash"), None)
            caps_ok = (
                ds1_v4 is not None
                and ds1_fl is not None
                and ds2_v4 is not None
                and ds2_fl is not None
                and ds1_v4.get("input") == ["text"]
                and ds1_v4.get("reasoning") is True
                and ds1_v4.get("contextWindow") == 1000000
                and ds1_v4.get("maxOutput") == 384000
                and ds2_fl.get("input") == ["text", "image"]
                and ds2_fl.get("reasoning") is True
                and ds2_fl.get("contextWindow") == 1000000
                and ds2_fl.get("maxOutput") == 384000
            )

            # Select DS1 deepseek-v4-pro -> tool continuation -> verify both packets use DS1 key & model.
            st, sel_ds1 = http_json(
                srv.base_url,
                "POST",
                "/api/routes/select",
                {"configVersion": cfg_ver, "routeId": ds1["routeId"], "modelId": "deepseek-v4-pro"},
            )
            assert st == 200, f"select DS1 failed: {st} {sel_ds1}"
            cfg_ver = int(sel_ds1["configVersion"])

            review_upstream.set_mode("tool_once")
            r0 = review_upstream.snapshot_len()
            c0 = assistant_turn_count(srv.base_url, sess_rev_id)
            st1, evs1, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_rev_id, "content": "Native DS1 turn with tool."},
            )
            reqs_ds1 = review_upstream.since(r0)
            dc1 = assistant_turn_count(srv.base_url, sess_rev_id) - c0

            # Switch to DS2 deepseek-flash -> restart -> verify DS2 key & model.
            st, sel_ds2 = http_json(
                srv.base_url,
                "POST",
                "/api/routes/select",
                {"configVersion": cfg_ver, "routeId": ds2["routeId"], "modelId": "deepseek-flash"},
            )
            assert st == 200, f"select DS2 failed: {st} {sel_ds2}"
            srv.stop()
            srv.start()
            st, rstate_after_ds = http_json(srv.base_url, "GET", "/api/routes")
            assert st == 200
            cfg_ver = int(rstate_after_ds["configVersion"])

            review_upstream.set_mode("ok")
            r0 = review_upstream.snapshot_len()
            c0 = assistant_turn_count(srv.base_url, sess_rev_id)
            st2, evs2, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_rev_id, "content": "Native DS2 after restart."},
            )
            reqs_ds2 = review_upstream.since(r0)
            dc2 = assistant_turn_count(srv.base_url, sess_rev_id) - c0

            ds1_auth_ok = len(reqs_ds1) == 2 and all(
                r["auth"] == f"Bearer {KEY_DS1}" and r["path"].startswith("/ds1/") and r["json"].get("model") == "deepseek-v4-pro"
                for r in reqs_ds1
            )
            ds2_auth_ok = len(reqs_ds2) == 1 and all(
                r["auth"] == f"Bearer {KEY_DS2}" and r["path"].startswith("/ds2/") and r["json"].get("model") == "deepseek-flash"
                for r in reqs_ds2
            )
            ok_p2_10 = (
                cat_reqs == 0
                and caps_ok
                and st1 == 200
                and st2 == 200
                and ds1_auth_ok
                and ds2_auth_ok
                and dc1 == 1
                and dc2 == 1
            )
            record_case(
                "P2-10_native_deepseek_dual_acct",
                ok_p2_10,
                2,
                len(reqs_ds1),
                1,
                len(reqs_ds2),
                ds1_auth_ok and ds2_auth_ok,
                "",
                dc1 + dc2,
                f"mode={runtime_mode} inherited caps+restart",
            )

        # ---- CASE P2-11: Empty native catalog rejects unknown select + native stream rejects unknown overrides ----
        st, empty_nat_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Empty Native Route",
                "kind": "native",
                "nativeProvider": "unknown-empty-native",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/empty-nat/v1",
                "authMode": "required",
                "apiKey": "sk-empty-nat",
            },
        )
        assert st == 200, f"create empty native failed: {st} {empty_nat_res}"
        empty_nat = empty_nat_res["route"]
        cfg_ver = int(empty_nat_res["configVersion"])

        # Also create and select a native route with a declared defaultModel so bare & full
        # unknown model overrides on /api/chat/stream are always tested against an active
        # native route (even when --pi-bin is omitted and P2-10 is skipped).
        st, def_nat_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "DefaultModel Native Route",
                "kind": "native",
                "nativeProvider": "unknown-empty-native",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/def-nat/v1",
                "authMode": "required",
                "defaultModel": "declared-native-model",
                "apiKey": "sk-def-nat",
            },
        )
        assert st == 200, f"create defaultModel native failed: {st} {def_nat_res}"
        def_nat = def_nat_res["route"]
        cfg_ver = int(def_nat_res["configVersion"])
        st, sel_def_nat = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": def_nat["routeId"], "modelId": "declared-native-model"},
        )
        assert st == 200, f"select defaultModel native failed: {st} {sel_def_nat}"
        cfg_ver = int(sel_def_nat["configVersion"])

        r0 = review_upstream.snapshot_len()
        c0 = assistant_turn_count(srv.base_url, sess_rev_id)
        st_esel, body_esel = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": empty_nat["routeId"], "modelId": "no-such-model"},
        )
        # Test bare & full unknown model overrides on chat/stream against the active native route.
        st_b, evs_b, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_rev_id, "content": "unknown bare", "model": "no-such-bare-id"},
        )
        st_f, evs_f, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_rev_id, "content": "unknown full", "model": f"pt-rt-{def_nat['routeId']}/no-such-full-id"},
        )
        err_b = next((e for e in evs_b if e.get("type") == "error"), None)
        err_f = next((e for e in evs_f if e.get("type") == "error"), None)
        dreq_11 = len(review_upstream.since(r0))
        dc_11 = assistant_turn_count(srv.base_url, sess_rev_id) - c0
        ok_p2_11 = (
            st_esel == 400
            and body_esel.get("error") == "model_not_found"
            and st_b == 200
            and (err_b or {}).get("code") == "model_not_found"
            and st_f == 200
            and (err_f or {}).get("code") == "model_not_found"
            and dreq_11 == 0
            and dc_11 == 0
        )
        record_case("P2-11_empty_native_unknown_reject", ok_p2_11, 0, dreq_11, 0, 0, True, "model_not_found", dc_11, "empty native + bare/full")

        # ---- CASE P2-12: Historical PNG not resent to text-only route; incompatible PNG rejected ----
        st, sess_img_resp = http_json(
            srv.base_url,
            "POST",
            "/api/sessions",
            {"cardId": card_id, "title": "P2 Image Policy Session"},
        )
        assert st == 200
        sess_img_id = sess_img_resp["session"]["id"]

        st, rt_vis_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Vision Route V",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/vis/v1",
                "authMode": "required",
                "defaultModel": "img-shared",
                "models": [{"id": "img-shared", "vision": True}],
                "apiKey": "sk-vis-v",
            },
        )
        assert st == 200
        rt_vis = rt_vis_res["route"]
        cfg_ver = int(rt_vis_res["configVersion"])

        st, rt_txt_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "TextOnly Route T",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/txt/v1",
                "authMode": "required",
                "defaultModel": "img-shared",
                "models": [{"id": "img-shared", "vision": False}],
                "apiKey": "sk-txt-t",
            },
        )
        assert st == 200
        rt_txt = rt_txt_res["route"]
        cfg_ver = int(rt_txt_res["configVersion"])

        # Select Vision Route V and send PNG.
        st, sel_v = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_vis["routeId"], "modelId": "img-shared"},
        )
        assert st == 200
        cfg_ver = int(sel_v["configVersion"])

        review_upstream.set_mode("ok")
        r0 = review_upstream.snapshot_len()
        st_v, evs_v, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess_img_id,
                "content": "Here is a PNG on vision route.",
                "images": [{"mimeType": "image/png", "data": PNG_1X1_B64}],
            },
        )
        reqs_v = review_upstream.since(r0)
        vis_got_png = len(reqs_v) == 1 and PNG_1X1_B64 in reqs_v[0]["raw"]

        # Switch to TextOnly Route T -> send text-only turn with tool continuation -> 0 image bytes on T.
        st, sel_t = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_txt["routeId"], "modelId": "img-shared"},
        )
        assert st == 200
        cfg_ver = int(sel_t["configVersion"])

        review_upstream.set_mode("tool_once")
        r0 = review_upstream.snapshot_len()
        st_t, evs_t, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_img_id, "content": "Follow-up text only on Route T."},
        )
        reqs_t = review_upstream.since(r0)
        txt_leaked_img = any(
            ("image_url" in r["raw"] or "data:image/" in r["raw"] or PNG_1X1_B64 in r["raw"])
            for r in reqs_t
        )

        # Incompatible PNG on TextOnly Route T -> rejected with capability_unsupported, 0 packets.
        r0 = review_upstream.snapshot_len()
        c0 = assistant_turn_count(srv.base_url, sess_img_id)
        st_bad_img, evs_bad_img, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess_img_id,
                "content": "Bad PNG on text-only route.",
                "images": [{"mimeType": "image/png", "data": PNG_1X1_B64}],
            },
        )
        err_bad_img = next((e for e in evs_bad_img if e.get("type") == "error"), None)
        bad_img_reqs = len(review_upstream.since(r0))
        bad_img_commits = assistant_turn_count(srv.base_url, sess_img_id) - c0

        # Archive readback: verify original PNG on turn 1 is still intact in SQLite.
        st_det, det_img = http_json(srv.base_url, "GET", f"/api/sessions/detail?id={sess_img_id}")
        assert st_det == 200
        archive_has_orig_png = any(
            PNG_1X1_B64 in json.dumps(t.get("images") or t.get("stateJson") or "")
            for t in (det_img.get("turns") or [])
        )

        ok_p2_12 = (
            st_v == 200
            and vis_got_png
            and st_t == 200
            and len(reqs_t) == 2
            and not txt_leaked_img
            and st_bad_img == 200
            and (err_bad_img or {}).get("code") == "capability_unsupported"
            and bad_img_reqs == 0
            and bad_img_commits == 0
            and archive_has_orig_png
        )
        record_case(
            "P2-12_image_strip_and_reject",
            ok_p2_12,
            1,
            len(reqs_v),
            2,
            len(reqs_t),
            True,
            "capability_unsupported",
            bad_img_commits,
            "0 img on T; archive intact",
        )

        # ---- CASE P2-13: Model maxOutput (512 vs 256/2048) and contextWindow (4096 vs 65536) ----
        st, sess_cap_resp = http_json(
            srv.base_url,
            "POST",
            "/api/sessions",
            {"cardId": card_id, "title": "P2 Cap Session"},
        )
        assert st == 200
        sess_cap_id = sess_cap_resp["session"]["id"]

        # Import presets p256 and p2048 via multipart POST /api/presets/upload.
        def upload_preset(filename: str, payload: dict[str, Any]) -> tuple[int, dict[str, Any]]:
            boundary = "----PiTavernP2Boundary7MA4YWxkTrZu0gW"
            content_bytes = json.dumps(payload).encode("utf-8")
            body = (
                f"--{boundary}\r\n"
                f'Content-Disposition: form-data; name="files"; filename="{filename}"\r\n'
                f"Content-Type: application/json\r\n\r\n"
            ).encode("utf-8") + content_bytes + f"\r\n--{boundary}--\r\n".encode("utf-8")
            req = urllib.request.Request(
                srv.base_url + "/api/presets/upload",
                data=body,
                headers={
                    "Content-Type": f"multipart/form-data; boundary={boundary}",
                    "Origin": srv.base_url,
                },
                method="POST",
            )
            try:
                with urllib.request.urlopen(req, timeout=20.0) as resp:
                    raw = resp.read().decode("utf-8", errors="replace")
                    return resp.status, (json.loads(raw) if raw.strip() else {})
            except urllib.error.HTTPError as e:
                raw = e.read().decode("utf-8", errors="replace")
                return e.code, {"raw": raw}

        for pname, pmax in (("pempty", None), ("p256", 256), ("p2048", 2048)):
            preset_payload: dict[str, Any] = {
                "prompts": [
                    {
                        "identifier": "main",
                        "name": "Main",
                        "role": "system",
                        "content": "Synthetic P2 test preset.",
                        "enabled": True,
                    }
                ],
            }
            if pmax is not None:
                preset_payload["openai_max_tokens"] = pmax
            st_p, body_p = upload_preset(f"{pname}.json", preset_payload)
            assert st_p == 200, f"import preset {pname} failed: {st_p} {body_p}"

        st, rt_cap_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Capped Route",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/cap/v1",
                "authMode": "required",
                "defaultModel": "small-win",
                "models": [
                    {"id": "small-win", "contextWindow": 4096, "maxOutput": 512},
                    {"id": "large-win", "contextWindow": 65536, "maxOutput": 512},
                    {"id": "near-win-260k", "contextWindow": 262144, "maxOutput": 260000},
                ],
                "apiKey": "sk-cap-only",
            },
        )
        assert st == 200
        rt_cap = rt_cap_res["route"]
        cfg_ver = int(rt_cap_res["configVersion"])

        # Test maxOutput matrix (no preset, empty preset, p256, p2048) on large-win (window=65536, maxOutput=512).
        st, sel_large0 = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_cap["routeId"], "modelId": "large-win"},
        )
        assert st == 200
        cfg_ver = int(sel_large0["configVersion"])

        review_upstream.set_mode("ok")
        got_max_tokens: list[int] = []
        for pname in ("", "pempty", "p256", "p2048"):
            st, cur_s = http_json(srv.base_url, "GET", "/api/settings")
            assert st == 200
            sp = dict(cur_s.get("settings") or {})
            sp["activePresetName"] = pname
            st, _ = http_json(srv.base_url, "POST", "/api/settings", sp)
            assert st == 200
            r0 = review_upstream.snapshot_len()
            st_c, _, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_cap_id, "content": f"short prompt for {pname or 'none'}"},
            )
            assert st_c == 200
            reqs_c = review_upstream.since(r0)
            assert len(reqs_c) == 1, f"expected 1 packet for {pname or 'none'}, got {len(reqs_c)}"
            mt = reqs_c[0]["json"].get("max_tokens") or reqs_c[0]["json"].get("max_completion_tokens") or 0
            got_max_tokens.append(int(mt))

        # Long input (" 195 692 847 935" * 1450) -> rejected on 4096 (small-win), succeeds on 65536 (large-win).
        st, sel_small = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_cap["routeId"], "modelId": "small-win"},
        )
        assert st == 200
        cfg_ver = int(sel_small["configVersion"])

        long_prompt = " 195 692 847 935" * 1450
        r0 = review_upstream.snapshot_len()
        c0 = assistant_turn_count(srv.base_url, sess_cap_id)
        st_ovf, evs_ovf, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_cap_id, "content": long_prompt},
        )
        err_ovf = next((e for e in evs_ovf if e.get("type") == "error"), None)
        ovf_reqs = len(review_upstream.since(r0))
        ovf_commits = assistant_turn_count(srv.base_url, sess_cap_id) - c0

        st, sel_large = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_cap["routeId"], "modelId": "large-win"},
        )
        assert st == 200
        cfg_ver = int(sel_large["configVersion"])

        r0 = review_upstream.snapshot_len()
        c0 = assistant_turn_count(srv.base_url, sess_cap_id)
        st_ok_lg, evs_ok_lg, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_cap_id, "content": long_prompt},
        )
        lg_reqs = len(review_upstream.since(r0))
        lg_commits = assistant_turn_count(srv.base_url, sess_cap_id) - c0

        # Near-window maxOutput (260000 in 262144) with NO preset and short "Hi!" must succeed via available-window clamp.
        st, cur_s = http_json(srv.base_url, "GET", "/api/settings")
        sp = dict(cur_s.get("settings") or {})
        sp["activePresetName"] = ""
        http_json(srv.base_url, "POST", "/api/settings", sp)
        st, sel_260k = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_cap["routeId"], "modelId": "near-win-260k"},
        )
        assert st == 200
        cfg_ver = int(sel_260k["configVersion"])
        r0 = review_upstream.snapshot_len()
        c0 = assistant_turn_count(srv.base_url, sess_cap_id)
        st_260k, _, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {"sessionId": sess_cap_id, "content": "Hi!"},
        )
        reqs_260k = review_upstream.since(r0)
        commits_260k = assistant_turn_count(srv.base_url, sess_cap_id) - c0
        mt_260k = int((reqs_260k[0]["json"].get("max_tokens") or reqs_260k[0]["json"].get("max_completion_tokens") or 0)) if reqs_260k else 0

        ok_p2_13 = (
            got_max_tokens == [512, 512, 256, 512]
            and st_ovf == 200
            and (err_ovf or {}).get("code") == "context_length_exceeded"
            and ovf_reqs == 0
            and ovf_commits == 0
            and st_ok_lg == 200
            and lg_reqs == 1
            and lg_commits == 1
            and st_260k == 200
            and len(reqs_260k) == 1
            and commits_260k == 1
            and 0 < mt_260k < 260000
        )
        record_case(
            "P2-13_maxOutput_and_contextWindow",
            ok_p2_13,
            0,
            ovf_reqs,
            1,
            lg_reqs,
            True,
            "context_length_exceeded",
            lg_commits,
            f"maxTokens={got_max_tokens} near260k={mt_260k}",
        )

        # ---- CASE P2-14: Direct protocol fallback receipt (normal, fallback, failure controls) ----
        if runtime_mode != "direct":
            record_skip("P2-14_direct_fallback_receipt", f"direct-only fallback receipt case (mode={runtime_mode})")
        if runtime_mode == "direct":
            st, sess_fb_resp = http_json(
                srv.base_url,
                "POST",
                "/api/sessions",
                {"cardId": card_id, "title": "P2 Fallback Receipt Session"},
            )
            assert st == 200
            sess_fb_id = sess_fb_resp["session"]["id"]

            # Clear activePresetName for clean receipt test.
            st, cur_s = http_json(srv.base_url, "GET", "/api/settings")
            sp = dict(cur_s.get("settings") or {})
            sp["activePresetName"] = ""
            http_json(srv.base_url, "POST", "/api/settings", sp)

            # 1) Normal control
            review_upstream.set_mode("ok")
            _, evs_norm, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_fb_id, "content": "normal control"},
            )
            tr_norm = (next((e for e in evs_norm if e.get("type") == "done"), None) or {}).get("turnRoute") or {}

            # 2) Fallback control: /chat/completions 400 -> /responses 200
            review_upstream.set_mode("fallback_responses")
            _, evs_fb, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_fb_id, "content": "fallback control"},
            )
            tr_fb = (next((e for e in evs_fb if e.get("type") == "done"), None) or {}).get("turnRoute") or {}

            # 3) Failure control: both 400 -> error, no done, 0 assistant commits
            review_upstream.set_mode("fail_both")
            c0 = assistant_turn_count(srv.base_url, sess_fb_id)
            _, evs_fail, _ = http_sse(
                srv.base_url,
                "/api/chat/stream",
                {"sessionId": sess_fb_id, "content": "failure control"},
            )
            has_fail_err = any(e.get("type") == "error" for e in evs_fail)
            has_fail_done = any(e.get("type") == "done" for e in evs_fail)
            fail_commits = assistant_turn_count(srv.base_url, sess_fb_id) - c0

            ok_p2_14 = (
                tr_norm.get("api") == "openai-completions"
                and tr_norm.get("configuredApi") == "openai-completions"
                and bool(tr_norm.get("fallbackUsed", False)) is False
                and tr_fb.get("api") == "openai-responses"
                and tr_fb.get("configuredApi") == "openai-completions"
                and tr_fb.get("fallbackUsed") is True
                and has_fail_err
                and not has_fail_done
                and fail_commits == 0
            )
            record_case(
                "P2-14_direct_fallback_receipt",
                ok_p2_14,
                0,
                0,
                0,
                0,
                True,
                "",
                fail_commits,
                "norm+fallback+fail controls",
            )

        # ---- CASE P2-15: POST /api/agent/generate-raw enforces target model contextWindow (4096 vs 65536) ----
        raw_model_id = "org/a"
        raw_key_a = "sk-p2-raw-summary-a-only"
        raw_key_b = "sk-p2-raw-main-b-only"
        st, rt_raw_a_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Raw/Summary Route A",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream.base_url}/raw-a/v1",
                "authMode": "required",
                "defaultModel": raw_model_id,
                "models": [{"id": raw_model_id, "contextWindow": 4096, "maxOutput": 512}],
                "apiKey": raw_key_a,
            },
        )
        assert st == 200, f"create Raw/Summary Route A failed: {st} {rt_raw_a_res}"
        rt_raw_a = rt_raw_a_res["route"]
        cfg_ver = int(rt_raw_a_res["configVersion"])

        st, rt_raw_b_res = http_json(
            srv.base_url,
            "POST",
            "/api/routes",
            {
                "configVersion": cfg_ver,
                "displayName": "Raw/Main Route B",
                "kind": "custom",
                "api": "openai-completions",
                "baseUrl": f"{review_upstream_b.base_url}/raw-b/v1",
                "authMode": "required",
                "defaultModel": raw_model_id,
                "models": [{"id": raw_model_id, "contextWindow": 65536, "maxOutput": 512}],
                "apiKey": raw_key_b,
            },
        )
        assert st == 200, f"create Raw/Main Route B failed: {st} {rt_raw_b_res}"
        rt_raw_b = rt_raw_b_res["route"]
        cfg_ver = int(rt_raw_b_res["configVersion"])

        def set_global_context_window(win: int) -> None:
            for _ in range(2):
                st_g, cur_g = http_json(srv.base_url, "GET", "/api/settings")
                assert st_g == 200
                sp_g = dict(cur_g.get("settings") or {})
                sp_g["contextWindow"] = win
                sp_g["activePresetName"] = ""
                st_p, _ = http_json(srv.base_url, "POST", "/api/settings", sp_g)
                assert st_p == 200
            st_chk, cur_chk = http_json(srv.base_url, "GET", "/api/settings")
            assert st_chk == 200 and int((cur_chk.get("settings") or {}).get("contextWindow") or 0) == win, (
                f"expected global contextWindow={win}, got {cur_chk}"
            )

        def update_route_model_window(route_id: str, new_win: int) -> None:
            nonlocal cfg_ver
            st_r, rs_r = http_json(srv.base_url, "GET", "/api/routes")
            assert st_r == 200
            r_cur = next(r for r in rs_r["routes"] if r["routeId"] == route_id)
            st_u, res_u = http_json(
                srv.base_url,
                "PUT",
                "/api/routes",
                {
                    "routeId": route_id,
                    "version": int(r_cur["version"]),
                    "models": [{"id": raw_model_id, "contextWindow": new_win, "maxOutput": 512}],
                },
            )
            assert st_u == 200, f"update route {route_id} window={new_win} failed: {st_u} {res_u}"
            cfg_ver = int(res_u["configVersion"])

        # Select Route A (org/a, window=4096) and set global contextWindow=65536.
        st, sel_raw_a = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {"configVersion": cfg_ver, "routeId": rt_raw_a["routeId"], "modelId": raw_model_id},
        )
        assert st == 200, f"select Raw Route A failed: {st} {sel_raw_a}"
        cfg_ver = int(sel_raw_a["configVersion"])
        set_global_context_window(65536)

        review_upstream.set_mode("ok")
        review_upstream_b.set_mode("ok")
        raw_long_prompt = " 195 692 847 935" * 1450

        # 15a. 4096 window + long prompt -> local context_length_exceeded, 0 packets on both receivers.
        a0_15 = review_upstream.snapshot_len()
        b0_15 = review_upstream_b.snapshot_len()
        st_raw_ovf, body_raw_ovf = http_json(
            srv.base_url,
            "POST",
            "/api/agent/generate-raw",
            {"prompt": raw_long_prompt},
            timeout=30.0,
        )
        raw_ovf_a = len(review_upstream.since(a0_15))
        raw_ovf_b = len(review_upstream_b.since(b0_15))
        raw_ovf_err = str(body_raw_ovf.get("error") or "")

        # 15b. 4096 window + short prompt -> HTTP 200, 1 packet on A (max_tokens=512), 0 on B.
        a0_15s = review_upstream.snapshot_len()
        b0_15s = review_upstream_b.snapshot_len()
        st_raw_short, body_raw_short = http_json(
            srv.base_url,
            "POST",
            "/api/agent/generate-raw",
            {"prompt": "short synthetic raw check"},
            timeout=30.0,
        )
        raw_short_reqs_a = review_upstream.since(a0_15s)
        raw_short_reqs_b = review_upstream_b.since(b0_15s)
        raw_short_mt = int((raw_short_reqs_a[0]["json"].get("max_tokens") or raw_short_reqs_a[0]["json"].get("max_completion_tokens") or 0)) if raw_short_reqs_a else 0

        # 15c. 65536 window + long prompt -> HTTP 200, 1 packet on A (max_tokens=512), 0 on B.
        update_route_model_window(rt_raw_a["routeId"], 65536)
        a0_15l = review_upstream.snapshot_len()
        b0_15l = review_upstream_b.snapshot_len()
        st_raw_lg, body_raw_lg = http_json(
            srv.base_url,
            "POST",
            "/api/agent/generate-raw",
            {"prompt": raw_long_prompt},
            timeout=30.0,
        )
        raw_lg_reqs_a = review_upstream.since(a0_15l)
        raw_lg_reqs_b = review_upstream_b.since(b0_15l)
        raw_lg_mt = int((raw_lg_reqs_a[0]["json"].get("max_tokens") or raw_lg_reqs_a[0]["json"].get("max_completion_tokens") or 0)) if raw_lg_reqs_a else 0
        raw_auth_ok = (
            all(r.get("auth") == f"Bearer {raw_key_a}" for r in raw_short_reqs_a + raw_lg_reqs_a)
            and raw_ovf_a == 0
            and raw_ovf_b == 0
            and len(raw_short_reqs_b) == 0
            and len(raw_lg_reqs_b) == 0
        )

        raw_short_mt_ok = (raw_short_mt == 512) if runtime_mode == "direct" else (0 < raw_short_mt <= 512)
        ok_p2_15 = (
            st_raw_ovf != 200
            and "context_length_exceeded" in raw_ovf_err
            and raw_ovf_a == 0
            and raw_ovf_b == 0
            and st_raw_short == 200
            and bool(str(body_raw_short.get("text") or "").strip())
            and len(raw_short_reqs_a) == 1
            and len(raw_short_reqs_b) == 0
            and raw_short_mt_ok
            and st_raw_lg == 200
            and bool(str(body_raw_lg.get("text") or "").strip())
            and len(raw_lg_reqs_a) == 1
            and len(raw_lg_reqs_b) == 0
            and raw_lg_mt == 512
            and raw_auth_ok
        )
        record_case(
            "P2-15_generate_raw_contextWindow",
            ok_p2_15,
            0,
            raw_ovf_a,
            0,
            raw_ovf_b,
            raw_auth_ok,
            "context_length_exceeded",
            0,
            f"short={st_raw_short}/mt={raw_short_mt} lg65k={st_raw_lg}/mt={raw_lg_mt}",
        )

        # ---- CASE P2-16: POST /api/sessions/chapters/rollup with explicit summary Route A (4096 vs 65536) and main Route B (65536) ----
        update_route_model_window(rt_raw_a["routeId"], 4096)
        st, sel_rollup = http_json(
            srv.base_url,
            "POST",
            "/api/routes/select",
            {
                "configVersion": cfg_ver,
                "routeId": rt_raw_b["routeId"],
                "modelId": raw_model_id,
                "summaryMode": "explicit",
                "summaryRouteId": rt_raw_a["routeId"],
                "summaryModelId": raw_model_id,
            },
        )
        assert st == 200, f"select main B + explicit summary A failed: {st} {sel_rollup}"
        cfg_ver = int(sel_rollup["configVersion"])
        set_global_context_window(65536)

        # Import isolated synthetic session: opening + 6 floors of "合成测试旧港记忆" * 130.
        floor_body = "合成测试旧港记忆" * 130
        jsonl_lines = [
            json.dumps({"user_name": "Tester", "character_name": "OldHarbor"}, ensure_ascii=False),
            json.dumps({"name": "OldHarbor", "is_user": False, "mes": "合成测试开场白"}, ensure_ascii=False),
        ]
        for floor_idx in range(6):
            is_user = (floor_idx % 2 == 0)
            jsonl_lines.append(
                json.dumps(
                    {
                        "name": "Tester" if is_user else "OldHarbor",
                        "is_user": is_user,
                        "mes": floor_body,
                    },
                    ensure_ascii=False,
                )
            )
        jsonl_bytes = ("\n".join(jsonl_lines) + "\n").encode("utf-8")
        boundary_j = "----PiTavernP2RollupJsonlBoundary9X"
        mp_body = (
            f"--{boundary_j}\r\n"
            f'Content-Disposition: form-data; name="cardId"\r\n\r\n'
            f"{card_id}\r\n"
            f"--{boundary_j}\r\n"
            f'Content-Disposition: form-data; name="files"; filename="p2-rollup-window.jsonl"\r\n'
            f"Content-Type: application/jsonl\r\n\r\n"
        ).encode("utf-8") + jsonl_bytes + f"\r\n--{boundary_j}--\r\n".encode("utf-8")
        req_imp = urllib.request.Request(
            srv.base_url + "/api/sessions/import-jsonl",
            data=mp_body,
            headers={
                "Content-Type": f"multipart/form-data; boundary={boundary_j}",
                "Origin": srv.base_url,
            },
            method="POST",
        )
        with urllib.request.urlopen(req_imp, timeout=20.0) as resp_imp:
            imp_data = json.loads(resp_imp.read().decode("utf-8", errors="replace"))
        rollup_sess_id = imp_data["session"]["id"]

        def chapter_and_memory_counts(sid: str) -> tuple[int, int]:
            st_ch, ch_body = http_json(srv.base_url, "GET", f"/api/sessions/chapters?id={sid}")
            assert st_ch == 200
            st_mm, mm_body = http_json(srv.base_url, "GET", f"/api/memories?sessionId={sid}&includeHidden=1")
            assert st_mm == 200
            return len(ch_body.get("chapters") or []), len(mm_body.get("memories") or [])

        ch0, mem0 = chapter_and_memory_counts(rollup_sess_id)
        review_upstream.set_mode("rollup_chapter")
        review_upstream_b.set_mode("rollup_chapter")

        # 16a. Summary Route A window=4096 -> local context_length_exceeded, 0 packets on A & B, 0 chapters/memories added.
        a0_16 = review_upstream.snapshot_len()
        b0_16 = review_upstream_b.snapshot_len()
        st_ru_ovf, body_ru_ovf = http_json(
            srv.base_url,
            "POST",
            "/api/sessions/chapters/rollup",
            {"sessionId": rollup_sess_id},
            timeout=30.0,
        )
        ru_ovf_a = len(review_upstream.since(a0_16))
        ru_ovf_b = len(review_upstream_b.since(b0_16))
        ru_ovf_err = str(body_ru_ovf.get("error") or "")
        ch1, mem1 = chapter_and_memory_counts(rollup_sess_id)

        # 16b. Summary Route A window=65536 -> HTTP 200, 1 packet on A only (0 on B), +1 chapter.
        update_route_model_window(rt_raw_a["routeId"], 65536)
        a0_16_ok = review_upstream.snapshot_len()
        b0_16_ok = review_upstream_b.snapshot_len()
        st_ru_ok, body_ru_ok = http_json(
            srv.base_url,
            "POST",
            "/api/sessions/chapters/rollup",
            {"sessionId": rollup_sess_id},
            timeout=30.0,
        )
        ru_ok_reqs_a = review_upstream.since(a0_16_ok)
        ru_ok_reqs_b = review_upstream_b.since(b0_16_ok)
        ch2, mem2 = chapter_and_memory_counts(rollup_sess_id)
        ru_ok_mt = int((ru_ok_reqs_a[0]["json"].get("max_tokens") or ru_ok_reqs_a[0]["json"].get("max_completion_tokens") or 0)) if ru_ok_reqs_a else 0
        ru_auth_ok = (
            len(ru_ok_reqs_a) == 1
            and ru_ok_reqs_a[0].get("auth") == f"Bearer {raw_key_a}"
            and ru_ovf_a == 0
            and ru_ovf_b == 0
            and len(ru_ok_reqs_b) == 0
        )

        ok_p2_16 = (
            st_ru_ovf != 200
            and "context_length_exceeded" in ru_ovf_err
            and ru_ovf_a == 0
            and ru_ovf_b == 0
            and (ch1 - ch0) == 0
            and (mem1 - mem0) == 0
            and st_ru_ok == 200
            and len(ru_ok_reqs_a) == 1
            and len(ru_ok_reqs_b) == 0
            and ru_ok_mt == 512
            and (ch2 - ch1) == 1
            and ru_auth_ok
        )
        record_case(
            "P2-16_rollup_summary_contextWindow",
            ok_p2_16,
            1,
            len(ru_ok_reqs_a),
            0,
            len(ru_ok_reqs_b),
            ru_auth_ok,
            "context_length_exceeded",
            ch2 - ch0,
            f"ovfA={ru_ovf_a}/B={ru_ovf_b}/ch={ch1 - ch0}/mem={mem1 - mem0} okMt={ru_ok_mt}",
        )

        # Print sanitized summary table.
        print(f"\n=== P2 Dual-Loopback E2E Acceptance Summary (mode={runtime_mode}, 0 external requests, $0 cost) ===")
        header = f"{'Case':<36} {'Status':<6} {'A(got/exp)':<11} {'B(got/exp)':<11} {'AuthOK':<7} {'ErrorCode':<24} {'CommitΔ':<8} {'Note'}"
        print(header)
        print("-" * len(header))
        for r in results:
            print(
                f"{r['case']:<36} {r['status']:<6} {r['a_packets']:<11} {r['b_packets']:<11} "
                f"{str(r['auth_ok']):<7} {r['error_code']:<24} {r['commit_delta']:<8} {r['note']}"
            )
        executed_count = sum(1 for r in results if r["status"] != "SKIP")
        passed_count = sum(1 for r in results if r["status"] == "PASS")
        if skipped:
            print("\nSkipped cases:")
            for sk in skipped:
                print(f"  - {sk['case']}: {sk['reason']}")
        print(
            f"\nALL {passed_count}/{executed_count} EXECUTED P2 DUAL-LOOPBACK CASES PASSED "
            f"(mode={runtime_mode}, skipped={len(skipped)})."
        )
        return 0
    finally:
        srv.stop()
        review_upstream.close()
        review_upstream_b.close()
        upstream_a.close()
        upstream_b.close()
        shutil.rmtree(tmp_root, ignore_errors=True)


def main() -> int:
    parser = argparse.ArgumentParser(description="P2 Dual-Loopback E2E Acceptance Suite")
    parser.add_argument("--binary", type=Path, default=None, help="Path to compiled pi-tavern binary")
    parser.add_argument(
        "--runtime-mode",
        choices=("direct", "pi_rpc"),
        default="direct",
        help="Runtime mode to test (direct or pi_rpc)",
    )
    parser.add_argument(
        "--runtime",
        "--pi-runtime",
        dest="pi_runtime",
        type=Path,
        default=None,
        help="Optional path to bundled Pi runtime directory (sets PI_TAVERN_PI_RUNTIME)",
    )
    parser.add_argument(
        "--pi-bin",
        type=Path,
        default=None,
        help="Optional path to locked Pi CLI wrapper/binary (sets PI_TAVERN_PI_BIN)",
    )
    args = parser.parse_args()

    built_tmp: Path | None = None
    binary = args.binary
    if binary is None:
        built_tmp = Path(tempfile.mkdtemp(prefix="pi-tavern-p2-bin-"))
        binary = built_tmp / "pi-tavern"
        env = dict(os.environ)
        env["CGO_ENABLED"] = "0"
        subprocess.run(
            ["go", "build", "-trimpath", "-o", str(binary), "./cmd/pi-tavern"],
            cwd=str(REPO_ROOT),
            env=env,
            check=True,
        )
    try:
        return run_suite(
            binary,
            runtime_mode=args.runtime_mode,
            pi_runtime=args.pi_runtime,
            pi_bin=args.pi_bin,
        )
    finally:
        if built_tmp is not None:
            shutil.rmtree(built_tmp, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
