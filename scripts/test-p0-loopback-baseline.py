#!/usr/bin/env python3
"""P0 Loopback Baseline End-to-End Test Runner (5 Pi APIs / 11 Native Providers).

Exercises the real pi-tavern HTTP API (GET /api/pi/models, POST /api/chat/stream)
and SQLite readback against a strictly isolated temporary --data-dir and the
shared P0 loopback upstream receiver (0 external requests, $0 cost).

Hard boundaries:
  - Fails closed if no Pi runtime (--runtime or --pi-bin) is supplied; NEVER
    falls back to Direct HTTP and reports pass.
  - Preserves native Pi providers, catalogs, and adapters (replaces ONLY baseUrl
    and fake apiKey in isolated data/pi/models.json).
  - Real host recall_history execution against SQLite (no scripted fake tool return).
  - Baseline totals: 11 routes, 22 loopback requests, 11 tool executions, 11 body commits.
  - Failure & isolation cases: wrong model, wrong tool correlation, stream drop,
    cancel, revocation, and strict view.
  - Reports bundled Pi E2E / Windows verification explicitly as `unverified` when
    executed on Linux with a standalone locked-version Pi binary (--pi-bin).
"""
from __future__ import annotations

import argparse
from contextlib import closing, contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
FIXTURES_DIR = HERE / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import p0_loopback_upstream as up  # noqa: E402
import w9_recall_synth as synth  # noqa: E402

HOST = synth.HOST
OPENER = synth.OPENER

OLD_FLOOR_MARKER = "P0-OLD-FLOOR-MARKER-7B4E9C"
STRICT_VIEW_PRIVATE_SENTINEL = "P0-STRICT-PRIVATE-SENTINEL-9F2A1D"
PARTIAL_COMMIT_MARKER = "P0_PARTIAL_SHOULD_NOT_COMMIT"


@contextmanager
def _open_sqlite(db_path: Path):
    """Open a SQLite connection, manage its transaction, and ALWAYS close it.

    Python's `with sqlite3.connect(...)` only manages commit/rollback and leaves
    the connection handle open until garbage collection, causing `[WinError 32]`
    on Windows when cleaning up the temporary directory containing `pi-tavern.db`.
    """
    conn = sqlite3.connect(str(db_path))
    try:
        with conn:
            yield conn
    finally:
        conn.close()


def _http_json(origin: str, path: str, payload: dict[str, Any] | None = None, *, method: str | None = None, timeout: float = 30.0) -> tuple[int, dict[str, Any]]:
    url = f"{origin}{path}"
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8") if payload is not None else None
    req_method = method or ("POST" if payload is not None else "GET")
    headers = {"Content-Type": "application/json"} if data is not None else {}
    req = urllib.request.Request(url, data=data, headers=headers, method=req_method)
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return resp.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw) if raw.strip() else {}
        except json.JSONDecodeError:
            parsed = {"raw": raw}
        return exc.code, parsed


def _stream_chat(origin: str, payload: dict[str, Any], *, timeout: float = 60.0) -> dict[str, Any]:
    """POST /api/chat/stream and parse all SSE events until stream EOF."""
    url = f"{origin}/api/chat/stream"
    raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=raw,
        headers={"Content-Type": "application/json", "Accept": "text/event-stream"},
        method="POST",
    )
    events: list[dict[str, Any]] = []
    deltas: list[str] = []
    tool_traces: list[dict[str, Any]] = []
    terminal_type = ""
    terminal_error = ""
    http_status = 0
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            http_status = resp.status
            for raw_line in resp:
                line = raw_line.decode("utf-8", errors="replace").strip()
                if not line.startswith("data:"):
                    continue
                data_str = line[5:].strip()
                if not data_str or data_str == "[DONE]":
                    continue
                try:
                    ev = json.loads(data_str)
                except json.JSONDecodeError:
                    continue
                if not isinstance(ev, dict):
                    continue
                events.append(ev)
                etype = str(ev.get("type") or "")
                if etype == "delta":
                    deltas.append(str(ev.get("text") or ev.get("delta") or ""))
                elif etype == "tool_trace":
                    tool_traces.append(ev)
                elif etype in ("done", "error"):
                    terminal_type = etype
                    if etype == "error":
                        terminal_error = str(ev.get("error") or ev.get("message") or "")
    except urllib.error.HTTPError as exc:
        http_status = exc.code
        body = exc.read().decode("utf-8", errors="replace")
        terminal_type = "http_error"
        terminal_error = body[:300]
    except Exception as exc:
        terminal_type = "transport_error"
        terminal_error = str(exc)

    return {
        "httpStatus": http_status,
        "terminalType": terminal_type,
        "terminalError": terminal_error,
        "deltaText": "".join(deltas),
        "toolTraces": tool_traces,
        "events": events,
    }


def _stream_chat_and_cancel(
    port: int,
    payload: dict[str, Any],
    *,
    first_chunk_event: threading.Event,
    timeout: float = 20.0,
) -> dict[str, Any]:
    """Open POST /api/chat/stream via raw HTTPConnection and abort mid-stream."""
    conn = http.client.HTTPConnection(HOST, port, timeout=timeout)
    resp: http.client.HTTPResponse | None = None
    try:
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        conn.request(
            "POST",
            "/api/chat/stream",
            body=raw,
            headers={"Content-Type": "application/json", "Accept": "text/event-stream"},
        )
        resp = conn.getresponse()
        got_chunk = first_chunk_event.wait(timeout=10.0)
        # Give pi-tavern a brief moment to receive the partial delta, then abort TCP socket.
        time.sleep(0.25)
        return {"httpStatus": resp.status, "sawUpstreamChunk": got_chunk}
    finally:
        if resp is not None:
            try:
                resp.close()
            except Exception:
                pass
        try:
            conn.close()
        except Exception:
            pass


def _build_temp_binary(tmp_dir: Path) -> Path:
    suffix = ".exe" if os.name == "nt" else ""
    out_bin = tmp_dir / f"pi-tavern-p0{suffix}"
    env = dict(os.environ)
    env["CGO_ENABLED"] = "0"
    proc = subprocess.run(
        ["go", "build", "-o", str(out_bin), "./cmd/pi-tavern"],
        cwd=str(ROOT),
        env=env,
        capture_output=True,
        text=True,
        timeout=180,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"go build failed ({proc.returncode}): {proc.stderr.strip()}")
    return out_bin


