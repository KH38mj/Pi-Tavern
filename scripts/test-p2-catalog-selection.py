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
    def __init__(self, binary: Path, data_dir: Path, port: int) -> None:
        self.binary = binary
        self.data_dir = data_dir
        self.port = port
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
        self.proc = subprocess.Popen(
            cmd,
            stdout=log_f,
            stderr=subprocess.STDOUT,
            cwd=str(REPO_ROOT),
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


def run_suite(binary: Path) -> int:
    tmp_root = Path(tempfile.mkdtemp(prefix="pi-tavern-p2-e2e-"))
    results: list[dict[str, Any]] = []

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
    interleave_release_step2 = threading.Event()
    interleave_a_count = [0]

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
                interleave_step1_seen.set()
            elif interleave_a_count[0] == 2:
                interleave_release_step2.wait(timeout=15.0)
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
    srv = ServerProcess(binary, data_dir, port)

    try:
        srv.start()

        # Configure direct mode explicitly (0 Pi external dependency).
        st, cur_cfg = http_json(srv.base_url, "GET", "/api/settings")
        assert st == 200
        settings_payload = dict(cur_cfg.get("settings") or {})
        settings_payload["runtimeMode"] = "direct"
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
        interleave_release_step2.clear()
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

        # Complete Session 2 on Route B while Session 1 is still paused!
        st2, evs2, _ = http_sse(
            srv.base_url,
            "/api/chat/stream",
            {
                "sessionId": sess2_id,
                "content": "Interleaved Session 2 turn on Route B.",
                "routeId": route_b["routeId"],
                "configVersion": cfg_ver,
            },
        )
        # Release Session 1 step 2 -> must continue on Route A with Key A!
        interleave_release_step2.set()
        t1.join(timeout=20.0)
        interleave_armed.clear()

        da = upstream_a.record_count() - a0
        db = upstream_b.record_count() - b0
        dc1 = assistant_turn_count(srv.base_url, sess1_id) - c1_0
        dc2 = assistant_turn_count(srv.base_url, sess2_id) - c2_0
        auth_ok = all_records_auth_ok(upstream_a, a0, KEY_A) and all_records_auth_ok(upstream_b, b0, KEY_B)
        s1_deltas = "".join(e.get("delta", "") for e in sess1_out.get("events", []) if e.get("type") == "delta")
        s2_deltas = "".join(e.get("delta", "") for e in evs2 if e.get("type") == "delta")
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
        record_case("P2-08_dual_session_interleaving", ok_p2_08, 2, da, 2, db, auth_ok, "", dc1 + dc2, "S1 frozen A, S2 ran B")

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

        # Print sanitized summary table.
        print("\n=== P2 Dual-Loopback E2E Acceptance Summary (0 external requests, $0 cost) ===")
        header = f"{'Case':<36} {'Status':<6} {'A(got/exp)':<11} {'B(got/exp)':<11} {'AuthOK':<7} {'ErrorCode':<20} {'CommitΔ':<8} {'Note'}"
        print(header)
        print("-" * len(header))
        for r in results:
            print(
                f"{r['case']:<36} {r['status']:<6} {r['a_packets']:<11} {r['b_packets']:<11} "
                f"{str(r['auth_ok']):<7} {r['error_code']:<20} {r['commit_delta']:<8} {r['note']}"
            )
        print(f"\nALL {len(results)}/{len(results)} P2 DUAL-LOOPBACK CASES PASSED.")
        return 0
    finally:
        srv.stop()
        upstream_a.close()
        upstream_b.close()
        shutil.rmtree(tmp_root, ignore_errors=True)


def main() -> int:
    parser = argparse.ArgumentParser(description="P2 Dual-Loopback E2E Acceptance Suite")
    parser.add_argument("--binary", type=Path, default=None, help="Path to compiled pi-tavern binary")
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
        return run_suite(binary)
    finally:
        if built_tmp is not None:
            shutil.rmtree(built_tmp, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
