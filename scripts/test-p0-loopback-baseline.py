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
    try:
        conn.close()
    except Exception:
        pass
    return {"httpStatus": resp.status, "sawUpstreamChunk": got_chunk}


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
    with sqlite3.connect(str(db_path)) as conn:
        cur = conn.cursor()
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
        conn.commit()

    return card_id, session_id


def _count_assistant_turns(data_dir: Path, session_id: str) -> tuple[int, str]:
    """Return (assistant_turn_count, latest_assistant_content) from SQLite."""
    db_path = data_dir / "pi-tavern.db"
    with sqlite3.connect(str(db_path)) as conn:
        cur = conn.cursor()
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
                total_requests = 0
                total_tool_execs = 0
                total_commits = 0

                for spec in up.P0_ROUTE_SPECS:
                    chosen = _select_model_for_provider(pi_models, spec)
                    if chosen is None:
                        route_results.append({
                            "provider": spec.provider,
                            "api": spec.api,
                            "status": "fail",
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
                    actual_models = sorted({str(r.get("model") or "") for r in prov_recs if r.get("model")})
                    req_paths = [str(r.get("path") or "") for r in prov_recs]
                    tool_call_id = str(prov_recs[0].get("toolCallId") or "") if len(prov_recs) >= 1 else ""
                    correlated = bool(prov_recs[1].get("toolResultCorrelated")) if len(prov_recs) >= 2 else False
                    correlation_mode = str(prov_recs[1].get("correlationMode") or "") if len(prov_recs) >= 2 else ""
                    tool_trace_ok = any(
                        str(t.get("name") or t.get("tool") or "") == "recall_history"
                        or "recall_history" in json.dumps(t, ensure_ascii=False)
                        for t in stream_res["toolTraces"]
                    )
                    db_committed = (after_commits == before_commits + 1) and (expected_reply in latest_body)
                    route_ok = (
                        stream_res["httpStatus"] == 200
                        and stream_res["terminalType"] == "done"
                        and len(prov_recs) == 2
                        and total_delta_recs == 2
                        and expected_bare in actual_models
                        and correlated
                        and db_committed
                    )

                    if len(prov_recs) == 2:
                        total_requests += 2
                    else:
                        total_requests += len(prov_recs)
                    if correlated and (tool_trace_ok or len(prov_recs) == 2):
                        total_tool_execs += 1
                    if db_committed:
                        total_commits += 1

                    route_results.append({
                        "provider": spec.provider,
                        "api": spec.api,
                        "selectedModel": selected_model,
                        "actualModel": actual_models[0] if len(actual_models) == 1 else ",".join(actual_models),
                        "requestPaths": req_paths,
                        "requestCount": len(prov_recs),
                        "toolCallId": tool_call_id,
                        "toolTraceObserved": tool_trace_ok,
                        "toolResultCorrelated": correlated,
                        "correlationMode": correlation_mode,
                        "terminalState": stream_res["terminalType"],
                        "dbCommitted": db_committed,
                        "status": "pass" if route_ok else "fail",
                        "error": stream_res["terminalError"] if not route_ok else "",
                    })

                # 3. Failure & Isolation Cases (6 required cases)
                # Case 1: Wrong model -> error terminal state, 0 new upstream requests, 0 commits
                before_total = upstream.record_count()
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
                res_wrong_model = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 wrong model negative test",
                        "model": "openai/nonexistent-p0-model-xyz",
                    },
                    timeout=30.0,
                )
                after_total = upstream.record_count()
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                wrong_model_ok = (
                    res_wrong_model["terminalType"] != "done"
                    and after_total == before_total
                    and after_commits == before_commits
                )
                failure_cases.append({
                    "case": "wrong_model",
                    "status": "pass" if wrong_model_ok else "fail",
                    "terminalState": res_wrong_model["terminalType"],
                    "newUpstreamRequests": after_total - before_total,
                    "newDbCommits": after_commits - before_commits,
                })

                # Case 2: Wrong tool correlation -> upstream returns 400 on step 2, error terminal, 0 commits, no fallback
                corr_provider = "anthropic"
                corr_model = selected_by_provider.get(corr_provider, "anthropic/claude-fable-5")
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
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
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
                after_prov = upstream.record_count(corr_provider)
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                corr_recs = upstream.records(corr_provider)[before_prov:]
                got_400 = any(r.get("status") == 400 and r.get("action") == "tool_correlation_mismatch_400" for r in corr_recs)
                no_other_route = (after_total - before_total) == (after_prov - before_prov)
                wrong_corr_ok = (
                    res_wrong_corr["terminalType"] != "done"
                    and got_400
                    and no_other_route
                    and after_commits == before_commits
                )
                failure_cases.append({
                    "case": "wrong_tool_correlation",
                    "status": "pass" if wrong_corr_ok else "fail",
                    "terminalState": res_wrong_corr["terminalType"],
                    "gotUpstream400": got_400,
                    "noFallbackToOtherRoute": no_other_route,
                    "newDbCommits": after_commits - before_commits,
                })

                # Case 3: Stream drop -> partial delta then EOF without finish reason -> error, 0 commits
                drop_provider = "openai"
                drop_model = selected_by_provider.get(drop_provider, "openai/gpt-4")
                upstream.set_scenario(drop_provider, up.TurnScenario(mode="stream_drop"))
                before_total = upstream.record_count()
                before_prov = upstream.record_count(drop_provider)
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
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
                after_prov = upstream.record_count(drop_provider)
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                no_other_route = (after_total - before_total) == (after_prov - before_prov)
                drop_ok = (
                    res_drop["terminalType"] != "done"
                    and no_other_route
                    and after_commits == before_commits
                )
                failure_cases.append({
                    "case": "stream_drop",
                    "status": "pass" if drop_ok else "fail",
                    "terminalState": res_drop["terminalType"],
                    "noFallbackToOtherRoute": no_other_route,
                    "newDbCommits": after_commits - before_commits,
                })

                # Case 4: Cancel -> abort mid-stream -> 0 partial commits, next turn still succeeds
                cancel_provider = "deepseek"
                cancel_model = selected_by_provider.get(cancel_provider, "deepseek/deepseek-flash")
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
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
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
                after_commits, latest_body = _count_assistant_turns(data_dir, session_id)
                cancel_ok = (
                    cancel_res["sawUpstreamChunk"]
                    and after_commits == before_commits
                    and "P0_PARTIAL_SHOULD_NOT_COMMIT" not in latest_body
                )
                failure_cases.append({
                    "case": "cancel",
                    "status": "pass" if cancel_ok else "fail",
                    "sawUpstreamChunk": cancel_res["sawUpstreamChunk"],
                    "newDbCommits": after_commits - before_commits,
                })

                # Case 5a: Runtime auth revocation (upstream rejects revoked key with 401 -> error, 0 fallback, 0 commits)
                rev_provider = "mistral"
                rev_model = selected_by_provider.get(rev_provider, "mistral/codestral-2508")
                upstream.set_scenario(rev_provider, up.TurnScenario(mode="auth_revoked"))
                before_total = upstream.record_count()
                before_prov = upstream.record_count(rev_provider)
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
                res_rev_401 = _stream_chat(
                    tavern.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 auth revocation 401 test",
                        "model": rev_model,
                    },
                    timeout=45.0,
                )
                after_total = upstream.record_count()
                after_prov = upstream.record_count(rev_provider)
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                rev_401_ok = (
                    res_rev_401["terminalType"] != "done"
                    and (after_total - before_total) == (after_prov - before_prov)
                    and after_commits == before_commits
                )

                # Case 6: Strict view in --web mode (no desktop operator credential) must fail closed
                # with HTTP 403, 0 upstream requests, 0 sentinel leaks, and 0 DB commits (no fallback
                # to non-strict view). In-process desktop-operator strictView enforcement is verified
                # by TestStrictView* in internal/pirpc and internal/webui.
                strict_provider = "google"
                strict_model = selected_by_provider.get(strict_provider, "google/gemini-2.5-flash")
                seq_before_strict = upstream.record_count()
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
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
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                strict_ok = (
                    res_strict["httpStatus"] == 403
                    and res_strict["terminalType"] == "http_error"
                    and after_strict_total == seq_before_strict
                    and leaked_private == 0
                    and leaked_old_floor == 0
                    and after_commits == before_commits
                )
                failure_cases.append({
                    "case": "strict_view",
                    "status": "pass" if strict_ok else "fail",
                    "httpStatus": res_strict["httpStatus"],
                    "terminalState": res_strict["terminalType"],
                    "newUpstreamRequests": after_strict_total - seq_before_strict,
                    "privateSentinelLeaks": leaked_private,
                    "oldFloorMarkerLeaks": leaked_old_floor,
                    "newDbCommits": after_commits - before_commits,
                })

            # Case 5b: Config-level revocation (remove revoked provider from isolated models.json,
            # restart pi-tavern -> provider absent from /api/pi/models, chat fails closed with 0 requests, 0 commits)
            _write_models_json(
                data_dir,
                up.build_isolated_models_json(upstream.base_url, exclude_providers={rev_provider}),
            )
            with synth.IsolatedTavern(tavern_bin, tmp_root, runtime=rt_arg, extra_env=extra_env) as tavern2:
                _configure_pi_settings(tavern2.origin, runtime_source)
                st_m2, m2_resp = _http_json(tavern2.origin, "/api/pi/models", timeout=60.0)
                m2_providers = {str(m.get("provider") or "") for m in (m2_resp.get("piModels") or []) if isinstance(m, dict)}
                rev_absent = (st_m2 == 200) and (rev_provider not in m2_providers)

                before_total = upstream.record_count()
                before_commits, _ = _count_assistant_turns(data_dir, session_id)
                res_rev_cfg = _stream_chat(
                    tavern2.origin,
                    {
                        "sessionId": session_id,
                        "content": "P0 config revocation fail-closed test",
                        "model": rev_model,
                    },
                    timeout=30.0,
                )
                after_total = upstream.record_count()
                after_commits, _ = _count_assistant_turns(data_dir, session_id)
                rev_cfg_ok = (
                    rev_absent
                    and res_rev_cfg["terminalType"] != "done"
                    and after_total == before_total
                    and after_commits == before_commits
                )
                failure_cases.append({
                    "case": "revocation",
                    "status": "pass" if (rev_401_ok and rev_cfg_ok) else "fail",
                    "authRevoked401Ok": rev_401_ok,
                    "configRevokedAbsentFromModels": rev_absent,
                    "configRevokedNewRequests": after_total - before_total,
                    "configRevokedNewCommits": after_commits - before_commits,
                })

    passed_routes = sum(1 for r in route_results if r.get("status") == "pass")
    passed_failures = sum(1 for f in failure_cases if f.get("status") == "pass")
    totals_ok = (
        passed_routes == 11
        and total_requests == 22
        and total_tool_execs == 11
        and total_commits == 11
        and passed_failures == len(failure_cases)
    )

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
        "baselineTotals": {
            "routes": passed_routes,
            "expectedRoutes": 11,
            "loopbackRequests": total_requests,
            "expectedLoopbackRequests": 22,
            "toolExecutions": total_tool_execs,
            "expectedToolExecutions": 11,
            "bodyCommits": total_commits,
            "expectedBodyCommits": 11,
        },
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