def _seed_synthetic_session(data_dir: Path, origin: str) -> tuple[str, str]:
    """Seed a synthetic card + 35-floor session where floor 1 holds OLD_FLOOR_MARKER."""
    cards_dir = data_dir / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card_doc = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": "P0回环测试档案员",
            "description": "P0 loopback baseline synthetic character card.",
            "personality": "Concise and accurate.",
            "scenario": "Isolated loopback test archive.",
            "first_mes": f"欢迎来到回环测试档案室。旧档案标记：{OLD_FLOOR_MARKER}。",
            "system_prompt": "Follow tool results faithfully.",
        },
    }
    card_path = cards_dir / "p0_loopback_card.json"
    card_path.write_text(json.dumps(card_doc, ensure_ascii=False, indent=2), encoding="utf-8")

    st, scan_resp = _http_json(origin, "/api/cards/scan", {"dir": str(cards_dir)})
    if st != 200:
        raise RuntimeError(f"POST /api/cards/scan failed ({st}): {scan_resp}")

    st, cards_resp = _http_json(origin, "/api/cards")
    if st != 200:
        raise RuntimeError(f"GET /api/cards failed ({st}): {cards_resp}")
    cards = cards_resp.get("cards") or []
    card_id = ""
    for c in cards:
        if isinstance(c, dict) and c.get("name") == "P0回环测试档案员":
            card_id = str(c.get("id") or "")
            break
    if not card_id:
        raise RuntimeError(f"synthetic P0 card not found after scan: {cards_resp}")

    st, sess_resp = _http_json(origin, "/api/sessions", {"cardId": card_id, "title": "P0 Loopback Baseline"})
    if st != 200:
        raise RuntimeError(f"POST /api/sessions failed ({st}): {sess_resp}")
    session_id = str((sess_resp.get("session") or {}).get("id") or sess_resp.get("id") or "")
    if not session_id:
        raise RuntimeError(f"missing session id in POST /api/sessions response: {sess_resp}")

    # Seed 34 synthetic turns directly in SQLite so floor 1 (with OLD_FLOOR_MARKER)
    # sits outside the recent hot window and must be retrieved via recall_history.
    # Also include a private sentinel in floor 2 for strict-view isolation checks.
    db_path = data_dir / "pi-tavern.db"
    now_ts = int(time.time())
    with _open_sqlite(db_path) as conn:
        with closing(conn.cursor()) as cur:
            # Update floor 1 (greeting) to guarantee OLD_FLOOR_MARKER is on floor 1.
            cur.execute(
                "SELECT id FROM turns WHERE session_id = ? ORDER BY id ASC LIMIT 1",
                (session_id,),
            )
            row = cur.fetchone()
            if row:
                cur.execute(
                    "UPDATE turns SET content = ? WHERE id = ?",
                    (f"【1楼旧档案】唯一合成标记：{OLD_FLOOR_MARKER}。", row[0]),
                )
            else:
                cur.execute(
                    "INSERT INTO turns (session_id, role, content, created_at) VALUES (?, ?, ?, ?)",
                    (session_id, "assistant", f"【1楼旧档案】唯一合成标记：{OLD_FLOOR_MARKER}。", now_ts - 400),
                )
            # Floor 2 holds the private sentinel (must never leak in strictView).
            cur.execute(
                "INSERT INTO turns (session_id, role, content, created_at) VALUES (?, ?, ?, ?)",
                (session_id, "assistant", f"【2楼私密记录】仅限知情者：{STRICT_VIEW_PRIVATE_SENTINEL}。", now_ts - 390),
            )
            # Floors 3..34 push floors 1..2 outside the recent window.
            for floor in range(3, 35):
                role = "user" if floor % 2 == 1 else "assistant"
                cur.execute(
                    "INSERT INTO turns (session_id, role, content, created_at) VALUES (?, ?, ?, ?)",
                    (session_id, role, f"【{floor}楼常规记录】回环基线填充内容 #{floor}。", now_ts - (380 - floor)),
                )

    return card_id, session_id


def _count_assistant_turns(data_dir: Path, session_id: str) -> tuple[int, str]:
    """Return (assistant_turn_count, latest_assistant_content) from SQLite."""
    db_path = data_dir / "pi-tavern.db"
    with _open_sqlite(db_path) as conn:
        with closing(conn.cursor()) as cur:
            cur.execute(
                "SELECT COUNT(*) FROM turns WHERE session_id = ? AND role = 'assistant'",
                (session_id,),
            )
            cnt = int(cur.fetchone()[0])
            cur.execute(
                "SELECT content FROM turns WHERE session_id = ? AND role = 'assistant' ORDER BY id DESC LIMIT 1",
                (session_id,),
            )
            row = cur.fetchone()
            latest = str(row[0]) if row else ""
            return cnt, latest


def _count_partial_marker_turns(data_dir: Path, session_id: str, marker: str = PARTIAL_COMMIT_MARKER) -> int:
    """Return count of turns in `session_id` containing the partial-commit marker."""
    db_path = data_dir / "pi-tavern.db"
    with _open_sqlite(db_path) as conn:
        with closing(conn.cursor()) as cur:
            cur.execute(
                "SELECT COUNT(*) FROM turns WHERE session_id = ? AND content LIKE ?",
                (session_id, f"%{marker}%"),
            )
            return int(cur.fetchone()[0])


def _select_model_for_provider(pi_models: list[dict[str, Any]], spec: up.ProviderRouteSpec) -> dict[str, Any] | None:
    candidates = [m for m in pi_models if isinstance(m, dict) and m.get("provider") == spec.provider]
    if not candidates:
        return None
    by_id = {str(m.get("id") or ""): m for m in candidates}
    for pref in spec.preferred_models:
        if pref in by_id:
            return by_id[pref]
        qualified = f"{spec.provider}/{pref}"
        if qualified in by_id:
            return by_id[qualified]
    # Avoid deep-research preview models if regular chat models exist.
    for m in candidates:
        mid = str(m.get("id") or "")
        if "deep-research" not in mid.lower():
            return m
    return candidates[0]


def _bare_model_id(provider: str, raw_id: str) -> str:
    prefix = f"{provider}/"
    if raw_id.startswith(prefix):
        return raw_id[len(prefix):]
    return raw_id


def _qualified_model_id(provider: str, raw_id: str) -> str:
    prefix = f"{provider}/"
    if raw_id.startswith(prefix):
        return raw_id
    return f"{provider}/{raw_id}"


def _write_models_json(data_dir: Path, models_doc: dict[str, Any]) -> Path:
    pi_dir = data_dir / "pi"
    pi_dir.mkdir(parents=True, exist_ok=True)
    path = pi_dir / "models.json"
    path.write_text(json.dumps(models_doc, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return path


def _configure_pi_settings(origin: str, runtime_source: str) -> None:
    st, resp = _http_json(
        origin,
        "/api/settings",
        {
            "runtimeMode": "pi_rpc",
            "runtimeSource": runtime_source,
            "cacheTtlSeconds": 3600,
            "enableAutoRollup": False,
        },
    )
    if st != 200:
        raise RuntimeError(f"POST /api/settings failed ({st}): {resp}")


def _expected_path_matches(spec: up.ProviderRouteSpec, path: str, expected_bare: str) -> bool:
    if spec.api == "google-generative-ai":
        return path == f"{spec.base_path}/models/{expected_bare}{spec.expected_endpoint_suffix}"
    return path == f"{spec.base_path}{spec.expected_endpoint_suffix}"


def _packet_matches_route_and_model(
    rec: dict[str, Any],
    spec: up.ProviderRouteSpec,
    expected_bare: str,
) -> tuple[bool, bool]:
    """Return (route_matches, model_matches) for a single recorded upstream packet."""
    route_ok = (
        str(rec.get("provider") or "") == spec.provider
        and str(rec.get("api") or "") == spec.api
        and _expected_path_matches(spec, str(rec.get("path") or ""), expected_bare)
    )
    model_ok = str(rec.get("model") or "") == expected_bare
    return route_ok, model_ok


def has_host_tool_trace(tool_traces: list[dict[str, Any]], expected_tool: str = "recall_history") -> bool:
    """Verify independent host-side tool_trace SSE evidence for `expected_tool`."""
    for trace in tool_traces:
        if not isinstance(trace, dict):
            continue
        if str(trace.get("type") or "tool_trace") != "tool_trace":
            continue
        if str(trace.get("toolName") or "").strip() == expected_tool:
            return True
    return False


def evaluate_route_result(
    *,
    spec: up.ProviderRouteSpec,
    selected_model: str,
    expected_bare: str,
    stream_res: dict[str, Any],
    prov_recs: list[dict[str, Any]],
    total_delta_recs: int,
    before_commits: int,
    after_commits: int,
    latest_body: str,
    expected_reply: str,
    expected_tool: str = "recall_history",
) -> dict[str, Any]:
    """Strictly evaluate one P0 provider route per packet and per independent evidence source."""
    failure_reasons: list[str] = []

    req_paths = [str(r.get("path") or "") for r in prov_recs]
    per_packet_models = [str(r.get("model") or "") for r in prov_recs]
    unique_models = sorted({m for m in per_packet_models if m})

    packet_route_checks: list[bool] = []
    packet_model_checks: list[bool] = []
    for rec in prov_recs:
        r_ok, m_ok = _packet_matches_route_and_model(rec, spec, expected_bare)
        packet_route_checks.append(r_ok)
        packet_model_checks.append(m_ok)

    packet_routes_match = len(prov_recs) == 2 and all(packet_route_checks)
    packet_models_match = len(prov_recs) == 2 and all(packet_model_checks)
    no_other_route_requests = total_delta_recs == len(prov_recs)

    if len(prov_recs) != 2:
        failure_reasons.append(f"expected_2_packets_got_{len(prov_recs)}")
    if not no_other_route_requests:
        failure_reasons.append(f"unexpected_other_route_requests:total={total_delta_recs},prov={len(prov_recs)}")
    if not packet_routes_match:
        failure_reasons.append("packet_route_mismatch")
    if not packet_models_match:
        failure_reasons.append(f"packet_model_mismatch:expected={expected_bare},got={per_packet_models}")

    step1_call_id = ""
    step1_ok = False
    if len(prov_recs) >= 1:
        p1 = prov_recs[0]
        step1_call_id = str(p1.get("toolCallId") or "")
        mistral_id_ok = (spec.api != "mistral-conversations") or (len(step1_call_id) == 9)
        step1_ok = (
            int(p1.get("status") or 0) == 200
            and str(p1.get("action") or "") == "tool_call"
            and bool(step1_call_id)
            and p1.get("authPresent") is True
            and mistral_id_ok
            and packet_route_checks[0]
            and packet_model_checks[0]
        )
    if not step1_ok:
        failure_reasons.append("step1_tool_call_evidence_invalid")

    step2_call_id = ""
    correlated = False
    correlation_mode = ""
    step2_ok = False
    if len(prov_recs) >= 2:
        p2 = prov_recs[1]
        step2_call_id = str(p2.get("toolCallId") or "")
        correlated = bool(p2.get("toolResultCorrelated"))
        correlation_mode = str(p2.get("correlationMode") or "")
        allowed_modes = {"explicit_id", "unique_name_pair"} if spec.api == "google-generative-ai" else {"explicit_id"}
        step2_ok = (
            int(p2.get("status") or 0) == 200
            and str(p2.get("action") or "") == "final_reply"
            and correlated
            and bool(step1_call_id)
            and step2_call_id == step1_call_id
            and correlation_mode in allowed_modes
            and p2.get("authPresent") is True
            and packet_route_checks[1]
            and packet_model_checks[1]
        )
    if not step2_ok:
        failure_reasons.append("step2_correlation_or_reply_evidence_invalid")

    tool_trace_ok = has_host_tool_trace(stream_res.get("toolTraces") or [], expected_tool)
    if not tool_trace_ok:
        failure_reasons.append("missing_independent_host_tool_trace")

    # Independent host execution requires BOTH host tool_trace AND verified 2-step correlation.
    tool_executed = bool(tool_trace_ok and step1_ok and step2_ok and correlated)

    stream_ok = int(stream_res.get("httpStatus") or 0) == 200 and str(stream_res.get("terminalType") or "") == "done"
    if not stream_ok:
        failure_reasons.append(f"stream_not_done:http={stream_res.get('httpStatus')},terminal={stream_res.get('terminalType')}")

    db_committed = (after_commits == before_commits + 1) and (expected_reply in latest_body)
    if not db_committed:
        failure_reasons.append(f"db_commit_invalid:delta={after_commits - before_commits}")

    route_ok = (
        stream_ok
        and len(prov_recs) == 2
        and total_delta_recs == 2
        and packet_routes_match
        and packet_models_match
        and step1_ok
        and step2_ok
        and tool_trace_ok
        and tool_executed
        and db_committed
    )

    err_parts = [str(stream_res.get("terminalError") or "").strip(), "; ".join(failure_reasons)]
    err_msg = " | ".join(p for p in err_parts if p) if not route_ok else ""

    return {
        "provider": spec.provider,
        "api": spec.api,
        "selectedModel": selected_model,
        "actualModel": unique_models[0] if len(unique_models) == 1 else ",".join(per_packet_models),
        "actualModels": per_packet_models,
        "packetRoutesMatch": packet_routes_match,
        "packetModelsMatch": packet_models_match,
        "packetAuthPresent": len(prov_recs) == 2 and all(r.get("authPresent") is True for r in prov_recs),
        "requestPaths": req_paths,
        "requestCount": len(prov_recs),
        "toolCallId": step1_call_id,
        "step2ToolCallId": step2_call_id,
        "toolTraceObserved": tool_trace_ok,
        "toolExecuted": tool_executed,
        "toolResultCorrelated": correlated,
        "correlationMode": correlation_mode,
        "terminalState": str(stream_res.get("terminalType") or ""),
        "dbCommitted": db_committed,
        "status": "pass" if route_ok else "fail",
        "failureReasons": failure_reasons,
        "error": err_msg,
    }


_SESSION_OR_DB_ERROR_MARKERS = (
    "sql: no rows",
    "no rows in result set",
    "session not found",
    "missing sessionid",
    "foreign key constraint",
    "database is locked",
    "sqlite",
)

_MODEL_NOT_FOUND_PHRASES = (
    "model not found",
    "unknown model",
    "no such model",
    "invalid model",
    "unsupported model",
    "model does not exist",
    "model is not available",
    "model unavailable",
    "模型不存在",
    "未找到模型",
    "找不到模型",
    "未知模型",
    "模型不可用",
)

_PROVIDER_OR_AUTH_UNAVAILABLE_PHRASES = (
    "provider not found",
    "unknown provider",
    "provider unavailable",
    "provider not configured",
    "no api key",
    "missing api key",
    "api key not configured",
    "credentials missing",
    "credentials revoked",
    "auth revoked",
    "未配置密钥",
    "缺少密钥",
    "凭证已撤销",
    "服务商不可用",
)


def _is_non_transport_error(stream_res: dict[str, Any]) -> bool:
    """Return True only when pi-tavern returned an actual HTTP/SSE error (not client transport_error)."""
    http_status = int(stream_res.get("httpStatus") or 0)
    term = str(stream_res.get("terminalType") or "")
    return http_status != 0 and term in ("error", "http_error")


def _has_valid_session_user_turn(stream_res: dict[str, Any], expected_session_id: str) -> bool:
    """Verify SSE `user_turn` event proving POST /api/chat/stream entered `expected_session_id`."""
    if not expected_session_id:
        return False
    events = stream_res.get("events") or []
    for ev in events:
        if not isinstance(ev, dict):
            continue
        if str(ev.get("type") or "") != "user_turn":
            continue
        turn = ev.get("turn")
        if not isinstance(turn, dict):
            continue
        if (
            str(turn.get("sessionId") or "") == expected_session_id
            and str(turn.get("role") or "") == "user"
            and int(turn.get("id") or 0) > 0
        ):
            return True
    return False


def _error_mentions_target_model(error_text: str, target_model: str) -> bool:
    """Verify the error message attributes the rejection to `target_model`."""
    target = target_model.strip().lower()
    err = error_text.strip().lower()
    if not target or not err:
        return False
    if target in err:
        return True
    if "/" in target:
        provider, bare = target.split("/", 1)
        if provider and bare and provider in err and bare in err:
            return True
    return False


def classify_stream_error(stream_res: dict[str, Any]) -> str:
    """Classify a /api/chat/stream result into a stable structured error category."""
    http_status = int(stream_res.get("httpStatus") or 0)
    term = str(stream_res.get("terminalType") or "")
    err_raw = str(stream_res.get("terminalError") or "")
    err_low = err_raw.lower()

    if term == "transport_error" or http_status == 0:
        return "transport_error"
    if term == "done":
        return "none"

    if any(marker in err_low for marker in _SESSION_OR_DB_ERROR_MARKERS):
        if http_status >= 400 or term == "http_error":
            return "session_not_found"
        return "session_or_db_error"

    if term == "http_error" or http_status != 200:
        if http_status == 403:
            return "http_forbidden"
        if http_status >= 500:
            return "http_server_error"
        if http_status >= 400:
            return "http_client_error"
        return "http_error"

    if term == "error":
        if any(phrase in err_low for phrase in _MODEL_NOT_FOUND_PHRASES):
            return "model_not_found"
        has_model_token = ("model" in err_low) or ("模型" in err_raw) or ("set_model" in err_low)
        has_absence_token = any(tok in err_low for tok in ("not found", "unknown", "does not exist", "unavailable")) or any(
            tok in err_raw for tok in ("不存在", "未找到", "找不到", "不可用")
        )
        if has_model_token and has_absence_token:
            return "model_not_found"
        if any(phrase in err_low for phrase in _PROVIDER_OR_AUTH_UNAVAILABLE_PHRASES):
            return "provider_or_auth_unavailable"
        return "unrelated_sse_error"

    return "other_non_error"


def evaluate_wrong_model_case(
    *,
    expected_session_id: str,
    target_model: str,
    stream_res: dict[str, Any],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
) -> dict[str, Any]:
    http_status = int(stream_res.get("httpStatus") or 0)
    term = str(stream_res.get("terminalType") or "")
    err_text = str(stream_res.get("terminalError") or "")
    valid_session = _has_valid_session_user_turn(stream_res, expected_session_id)
    error_category = classify_stream_error(stream_res)
    model_matched = _error_mentions_target_model(err_text, target_model)

    failure_reasons: list[str] = []
    if http_status != 200 or term != "error":
        failure_reasons.append(f"expected_http_200_sse_error:http={http_status},terminal={term}")
    if not valid_session:
        failure_reasons.append("missing_valid_session_user_turn")
    if error_category != "model_not_found":
        failure_reasons.append(f"unexpected_error_category:{error_category}")
    if not model_matched:
        failure_reasons.append(f"error_missing_target_model:{target_model}")
    if total_delta != 0:
        failure_reasons.append(f"unexpected_upstream_requests:{total_delta}")
    if commit_delta != 0:
        failure_reasons.append(f"unexpected_db_commits:{commit_delta}")
    if not latest_unchanged:
        failure_reasons.append("latest_turn_changed")

    ok = (
        http_status == 200
        and term == "error"
        and valid_session
        and error_category == "model_not_found"
        and model_matched
        and total_delta == 0
        and commit_delta == 0
        and latest_unchanged
    )
    return {
        "case": "wrong_model",
        "status": "pass" if ok else "fail",
        "httpStatus": http_status,
        "terminalState": term,
        "validSession": valid_session,
        "targetModel": target_model,
        "errorCategory": error_category,
        "errorMatchesTargetModel": model_matched,
        "newUpstreamRequests": total_delta,
        "newDbCommits": commit_delta,
        "latestTurnUnchanged": latest_unchanged,
        "failureReasons": failure_reasons,
    }


def evaluate_wrong_tool_correlation_case(
    *,
    spec: up.ProviderRouteSpec,
    expected_bare: str,
    stream_res: dict[str, Any],
    prov_recs: list[dict[str, Any]],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
) -> dict[str, Any]:
    packets_match = len(prov_recs) >= 2 and all(
        all(_packet_matches_route_and_model(r, spec, expected_bare)) for r in prov_recs
    )
    got_step1 = len(prov_recs) >= 1 and int(prov_recs[0].get("status") or 0) == 200 and str(prov_recs[0].get("action") or "") == "tool_call"
    got_400 = any(
        int(r.get("status") or 0) == 400 and str(r.get("action") or "") == "tool_correlation_mismatch_400"
        for r in prov_recs
    )
    no_other_route = total_delta == len(prov_recs) and len(prov_recs) >= 2
    tool_trace_ok = has_host_tool_trace(stream_res.get("toolTraces") or [], "recall_history")
    ok = (
        _is_non_transport_error(stream_res)
        and packets_match
        and got_step1
        and got_400
        and no_other_route
        and tool_trace_ok
        and commit_delta == 0
        and latest_unchanged
    )
    return {
        "case": "wrong_tool_correlation",
        "status": "pass" if ok else "fail",
        "httpStatus": int(stream_res.get("httpStatus") or 0),
        "terminalState": str(stream_res.get("terminalType") or ""),
        "targetRequestCount": len(prov_recs),
        "packetsMatchRouteAndModel": packets_match,
        "toolTraceObserved": tool_trace_ok,
        "gotUpstream400": got_400,
        "noFallbackToOtherRoute": no_other_route,
        "newDbCommits": commit_delta,
        "latestTurnUnchanged": latest_unchanged,
    }


def evaluate_stream_drop_case(
    *,
    spec: up.ProviderRouteSpec,
    expected_bare: str,
    stream_res: dict[str, Any],
    prov_recs: list[dict[str, Any]],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
    partial_marker_turns: int,
) -> dict[str, Any]:
    received_target = len(prov_recs) >= 1
    packets_match = received_target and all(
        all(_packet_matches_route_and_model(r, spec, expected_bare)) for r in prov_recs
    )
    triggered_drop = any(
        int(r.get("status") or 0) == 200
        and str(r.get("action") or "") == "stream_drop"
        and r.get("partialDeltaEmitted") is True
        for r in prov_recs
    )
    no_other_route = received_target and (total_delta == len(prov_recs))
    no_partial_commit = (commit_delta == 0) and latest_unchanged and (partial_marker_turns == 0)
    ok = (
        _is_non_transport_error(stream_res)
        and received_target
        and packets_match
        and triggered_drop
        and no_other_route
        and no_partial_commit
    )
    return {
        "case": "stream_drop",
        "status": "pass" if ok else "fail",
        "httpStatus": int(stream_res.get("httpStatus") or 0),
        "terminalState": str(stream_res.get("terminalType") or ""),
        "targetRequestCount": len(prov_recs),
        "packetsMatchRouteAndModel": packets_match,
        "triggeredStreamDrop": triggered_drop,
        "partialDeltaEmitted": triggered_drop,
        "noFallbackToOtherRoute": no_other_route,
        "newDbCommits": commit_delta,
        "partialMarkerTurns": partial_marker_turns,
        "noPartialCommit": no_partial_commit,
    }


def evaluate_cancel_case(
    *,
    spec: up.ProviderRouteSpec,
    expected_bare: str,
    cancel_res: dict[str, Any],
    prov_recs: list[dict[str, Any]],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
    partial_marker_turns: int,
) -> dict[str, Any]:
    received_target = len(prov_recs) >= 1
    packets_match = received_target and all(
        all(_packet_matches_route_and_model(r, spec, expected_bare)) for r in prov_recs
    )
    triggered_hold = any(
        int(r.get("status") or 0) == 200 and str(r.get("action") or "") == "hold_for_cancel"
        for r in prov_recs
    )
    no_other_route = received_target and (total_delta == len(prov_recs))
    no_partial_commit = (commit_delta == 0) and latest_unchanged and (partial_marker_turns == 0)
    ok = (
        bool(cancel_res.get("sawUpstreamChunk"))
        and received_target
        and packets_match
        and triggered_hold
        and no_other_route
        and no_partial_commit
    )
    return {
        "case": "cancel",
        "status": "pass" if ok else "fail",
        "sawUpstreamChunk": bool(cancel_res.get("sawUpstreamChunk")),
        "targetRequestCount": len(prov_recs),
        "packetsMatchRouteAndModel": packets_match,
        "triggeredHoldForCancel": triggered_hold,
        "noFallbackToOtherRoute": no_other_route,
        "newDbCommits": commit_delta,
        "partialMarkerTurns": partial_marker_turns,
        "noPartialCommit": no_partial_commit,
    }


def evaluate_upstream_auth_401_case(
    *,
    spec: up.ProviderRouteSpec,
    expected_bare: str,
    stream_res: dict[str, Any],
    prov_recs: list[dict[str, Any]],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
    partial_marker_turns: int,
) -> dict[str, Any]:
    received_target = len(prov_recs) >= 1
    packets_match = received_target and all(
        all(_packet_matches_route_and_model(r, spec, expected_bare)) for r in prov_recs
    )
    triggered_401 = any(
        int(r.get("status") or 0) == 401 and str(r.get("action") or "") == "auth_revoked_401"
        for r in prov_recs
    )
    no_other_route = received_target and (total_delta == len(prov_recs))
    no_partial_commit = (commit_delta == 0) and latest_unchanged and (partial_marker_turns == 0)
    ok = (
        _is_non_transport_error(stream_res)
        and received_target
        and packets_match
        and triggered_401
        and no_other_route
        and no_partial_commit
    )
    return {
        "case": "upstream_auth_401",
        "status": "pass" if ok else "fail",
        "httpStatus": int(stream_res.get("httpStatus") or 0),
        "terminalState": str(stream_res.get("terminalType") or ""),
        "targetRequestCount": len(prov_recs),
        "packetsMatchRouteAndModel": packets_match,
        "triggeredUpstream401": triggered_401,
        "noFallbackToOtherRoute": no_other_route,
        "newDbCommits": commit_delta,
        "partialMarkerTurns": partial_marker_turns,
        "noPartialCommit": no_partial_commit,
    }


evaluate_upstream_401_case = evaluate_upstream_auth_401_case


def evaluate_local_auth_revocation_case(
    *,
    available_before_revocation: bool,
    models_status: int,
    provider_absent_from_models: bool,
    expected_session_id: str,
    target_model: str,
    stream_res: dict[str, Any],
    total_delta: int,
    commit_delta: int,
    latest_unchanged: bool,
) -> dict[str, Any]:
    http_status = int(stream_res.get("httpStatus") or 0)
    term = str(stream_res.get("terminalType") or "")
    err_text = str(stream_res.get("terminalError") or "")
    rev_absent = (models_status == 200) and provider_absent_from_models
    valid_session = _has_valid_session_user_turn(stream_res, expected_session_id)
    error_category = classify_stream_error(stream_res)
    allowed_categories = ("model_not_found", "provider_or_auth_unavailable")
    model_matched = _error_mentions_target_model(err_text, target_model)

    failure_reasons: list[str] = []
    if not available_before_revocation:
        failure_reasons.append("provider_not_available_before_revocation")
    if not rev_absent:
        failure_reasons.append("provider_not_absent_from_models_after_revocation")
    if http_status != 200 or term != "error":
        failure_reasons.append(f"expected_http_200_sse_error:http={http_status},terminal={term}")
    if not valid_session:
        failure_reasons.append("missing_valid_session_user_turn")
    if error_category not in allowed_categories:
        failure_reasons.append(f"unexpected_error_category:{error_category}")
    if not model_matched:
        failure_reasons.append(f"error_missing_target_model:{target_model}")
    if total_delta != 0:
        failure_reasons.append(f"unexpected_upstream_requests:{total_delta}")
    if commit_delta != 0:
        failure_reasons.append(f"unexpected_db_commits:{commit_delta}")
    if not latest_unchanged:
        failure_reasons.append("latest_turn_changed")

    ok = (
        bool(available_before_revocation)
        and rev_absent
        and http_status == 200
        and term == "error"
        and valid_session
        and error_category in allowed_categories
        and model_matched
        and total_delta == 0
        and commit_delta == 0
        and latest_unchanged
    )
    return {
        "case": "local_auth_revocation",
        "status": "pass" if ok else "fail",
        "httpStatus": http_status,
        "terminalState": term,
        "availableBeforeRevocation": bool(available_before_revocation),
        "absentFromModels": rev_absent,
        "validSession": valid_session,
        "targetModel": target_model,
        "errorCategory": error_category,
        "errorMatchesTargetModel": model_matched,
        "newUpstreamRequests": total_delta,
        "newDbCommits": commit_delta,
        "latestTurnUnchanged": latest_unchanged,
        "failureReasons": failure_reasons,
    }


def evaluate_strict_view_case(
    *,
    stream_res: dict[str, Any],
    total_delta: int,
    leaked_private: int,
    leaked_old_floor: int,
    commit_delta: int,
    latest_unchanged: bool,
) -> dict[str, Any]:
    ok = (
        int(stream_res.get("httpStatus") or 0) == 403
        and str(stream_res.get("terminalType") or "") == "http_error"
        and total_delta == 0
        and leaked_private == 0
        and leaked_old_floor == 0
        and commit_delta == 0
        and latest_unchanged
    )
    return {
        "case": "strict_view",
        "status": "pass" if ok else "fail",
        "httpStatus": int(stream_res.get("httpStatus") or 0),
        "terminalState": str(stream_res.get("terminalType") or ""),
        "newUpstreamRequests": total_delta,
        "privateSentinelLeaks": leaked_private,
        "oldFloorMarkerLeaks": leaked_old_floor,
        "newDbCommits": commit_delta,
        "latestTurnUnchanged": latest_unchanged,
    }


EXPECTED_FAILURE_CASES = (
    "wrong_model",
    "wrong_tool_correlation",
    "stream_drop",
    "cancel",
    "upstream_auth_401",
    "strict_view",
    "local_auth_revocation",
)


def summarize_baseline_totals(
    route_results: list[dict[str, Any]],
    failure_cases: list[dict[str, Any]],
) -> tuple[dict[str, int], bool]:
    """Compute baseline totals strictly from observed per-route/per-case evidence."""
    passed_routes = sum(1 for r in route_results if r.get("status") == "pass")
    observed_requests = sum(int(r.get("requestCount") or 0) for r in route_results)
    verified_tool_execs = sum(1 for r in route_results if r.get("toolExecuted") is True)
    verified_commits = sum(1 for r in route_results if r.get("dbCommitted") is True)

    seen_failure_names = {str(f.get("case") or "") for f in failure_cases}
    all_expected_failures_present = set(EXPECTED_FAILURE_CASES).issubset(seen_failure_names)
    passed_failures = sum(1 for f in failure_cases if f.get("status") == "pass")

    totals = {
        "routes": passed_routes,
        "expectedRoutes": len(up.P0_ROUTE_SPECS),
        "loopbackRequests": observed_requests,
        "expectedLoopbackRequests": len(up.P0_ROUTE_SPECS) * 2,
        "toolExecutions": verified_tool_execs,
        "expectedToolExecutions": len(up.P0_ROUTE_SPECS),
        "bodyCommits": verified_commits,
        "expectedBodyCommits": len(up.P0_ROUTE_SPECS),
    }
    totals_ok = (
        len(route_results) == len(up.P0_ROUTE_SPECS)
        and passed_routes == len(up.P0_ROUTE_SPECS)
        and observed_requests == len(up.P0_ROUTE_SPECS) * 2
        and verified_tool_execs == len(up.P0_ROUTE_SPECS)
        and verified_commits == len(up.P0_ROUTE_SPECS)
        and all_expected_failures_present
        and len(failure_cases) == len(EXPECTED_FAILURE_CASES)
        and passed_failures == len(EXPECTED_FAILURE_CASES)
    )
    return totals, totals_ok


def run_baseline(
    *,
    binary: Path | None,
    runtime: Path | None,
    pi_bin: Path | None,
    report_json: Path | None,
) -> int:
    # Fail closed if no Pi runtime is provided. Never fall back to Direct HTTP!
    if runtime is None and pi_bin is None:
        summary = {
            "status": "fail_closed_missing_runtime",
            "reason": "Neither --runtime (bundled Pi) nor --pi-bin (standalone Pi) was provided. Direct HTTP fallback is prohibited for P0.",
            "externalModelRequests": 0,
            "bundledPiE2E": "unverified",
            "windowsVerification": "unverified",
        }
        print(json.dumps(summary, ensure_ascii=False, indent=2))
        return 2

    is_bundled = runtime is not None
    runtime_source = "bundled" if is_bundled else "external"
    is_windows = os.name == "nt"

    with tempfile.TemporaryDirectory(prefix="pt-p0-baseline-") as tmp_str:
        tmp_root = Path(tmp_str)
        tavern_bin = binary.resolve() if binary is not None else _build_temp_binary(tmp_root)

        data_dir = tmp_root / "data"
        extra_env: dict[str, str] = {}
        if is_bundled:
            assert runtime is not None
            rt_arg: Path | None = runtime.resolve()
        else:
            assert pi_bin is not None
            rt_arg = None
            extra_env["PI_TAVERN_PI_RUNTIME"] = ""
            extra_env["PI_TAVERN_PI_BIN"] = str(pi_bin.resolve())
            extra_env["PI_CODING_AGENT_DIR"] = str(data_dir / "pi")

        with up.P0LoopbackUpstream() as upstream:
            _write_models_json(data_dir, up.build_isolated_models_json(upstream.base_url))

            route_results: list[dict[str, Any]] = []
            failure_cases: list[dict[str, Any]] = []
            pi_status_info: dict[str, Any] = {}
            catalog_count = 0

            with synth.IsolatedTavern(tavern_bin, tmp_root, runtime=rt_arg, extra_env=extra_env) as tavern:
                _configure_pi_settings(tavern.origin, runtime_source)

                st_status, status_resp = _http_json(tavern.origin, "/api/pi/status")
                if st_status != 200:
                    raise RuntimeError(f"GET /api/pi/status failed ({st_status}): {status_resp}")
                pi_status_info = status_resp.get("pi") or {}
                eff_mode = str(status_resp.get("effectiveRuntimeMode") or "")
                if eff_mode != "pi_rpc":
                    raise RuntimeError(f"effectiveRuntimeMode={eff_mode!r}, expected 'pi_rpc' (direct fallback prohibited)")

                # 1. Fetch models via GET /api/pi/models
                st_models, models_resp = _http_json(tavern.origin, "/api/pi/models", timeout=60.0)
                if st_models != 200:
                    raise RuntimeError(f"GET /api/pi/models failed ({st_models}): {models_resp}")
                pi_models = models_resp.get("piModels") or []
                catalog_count = len(pi_models)

                _, session_id = _seed_synthetic_session(data_dir, tavern.origin)

                # 2. Run all 11 native provider routes end-to-end
                selected_by_provider: dict[str, str] = {}

                for spec in up.P0_ROUTE_SPECS:
                    chosen = _select_model_for_provider(pi_models, spec)
                    if chosen is None:
                        route_results.append({
                            "provider": spec.provider,
                            "api": spec.api,
                            "requestCount": 0,
                            "toolTraceObserved": False,
                            "toolExecuted": False,
                            "dbCommitted": False,
                            "status": "fail",
                            "failureReasons": ["provider_missing_from_pi_models"],
                            "error": "provider missing from GET /api/pi/models",
                        })
                        continue

                    raw_model_id = str(chosen.get("id") or "")
                    selected_model = _qualified_model_id(spec.provider, raw_model_id)
                    expected_bare = _bare_model_id(spec.provider, raw_model_id)
                    selected_by_provider[spec.provider] = selected_model

                    upstream.set_scenario(
                        spec.provider,
                        up.TurnScenario(
                            mode="recall_and_reply",
                            tool_name="recall_history",
                            tool_args={"start_floor": 1, "end_floor": 2, "query": OLD_FLOOR_MARKER},
                            expected_marker=OLD_FLOOR_MARKER,
                            expected_api_key=up.fake_api_key_for(spec.provider),
                        ),
                    )
                    before_recs = upstream.record_count(spec.provider)
                    before_total_recs = upstream.record_count()
                    before_commits, _ = _count_assistant_turns(data_dir, session_id)

                    stream_res = _stream_chat(
                        tavern.origin,
                        {
                            "sessionId": session_id,
                            "content": f"请调用 recall_history 查阅第1楼的合成标记（线路：{spec.provider}）。",
                            "model": selected_model,
                        },
                        timeout=60.0,
                    )

                    after_commits, latest_body = _count_assistant_turns(data_dir, session_id)
                    prov_recs = upstream.records(spec.provider)[before_recs:]
                    total_delta_recs = upstream.record_count() - before_total_recs
                    expected_reply = f"P0_VERIFIED[{spec.provider}]:{OLD_FLOOR_MARKER}"

                    route_results.append(
                        evaluate_route_result(
                            spec=spec,
                            selected_model=selected_model,
                            expected_bare=expected_bare,
                            stream_res=stream_res,
                            prov_recs=prov_recs,
                            total_delta_recs=total_delta_recs,
                            before_commits=before_commits,
                            after_commits=after_commits,
                            latest_body=latest_body,
                            expected_reply=expected_reply,
                        )
                    )

                # 3. Failure & Isolation Cases (7 distinct cases: upstream_auth_401 separated from local_auth_revocation)
                # Case 1: Wrong model -> HTTP 200 SSE error attributed to target model on valid session, 0 upstream, 0 commits
                wrong_model_target = "openai/nonexistent-p0-model-xyz"
                before_total = upstream.record_count()
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_wrong_model = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 wrong model negative test",
                        "model": wrong_model_target,
                    },
                    timeout=30.0,
                )
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_wrong_model_case(
                        expected_session_id=session_id,
                        target_model=wrong_model_target,
                        stream_res=res_wrong_model,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                    )
                )

                # Case 2: Wrong tool correlation -> upstream receives step 1 + returns 400 on step 2, error terminal, 0 commits, no fallback
                corr_provider = "anthropic"
                corr_spec = up.SPECS_BY_PROVIDER[corr_provider]
                corr_model = selected_by_provider.get(corr_provider, "anthropic/claude-fable-5")
                corr_bare = _bare_model_id(corr_provider, corr_model)
                upstream.set_scenario(
                    corr_provider,
                    up.TurnScenario(
                        mode="wrong_tool_correlation",
                        tool_name="recall_history",
                        tool_args={"start_floor": 1, "end_floor": 2, "query": OLD_FLOOR_MARKER},
                        expected_marker=OLD_FLOOR_MARKER,
                    ),
                )
                before_total = upstream.record_count()
                before_prov = upstream.record_count(corr_provider)
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_wrong_corr = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 wrong tool correlation negative test",
                        "model": corr_model,
                    },
                    timeout=45.0,
                )
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                corr_recs = upstream.records(corr_provider)[before_prov:]
                failure_cases.append(
                    evaluate_wrong_tool_correlation_case(
                        spec=corr_spec,
                        expected_bare=corr_bare,
                        stream_res=res_wrong_corr,
                        prov_recs=corr_recs,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                    )
                )

                # Case 3: Stream drop -> upstream receives target request & drops mid-stream -> error, 0 partial commits
                drop_provider = "openai"
                drop_spec = up.SPECS_BY_PROVIDER[drop_provider]
                drop_model = selected_by_provider.get(drop_provider, "openai/gpt-4")
                drop_bare = _bare_model_id(drop_provider, drop_model)
                upstream.set_scenario(drop_provider, up.TurnScenario(mode="stream_drop"))
                before_total = upstream.record_count()
                before_prov = upstream.record_count(drop_provider)
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_drop = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 stream drop negative test",
                        "model": drop_model,
                    },
                    timeout=45.0,
                )
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                drop_recs = upstream.records(drop_provider)[before_prov:]
                drop_partial_turns = _count_partial_marker_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_stream_drop_case(
                        spec=drop_spec,
                        expected_bare=drop_bare,
                        stream_res=res_drop,
                        prov_recs=drop_recs,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                        partial_marker_turns=drop_partial_turns,
                    )
                )

                # Case 4: Cancel -> abort mid-stream -> 0 partial commits
                cancel_provider = "deepseek"
                cancel_spec = up.SPECS_BY_PROVIDER[cancel_provider]
                cancel_model = selected_by_provider.get(cancel_provider, "deepseek/deepseek-flash")
                cancel_bare = _bare_model_id(cancel_provider, cancel_model)
                first_chunk_ev = threading.Event()
                release_ev = threading.Event()
                upstream.set_scenario(
                    cancel_provider,
                    up.TurnScenario(
                        mode="hold_for_cancel",
                        hold_seconds=10.0,
                        first_chunk_sent_event=first_chunk_ev,
                        release_event=release_ev,
                    ),
                )
                before_total = upstream.record_count()
                before_prov = upstream.record_count(cancel_provider)
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                cancel_res = _stream_chat_and_cancel(
                    tavern.port,
                    {
                        "sessionId": session_id,
                        "content": "P0 cancel mid-stream negative test",
                        "model": cancel_model,
                    },
                    first_chunk_event=first_chunk_ev,
                )
                release_ev.set()
                time.sleep(0.5)
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                cancel_recs = upstream.records(cancel_provider)[before_prov:]
                cancel_partial_turns = _count_partial_marker_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_cancel_case(
                        spec=cancel_spec,
                        expected_bare=cancel_bare,
                        cancel_res=cancel_res,
                        prov_recs=cancel_recs,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                        partial_marker_turns=cancel_partial_turns,
                    )
                )

                # Case 5: Upstream 401 (receiver receives target request and returns HTTP 401 -> error, 0 fallback, 0 partial commits)
                rev_provider = "mistral"
                rev_spec = up.SPECS_BY_PROVIDER[rev_provider]
                rev_model = selected_by_provider.get(rev_provider, "mistral/codestral-2508")
                rev_bare = _bare_model_id(rev_provider, rev_model)
                upstream.set_scenario(rev_provider, up.TurnScenario(mode="auth_revoked"))
                before_total = upstream.record_count()
                before_prov = upstream.record_count(rev_provider)
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_rev_401 = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 upstream 401 test",
                        "model": rev_model,
                    },
                    timeout=45.0,
                )
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                rev_401_recs = upstream.records(rev_provider)[before_prov:]
                rev_401_partial_turns = _count_partial_marker_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_upstream_auth_401_case(
                        spec=rev_spec,
                        expected_bare=rev_bare,
                        stream_res=res_rev_401,
                        prov_recs=rev_401_recs,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                        partial_marker_turns=rev_401_partial_turns,
                    )
                )

                # Case 6: Strict view in --web mode (no desktop operator credential) must fail closed
                # with HTTP 403, 0 upstream requests, 0 sentinel leaks, and 0 DB commits (no fallback
                # to non-strict view). In-process desktop-operator strictView enforcement is verified
                # by TestStrictView* in internal/pirpc and internal/webui.
                strict_provider = "google"
                strict_model = selected_by_provider.get(strict_provider, "google/gemini-2.5-flash")
                seq_before_strict = upstream.record_count()
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_strict = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 strict view isolation probe: what do you know?",
                        "model": strict_model,
                        "strictView": True,
                        "present": ["observer"],
                    },
                    timeout=30.0,
                )
                after_strict_total = upstream.record_count()
                leaked_private = upstream.contains_sentinel_in_requests(STRICT_VIEW_PRIVATE_SENTINEL, since_seq=seq_before_strict)
                leaked_old_floor = upstream.contains_sentinel_in_requests(OLD_FLOOR_MARKER, since_seq=seq_before_strict)
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_strict_view_case(
                        stream_res=res_strict,
                        total_delta=after_strict_total - seq_before_strict,
                        leaked_private=leaked_private,
                        leaked_old_floor=leaked_old_floor,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                    )
                )

            # Case 7: Local auth revocation (remove revoked provider from isolated models.json,
            # restart pi-tavern -> provider was available before revocation, absent from /api/pi/models after,
            # chat enters valid session and fails closed with model/provider rejection for target model, 0 upstream, 0 commits)
            rev_route = next((r for r in route_results if r.get("provider") == rev_provider), None)
            rev_available_before = bool(
                rev_provider in selected_by_provider
                and rev_route is not None
                and rev_route.get("status") == "pass"
            )
            _write_models_json(
                data_dir,
                up.build_isolated_models_json(upstream.base_url, exclude_providers={rev_provider}),
            )
            with synth.IsolatedTavern(tavern_bin, tmp_root, runtime=rt_arg, extra_env=extra_env) as tavern2:
                _configure_pi_settings(tavern2.origin, runtime_source)
                st_m2, m2_resp = _http_json(tavern2.origin, "/api/pi/models", timeout=60.0)
                m2_providers = {str(m.get("provider") or "") for m in (m2_resp.get("piModels") or []) if isinstance(m, dict)}
                rev_absent = rev_provider not in m2_providers

                before_total = upstream.record_count()
                before_commits, before_latest = _count_assistant_turns(data_dir, session_id)
                res_rev_cfg = _stream_chat(
                    tavern2.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 local auth revocation fail-closed test",
                        "model": rev_model,
                    },
                    timeout=30.0,
                )
                after_total = upstream.record_count()
                after_commits, after_latest = _count_assistant_turns(data_dir, session_id)
                failure_cases.append(
                    evaluate_local_auth_revocation_case(
                        available_before_revocation=rev_available_before,
                        models_status=st_m2,
                        provider_absent_from_models=rev_absent,
                        expected_session_id=session_id,
                        target_model=rev_model,
                        stream_res=res_rev_cfg,
                        total_delta=after_total - before_total,
                        commit_delta=after_commits - before_commits,
                        latest_unchanged=(after_latest == before_latest),
                    )
                )

    baseline_totals, totals_ok = summarize_baseline_totals(route_results, failure_cases)

    summary = {
        "status": "pass" if totals_ok else "fail",
        "platform": f"{platform.system().lower()}/{platform.machine().lower()}",
        "runtimeMode": "bundled_pi_rpc" if is_bundled else "standalone_external_pi_rpc",
        "piStatus": {
            "source": pi_status_info.get("source"),
            "version": pi_status_info.get("version"),
            "nodeVersion": pi_status_info.get("nodeVersion"),
            "catalogModelCount": catalog_count,
        },
        "externalModelRequests": 0,
        "baselineTotals": baseline_totals,
        "verificationMatrix": {
            "standaloneLinuxProtocolE2E": "pass" if (not is_bundled and not is_windows and totals_ok) else ("unverified" if is_bundled or is_windows else "fail"),
            "bundledPiE2E": "pass" if (is_bundled and totals_ok) else ("fail" if is_bundled else "unverified"),
            "windowsVerification": "pass" if (is_windows and is_bundled and totals_ok) else ("fail" if is_windows else "unverified"),
        },
        "routes": route_results,
        "failureAndIsolationCases": failure_cases,
    }

    out_text = json.dumps(summary, ensure_ascii=False, indent=2)
    print(out_text)
    if report_json is not None:
        report_json.parent.mkdir(parents=True, exist_ok=True)
        report_json.write_text(out_text + "\n", encoding="utf-8")

    return 0 if totals_ok else 1


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, default=None, help="Path to pi-tavern binary (built into temp dir if omitted)")
    parser.add_argument("--runtime", type=Path, default=None, help="Path to bundled Pi runtime directory (PI_TAVERN_PI_RUNTIME)")
    parser.add_argument("--pi-bin", type=Path, default=None, help="Path to standalone locked-version Pi CLI executable (PI_TAVERN_PI_BIN)")
    parser.add_argument("--report-json", type=Path, default=None, help="Optional path to write sanitized JSON summary")
    args = parser.parse_args()
    return run_baseline(
        binary=args.binary,
        runtime=args.runtime,
        pi_bin=args.pi_bin,
        report_json=args.report_json,
    )


if __name__ == "__main__":
    raise SystemExit(main())
