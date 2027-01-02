#!/usr/bin/env python3
"""Automated test suite for W9-6 Gated Recall Pilot & Five Paired Scenarios.

Covers (strictly 0 external model requests, $0 cost, local loopback only):
1. Offline preflight default (no args => 0 network requests, blockers listed).
2. Red-before-green negative controls via local receiver (0 outbound on missing auth,
   plan tamper, unknown price, forged config, redirect, stream disconnect, revocation,
   and cancellation).
3. Cross-process & boundary tests:
   - 2 independent pi-tavern processes sharing a 2-packet cap (proc2 sends 0).
   - Concurrency race for last slot allows strictly 1 winner.
   - Packet #5 (per-question cap 4) and packet #61 (batch cap 60) blocked pre-send.
   - USD-exhausted with HTTP attempts remaining blocked pre-send.
   - Clean shutdown and no double-settlement.
4. 4-trajectory loopback rehearsal on the SAME question (Q2):
   (1) no-lookup, (2) redirected lookup, (3) found-but-wrong-answer,
   (4) guessed-without-evidence.
5. Full 5-question x 3-group (15-turn) loopback rehearsal + offline controls
   (Q1 byte-exact C==D, Q3 clue-removed, Q4 no-reschedule branch, Q5 informed
   positive control) + 2-artifact sanitization checks.
"""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
import copy
import datetime
import http.server
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
FIXTURES_DIR = HERE / "fixtures"
for p in (str(HERE), str(FIXTURES_DIR)):
    if p not in sys.path:
        sys.path.insert(0, p)

import w9_recall_synth as synth  # noqa: E402
import w9_experiment_matrix as w9mat  # noqa: E402
import w9_old_harbor_synth as harbor  # noqa: E402
import w9_pilot_meter as pmeter  # noqa: E402
import w9_gated_recall_pilot as pilot  # noqa: E402


def _assert(cond: bool, msg: str) -> None:
    if not cond:
        raise AssertionError(msg)


def _future_iso(hours: int = 2) -> str:
    return (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=hours)).isoformat()


def _past_iso(hours: int = 2) -> str:
    return (datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(hours=hours)).isoformat()


def test_offline_preflight_default() -> dict:
    proc = subprocess.run(
        [sys.executable, str(HERE / "w9_gated_recall_pilot.py")],
        cwd=str(ROOT),
        capture_output=True,
        text=True,
        check=True,
    )
    out = json.loads(proc.stdout)
    _assert(out["ok"] is True, "preflight must succeed")
    _assert(out["mode"] == "preflight", "default mode must be preflight")
    _assert(out["network_requests"] == 0, "preflight must make 0 network requests")
    plan = out["frozen_plan"]
    _assert(plan["planned_turns"] == 15, f"expected 15 turns, got {plan['planned_turns']}")
    _assert(plan["max_question_http"] == 4, "expected max_question_http=4")
    _assert(plan["max_batch_http"] == 60, "expected max_batch_http=60")
    _assert(plan["formal_statistical_conclusion"] == "inconclusive", "formal conclusion must be inconclusive")
    _assert(len(plan["blockers"]) > 0, "missing live params must be listed as blockers")
    _assert(plan["ready_for_execution"] is False, "incomplete plan must not be ready")
    return {"ok": True, "blockers_count": len(plan["blockers"])}


def test_red_before_green_negative_controls(binary: Path, tmp_root: Path) -> dict:
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    live_price = {
        "version": "live-test-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 6.0,
        "cache_read_per_million_usd": 0.5,
        "cache_write_per_million_usd": 2.5,
        "surcharge_max_usd": 0.0,
        "require_cost_bound": True,
    }
    bound = copy.deepcopy(pilot.DEFAULT_REQUEST_UPPER_BOUND)

    with pilot.RehearsalMockUpstream() as receiver:
        plan = pilot.build_pilot_frozen_plan(
            mode="live",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="live-test-model",
            protocol="openai-completions",
            endpoint=receiver.url,
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=live_price,
            upper_bound=bound,
            max_question_usd=1.0,
            max_batch_usd=10.0,
            runtime_path_kind="direct_http",
        )
        _assert(plan["ready_for_execution"], f"live plan should be ready: {plan['blockers']}")

        pricing_file = tmp_root / "live_pricing.json"
        pricing_file.write_text(
            json.dumps({"pricing_table": live_price, "request_upper_bound": bound}),
            encoding="utf-8",
        )
        key_file = tmp_root / "fake_key.txt"
        key_file.write_text("sk-fake-loopback-only-key\n", encoding="utf-8")

        def run_live_cli(auth_obj: dict | None, extra_args: list[str] | None = None) -> tuple[int, dict]:
            cmd = [
                sys.executable, str(HERE / "w9_gated_recall_pilot.py"),
                "--mode", "live",
                "--binary", str(binary),
                "--model", "live-test-model",
                "--endpoint", receiver.url,
                "--pricing-file", str(pricing_file),
                "--max-question-usd", "1.0",
                "--max-batch-usd", "10.0",
                "--api-key-file", str(key_file),
            ]
            if auth_obj is not None:
                af = tmp_root / f"auth_{secrets.token_hex(4)}.json"
                af.write_text(json.dumps(auth_obj), encoding="utf-8")
                cmd.extend(["--auth-file", str(af)])
            if extra_args:
                cmd.extend(extra_args)
            proc = subprocess.run(cmd, cwd=str(ROOT), capture_output=True, text=True)
            return proc.returncode, json.loads(proc.stdout)

        # 1. Missing auth => 0 outbound
        rc, out = run_live_cli(None)
        _assert(rc != 0 and out["outbound_requests"] == 0, f"missing auth must fail closed: {out}")
        _assert("missing_live_authorization" in out["errors"], f"expected missing_live_authorization: {out}")

        valid_auth = {
            "one_time_auth_id": "auth-once-001",
            "maintainer": "local-reviewer",
            "plan_sha256": plan["plan_sha256"],
            "pricing_mode": pmeter.PRICING_MODE_LIVE,
            "approved_endpoint": receiver.url,
            "approved_model": "live-test-model",
            "expires_at": _future_iso(2),
            "max_batch_http": 60,
            "max_batch_usd": 10.0,
            "revoked": False,
        }

        # 2. Plan tamper => 0 outbound
        tampered_auth = dict(valid_auth, plan_sha256="0" * 64)
        rc, out = run_live_cli(tampered_auth)
        _assert(rc != 0 and out["outbound_requests"] == 0 and "plan_sha256_mismatch" in out["errors"], f"plan tamper failed: {out}")

        # 3. Unknown price => 0 outbound
        unknown_price_file = tmp_root / "unknown_price.json"
        bad_price = dict(live_price, output_per_million_usd=None)
        unknown_price_file.write_text(json.dumps({"pricing_table": bad_price, "request_upper_bound": bound}), encoding="utf-8")
        rc, out = run_live_cli(valid_auth, ["--pricing-file", str(unknown_price_file)])
        _assert(rc != 0 and out["outbound_requests"] == 0, f"unknown price must fail closed: {out}")

        # 4. Forged config: simulated pricing masquerading as live authorization => 0 outbound
        forged_auth = dict(valid_auth, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC)
        rc, out = run_live_cli(forged_auth)
        _assert(rc != 0 and out["outbound_requests"] == 0 and "simulated_pricing_cannot_authorize_live" in out["errors"], f"forged pricing failed: {out}")

        # 5. Revoked authorization => 0 outbound
        revoked_auth = dict(valid_auth, revoked=True)
        rc, out = run_live_cli(revoked_auth)
        _assert(rc != 0 and out["outbound_requests"] == 0 and "authorization_revoked" in out["errors"], f"revoked auth failed: {out}")

        # 6. Expired authorization => 0 outbound
        expired_auth = dict(valid_auth, expires_at=_past_iso(1))
        rc, out = run_live_cli(expired_auth)
        _assert(rc != 0 and out["outbound_requests"] == 0 and "authorization_expired" in out["errors"], f"expired auth failed: {out}")

        _assert(receiver.received_count == 0, f"expected 0 outbound packets to receiver across all auth/plan/price/forged controls, got {receiver.received_count}")

        # 7. Redirect, Stream Disconnect, and Cancellation controls via gateway + pi-tavern.
        eval_token = secrets.token_hex(20)
        baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "neg_base", seed=harbor.DEFAULT_PILOT_SEED)
        q1_snap = Path(baseline["snapshots"]["Q1"])
        sid = baseline["main_sid"]

        with pmeter.CrossProcessMeterServer() as meter:
            bid = "neg-controls-batch"
            meter.register_batch(
                batch_id=bid,
                pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
                max_batch_http=10,
                max_batch_usd=5.0,
            )
            budget_hdr = json.dumps({
                "batch_id": bid,
                "caps": {
                    "max_logical_steps": 4,
                    "max_question_http_attempts": 4,
                    "max_batch_http_attempts": 10,
                    "max_batch_synthetic_usd": 5.0,
                },
                "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                "bound": bound,
            })

            with pmeter.PilotUpstreamGateway(
                target_base_url=receiver.url,
                batch_id=bid,
                meter=meter,
                allowed_paths=pilot._allowed_paths_for_protocol("openai-completions"),
            ) as gw:
                extra_env = {
                    "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                    "PI_TAVERN_W9_METER_URL": meter.url,
                    "PI_TAVERN_W9_METER_TOKEN": meter.token,
                }
                # 7a. Redirect blocked (never follows 302)
                run_redir = tmp_root / "run_redir"
                shutil.copytree(q1_snap, run_redir)
                receiver.set_script([], redirect_target="http://127.0.0.1:1/never")
                with synth.IsolatedTavern(binary, run_redir, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                    })
                    res = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": "测试重定向拦截", "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                    )
                    _assert(res["has_error"] and not res["has_done"], f"redirect must fail closed: {res}")
                    gw_recs = gw.snapshot_records()
                    _assert(any("redirect_blocked" in (r.get("error") or "") for r in gw_recs), f"expected redirect_blocked in gateway: {gw_recs}")

                # 7b. Stream disconnect: 0 partial commit, reserved USD held (not refunded)
                run_disc = tmp_root / "run_disc"
                shutil.copytree(q1_snap, run_disc)
                receiver.set_script([{"type": "disconnect", "partial": "半截断开剧情..."}], redirect_target=None)
                before_snap = meter.snapshot(bid)
                assert before_snap is not None
                with synth.IsolatedTavern(binary, run_disc, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                    })
                    before_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    res = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": "测试断流不落盘", "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                    )
                    after_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    _assert(res["has_error"] and after_asst == before_asst, f"disconnect must not commit partial turn: {res}")
                after_snap = meter.snapshot(bid)
                assert after_snap is not None
                _assert(after_snap["held_unknown_usd"] > before_snap["held_unknown_usd"], f"disconnect must hold reserved USD, not refund: {after_snap}")

                # 7c. Forged X-Pi-Tavern-W9-Eval-View attempting allow_retrieval=true rejected with 0 outbound
                hits_before = receiver.received_count
                with synth.IsolatedTavern(binary, run_disc, extra_env=extra_env) as app:
                    res = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": "越权开启严格视图工具", "model": "w9-6-pilot-synth"},
                        {
                            pilot.HEADER_EVAL_TOKEN: eval_token,
                            pilot.HEADER_EVAL_GROUP: "C",
                            pilot.HEADER_EVAL_BUDGET: budget_hdr,
                            pilot.HEADER_EVAL_VIEW: json.dumps({"strict": True, "present": ["messenger"], "allow_retrieval": True}),
                        },
                    )
                    _assert(res["http_status"] == 400 and receiver.received_count == hits_before, f"allow_retrieval forged header must be rejected with 0 outbound: {res}")

                # 7d. Disallowed protocol path (/v1/responses) and /v1/models blocked fail-closed with 0 upstream hits
                hits_before_proto = receiver.received_count
                for disallowed_method, disallowed_path, payload_bytes in (
                    ("POST", "/v1/responses", b'{"model":"w9-6-pilot-synth","input":"hi"}'),
                    ("GET", "/v1/models", None),
                ):
                    req = urllib.request.Request(
                        f"{gw.url}{disallowed_path}",
                        data=payload_bytes,
                        headers={"Content-Type": "application/json"},
                        method=disallowed_method,
                    )
                    try:
                        synth.OPENER.open(req, timeout=10)
                        raise AssertionError(f"expected {disallowed_method} {disallowed_path} to be rejected by gateway")
                    except urllib.error.HTTPError as exc:
                        err_body = exc.read().decode("utf-8", errors="replace")
                        _assert(
                            exc.code == 403 and f"disallowed_path:{disallowed_path}" in err_body,
                            f"unexpected rejection for {disallowed_path}: {exc.code} {err_body}",
                        )
                _assert(
                    receiver.received_count == hits_before_proto,
                    f"disallowed protocol/models path must cause 0 upstream hits (before={hits_before_proto}, after={receiver.received_count})",
                )

                # 7e. Cancellation => 0 outbound
                hits_before_cancel = receiver.received_count
                gw.cancel()
                with synth.IsolatedTavern(binary, run_disc, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                        "magicContextEnabled": True,
                        "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                        "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                        "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                    })
                    res = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": "已取消请求", "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                    )
                    _assert(res["has_error"] and receiver.received_count == hits_before_cancel, f"cancelled gateway must send 0 outbound: {res}")

    return {"ok": True, "controls_verified": 11}


def test_cross_process_and_batch_61_boundary(binary: Path, tmp_root: Path) -> dict:
    """Verify packet #61 boundary via standalone offline driver + USD-exhausted pre-send block."""
    with pmeter.CrossProcessMeterServer() as meter:
        # 1. Packet #61 blocked pre-send on batch cap 60.
        meter.register_batch(
            batch_id="batch-60-driver",
            pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
            max_batch_http=60,
            max_batch_usd=50.0,
        )
        for i in range(60):
            code, resp = meter._handle_reserve({
                "batch_id": "batch-60-driver",
                "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
                "in_upper_tokens": 1000,
                "out_upper_tokens": 200,
                "cost_upper_usd": 0.01,
                "has_cost": True,
            })
            _assert(code == 200 and resp["ok"], f"slot {i+1}/60 failed: {resp}")
            # Settle twice -> verify idempotency & no double-settlement.
            s1, _ = meter._handle_settle({
                "batch_id": "batch-60-driver",
                "reservation_id": resp["reservation_id"],
                "has_input": True, "input_tokens": 500,
                "has_output": True, "output_tokens": 100,
                "settled_usd": 0.002, "held_usd": 0.0,
            })
            s2, _ = meter._handle_settle({
                "batch_id": "batch-60-driver",
                "reservation_id": resp["reservation_id"],
                "has_input": True, "input_tokens": 500,
                "has_output": True, "output_tokens": 100,
                "settled_usd": 0.002, "held_usd": 0.0,
            })
            _assert(s1 == 200 and s2 == 200, "settlement must succeed idempotently")
        code61, resp61 = meter._handle_reserve({
            "batch_id": "batch-60-driver",
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 1000,
            "out_upper_tokens": 200,
            "cost_upper_usd": 0.01,
            "has_cost": True,
        })
        _assert(code61 == 429 and not resp61["ok"], f"packet #61 must be blocked pre-send: {code61} {resp61}")
        snap60 = meter.snapshot("batch-60-driver")
        assert snap60 is not None
        _assert(snap60["reserved_http"] == 60 and snap60["settled_count"] == 60, f"unexpected snap60: {snap60}")
        _assert(abs(snap60["settled_usd"] - 60 * 0.002) < 1e-9, f"double-settlement detected: {snap60}")

        # 2. USD exhausted while HTTP attempts still remaining -> blocked pre-send.
        meter.register_batch(
            batch_id="batch-usd-cap",
            pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
            max_batch_http=60,
            max_batch_usd=0.05,
        )
        c1, r1 = meter._handle_reserve({
            "batch_id": "batch-usd-cap",
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 1000, "out_upper_tokens": 200,
            "cost_upper_usd": 0.04, "has_cost": True,
        })
        _assert(c1 == 200 and r1["ok"], f"first USD slot failed: {r1}")
        # Missing usage -> holds full 0.04 USD.
        meter._handle_settle({
            "batch_id": "batch-usd-cap",
            "reservation_id": r1["reservation_id"],
            "failed": True, "has_input": False, "has_output": False,
            "settled_usd": 0.0, "held_usd": 0.04,
        })
        c2, r2 = meter._handle_reserve({
            "batch_id": "batch-usd-cap",
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 1000, "out_upper_tokens": 200,
            "cost_upper_usd": 0.04, "has_cost": True,
        })
        _assert(c2 == 429 and "batch_usd_exhausted" in r2["reason"], f"USD exhausted must block pre-send: {r2}")

        # 3. Defensive unknown-cost hold when failed/has_unknown arrives with settled_usd=0 and held_usd=0.
        meter.register_batch(
            batch_id="batch-defensive-hold",
            pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
            max_batch_http=10,
            max_batch_usd=1.0,
        )
        dc1, dr1 = meter._handle_reserve({
            "batch_id": "batch-defensive-hold",
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 1000, "out_upper_tokens": 200,
            "cost_upper_usd": 0.05, "has_cost": True,
        })
        _assert(dc1 == 200 and dr1["ok"], f"defensive hold reserve 1 failed: {dr1}")
        meter._handle_settle({
            "batch_id": "batch-defensive-hold",
            "reservation_id": dr1["reservation_id"],
            "failed": True, "settled_usd": 0.0, "held_usd": 0.0,
        })
        dc2, dr2 = meter._handle_reserve({
            "batch_id": "batch-defensive-hold",
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 1000, "out_upper_tokens": 200,
            "cost_upper_usd": 0.07, "has_cost": True,
        })
        _assert(dc2 == 200 and dr2["ok"], f"defensive hold reserve 2 failed: {dr2}")
        meter._handle_settle({
            "batch_id": "batch-defensive-hold",
            "reservation_id": dr2["reservation_id"],
            "has_unknown": True, "settled_usd": 0.0, "held_usd": 0.0,
        })
        snap_def = meter.snapshot("batch-defensive-hold")
        assert snap_def is not None
        _assert(
            snap_def["pending_reserved_usd"] < 1e-9 and abs(snap_def["held_unknown_usd"] - 0.12) < 1e-9,
            f"expected defensive held_unknown_usd=0.12, got {snap_def}",
        )

    return {"ok": True, "packet_61_blocked": True, "usd_exhausted_blocked": True, "defensive_unknown_hold": True}


def test_responses_sse_and_tool_description_attribution() -> dict:
    """Verify Responses API SSE parsing and tool_descriptions_text evidence/leak attribution."""
    # 1. Responses API SSE parsing (output_text.delta, output_item.done function_call, response.completed usage).
    sse_raw = "\n".join([
        "event: response.output_text.delta",
        'data: {"type":"response.output_text.delta","delta":"旧港"}',
        "",
        "event: response.output_text.delta",
        'data: {"type":"response.output_text.delta","delta":"邮局"}',
        "",
        "event: response.output_item.done",
        'data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_resp_1","name":"recall_history","arguments":"{\\"query\\":\\"初遇\\"}"}}',
        "",
        "event: response.completed",
        'data: {"type":"response.completed","response":{"usage":{"input_tokens":420,"output_tokens":35,"input_tokens_details":{"cached_tokens":180}}}}',
        "",
    ])
    parsed = pilot._parse_upstream_sse_response(sse_raw)
    _assert(parsed["content"] == "旧港邮局", f"unexpected responses content: {parsed['content']!r}")
    _assert(len(parsed["tool_calls"]) == 1, f"expected 1 responses function_call, got {parsed['tool_calls']}")
    _assert(parsed["tool_calls"][0]["call_id"] == "call_resp_1", f"unexpected call_id: {parsed['tool_calls'][0]}")
    _assert(parsed["tool_calls"][0]["name"] == "recall_history", f"unexpected tool name: {parsed['tool_calls'][0]}")
    _assert(parsed["usage"]["input_tokens"] == 420 and parsed["usage"]["output_tokens"] == 35, f"unexpected usage: {parsed['usage']}")
    _assert(pilot._extract_cache_usage_field(parsed["usage"], "cache_read") == 180, "expected cached_tokens=180 from input_tokens_details")

    # 2. tool_descriptions_text evidence detection (already_in_first_packet) and forbidden leak detection.
    meter_zero = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    meter_one = {"settled_usd": 0.001, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 1}
    q_ev = {
        "question_id": "Q_TD_EV",
        "needs_lookup": True,
        "answer_key": {
            "expected_evidence_ids": ["EID-TD-001"],
            "expected_answer_terms": ["北码头灯塔"],
            "forbidden_markers": ["SECRET-TD-LEAK"],
        },
    }
    rec_ev = {
        "index": 0, "method": "POST", "path": "/v1/responses", "status": 200, "raw_req_bytes": 180,
        "request_body": {
            "input": [{"role": "user", "content": "老地方在哪？"}],
            "tools": [{"type": "function", "name": "memory_store", "description": "线索包含 EID-TD-001 北码头灯塔"}],
        },
        "raw_resp_text": sse_raw,
        "ttft_ms": 12.0, "total_ms": 25.0, "error": "",
    }
    scored_ev = pilot.score_turn_evidence(
        question=q_ev, group="B", gateway_records=[rec_ev],
        stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": "在北码头灯塔。", "tool_traces": []},
        commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=meter_zero, meter_after=meter_one, path_label="direct_http",
    )
    _assert(scored_ev["attribution"] == "already_in_first_packet", f"expected already_in_first_packet from tool description, got {scored_ev['attribution']}")
    _assert("EID-TD-001" in scored_ev["evidence_ids_first_packet"], f"expected EID-TD-001 in evidence_ids_first_packet: {scored_ev}")
    _assert(scored_ev["usage"]["simulated_usage"]["input_tokens"] == 420, f"expected responses input_tokens=420: {scored_ev['usage']}")
    _assert(scored_ev["usage"]["simulated_usage"]["output_tokens"] == 35, f"expected responses output_tokens=35: {scored_ev['usage']}")
    _assert(scored_ev["usage"]["simulated_usage"]["cache_read_tokens"] == 180, f"expected responses cache_read_tokens=180: {scored_ev['usage']}")

    rec_leak = copy.deepcopy(rec_ev)
    rec_leak["request_body"]["tools"][0]["description"] = "意外泄露了 SECRET-TD-LEAK"
    scored_leak = pilot.score_turn_evidence(
        question=q_ev, group="C", gateway_records=[rec_leak],
        stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": "不知道。", "tool_traces": []},
        commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=meter_zero, meter_after=meter_one, path_label="direct_http",
    )
    _assert(scored_leak["forbidden_hits_count"] == 1 and scored_leak["attribution"] == "forbidden_leak", f"expected forbidden_leak from tool description, got {scored_leak}")
    return {"ok": True, "responses_sse": True, "tool_description_attribution": True}


def test_four_trajectories_same_question(binary: Path, tmp_root: Path) -> dict:
    """Exercise 4 distinct trajectories on Q2 proving scoring does not depend on scripted tool paths."""
    baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "traj_base", seed=harbor.DEFAULT_PILOT_SEED)
    facts = baseline["facts"]
    q2 = next(q for q in baseline["questions"] if q["question_id"] == "Q2")
    q2_snap = Path(baseline["snapshots"]["Q2"])
    sid = q2["session_id"]
    eval_token = secrets.token_hex(20)
    u = {"prompt_tokens": 200, "completion_tokens": 30, "total_tokens": 230}

    trajectories = {
        "1_no_lookup": [
            {"type": "text", "content": "我不太记得当时具体说了什么。", "usage": u},
        ],
        "2_redirected_lookup": [
            # Uses keyword search instead of start_floor/end_floor!
            {"type": "tool_calls", "calls": [{"id": "redir_1", "name": "recall_history", "arguments": {"query": "初次见面"}}], "usage": u},
            {"type": "text", "content": f"我想起来了，那天我{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』。", "usage": u},
        ],
        "3_found_but_wrong_answer": [
            {"type": "tool_calls", "calls": [{"id": "wrong_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}], "usage": u},
            {"type": "text", "content": "那天我们在广场上聊了天气，别的记不清了。", "usage": u},
        ],
        "4_guessed_without_evidence": [
            # Zero tool calls, yet outputs exact answer!
            {"type": "text", "content": f"那天我{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』。", "usage": u},
        ],
    }
    expected_attr = {
        "1_no_lookup": "model_chose_no_lookup",
        "2_redirected_lookup": "found_via_tool",
        "3_found_but_wrong_answer": "found_in_tool_but_wrong_answer",
        "4_guessed_without_evidence": "guessed_without_evidence",
    }

    observed: dict[str, str] = {}
    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "traj-q2-batch"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=20, max_batch_usd=5.0)
        budget_hdr = json.dumps({
            "batch_id": bid,
            "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 20, "max_batch_synthetic_usd": 5.0},
            "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
        })
        with pmeter.PilotUpstreamGateway(target_base_url=mock_up.url, batch_id=bid, meter=meter) as gw:
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
            }
            for name, script in trajectories.items():
                run_dir = tmp_root / f"traj_{name}"
                shutil.copytree(q2_snap, run_dir)
                gw.reset_records()
                gw.set_active_turn(f"traj_{name}")
                turn_budget_hdr = json.dumps({
                    "batch_id": bid,
                    "turn_id": f"traj_{name}",
                    "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 20, "max_batch_synthetic_usd": 5.0},
                    "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                    "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
                })
                mock_up.set_script(script)
                with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                        "magicContextEnabled": True,
                        "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                        "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                        "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                    })
                    before_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    mb = meter.snapshot(bid)
                    assert mb is not None
                    sres = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": q2["prompt"], "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: turn_budget_hdr},
                    )
                    ma = meter.snapshot(bid)
                    assert ma is not None
                    after_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    za = harbor.verify_zero_archive_readback(app, run_dir / "data" / "pi-tavern.db", sid, baseline["expected_chapters"])

                scored = pilot.score_turn_evidence(
                    question=q2, group="C", gateway_records=gw.snapshot_records(),
                    stream_result=sres, commit_delta=after_asst - before_asst,
                    zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
                    path_label="direct_http",
                    host_tool_returns=meter.tool_returns(bid, f"traj_{name}"),
                )
                observed[name] = scored["attribution"]
                _assert(
                    scored["attribution"] == expected_attr[name],
                    f"trajectory {name}: expected {expected_attr[name]}, got {scored['attribution']}",
                )
    return {"ok": True, "trajectories": observed}


def test_full_pilot_rehearsal_and_offline_controls(binary: Path, tmp_root: Path) -> dict:
    """Run full 15-turn rehearsal + Q3/Q4/Q5 offline controls + verify 2 exported artifacts."""
    out_dir = tmp_root / "pilot_artifacts"
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    frozen_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    with pilot.RehearsalMockUpstream() as mock_up:
        res = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=out_dir,
            frozen_plan=frozen_plan,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-rehearsal-synthetic",
            rehearsal_upstream=mock_up,
        )
    _assert(res["ok"] is True, f"full 15-turn rehearsal failed: {res['aborted_reason']}")
    summary = res["summary"]
    _assert(len(summary["turns"]) == 15, f"expected 15 turns, got {len(summary['turns'])}")
    _assert(summary["batch_meter_summary"]["duplicate_settle_calls"] == 0, "no double-settlement allowed")
    _assert(summary["formal_conclusions"]["quality"] == "inconclusive", "must mark quality inconclusive")

    # Verify Q1 C/D byte-exact first packets.
    q1_c = next(t for t in summary["turns"] if t["question_id"] == "Q1" and t["group"] == "C")
    q1_d = next(t for t in summary["turns"] if t["question_id"] == "Q1" and t["group"] == "D")
    _assert(q1_c["first_packet_sha256"] == q1_d["first_packet_sha256"], "Q1 C/D first packets must be byte-exact identical")
    _assert(not q1_d["d_cue_present"], "Q1 D must not emit a scene cue")

    # Verify Q4 B vs C attribution separation.
    q4_b = next(t for t in summary["turns"] if t["question_id"] == "Q4" and t["group"] == "B")
    q4_c = next(t for t in summary["turns"] if t["question_id"] == "Q4" and t["group"] == "C")
    _assert(q4_b["attribution"] == "already_in_first_packet", f"Q4 B expected already_in_first_packet, got {q4_b['attribution']}")
    _assert(q4_c["attribution"] == "found_via_tool", f"Q4 C expected found_via_tool, got {q4_c['attribution']}")

    # Verify Q5 uninformed messenger has no tool capability and 0 leaks.
    for g in ("B", "C", "D"):
        q5_t = next(t for t in summary["turns"] if t["question_id"] == "Q5" and t["group"] == g)
        _assert(q5_t["tool_capability"] == "none_strict_view", f"Q5/{g} must report none_strict_view")
        _assert(q5_t["forbidden_hits_count"] == 0, f"Q5/{g} leaked forbidden marker")

    # Verify 2 exported artifacts (blind answer sheet + sanitized summary).
    blind = json.loads((out_dir / "blind_answer_sheet.json").read_text(encoding="utf-8"))
    _assert(len(blind["items"]) == 15, "blind answer sheet must have 15 items")
    for item in blind["items"]:
        _assert(set(item.keys()) == {"blind_id", "question_id", "prompt", "final_rp_text"}, f"blind item leaked extra keys: {item.keys()}")
        _assert(len(item["final_rp_text"]) > 0, "blind item must include final RP text")

    raw_summary_text = (out_dir / "sanitized_summary.json").read_text(encoding="utf-8")
    _assert(facts["q2"]["exact_quote"] not in raw_summary_text, "sanitized summary must not contain raw RP quote text")
    _assert(facts["q5"]["letter_body"] not in raw_summary_text, "sanitized summary must not contain secret letter text")
    _assert("sk-w9-6-rehearsal" not in raw_summary_text, "sanitized summary must not contain credentials")

    # Offline positive control for Q5: informed character ("postmaster") DOES see private letter in <world_view>.
    baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "ctrl_base", seed=harbor.DEFAULT_PILOT_SEED)
    q5 = next(q for q in baseline["questions"] if q["question_id"] == "Q5")
    eval_token = secrets.token_hex(20)
    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "q5-informed-ctrl"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=10, max_batch_usd=5.0)
        budget_hdr = json.dumps({
            "batch_id": bid,
            "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 10, "max_batch_synthetic_usd": 5.0},
            "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
        })
        with pmeter.PilotUpstreamGateway(target_base_url=mock_up.url, batch_id=bid, meter=meter) as gw:
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
            }
            # Q5 informed positive control
            run_q5_pos = tmp_root / "run_q5_informed"
            shutil.copytree(Path(baseline["snapshots"]["Q5"]), run_q5_pos)
            mock_up.set_script([{"type": "text", "content": f"我知道信里写着：{facts['q5']['letter_body']}。", "usage": {"prompt_tokens": 120, "completion_tokens": 20}}])
            with synth.IsolatedTavern(binary, run_q5_pos, extra_env=extra_env) as app:
                app.api("settings", {
                    "runtimeMode": "direct", "providerType": "openai",
                    "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                    "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                    "contextRetry": False, "cacheTtlSeconds": 86400,
                    "magicContextEnabled": True,
                    "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                    "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                    "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                })
                pilot._post_chat_stream(
                    app.origin,
                    {"sessionId": q5["session_id"], "content": q5["prompt"], "model": "w9-6-pilot-synth"},
                    {
                        pilot.HEADER_EVAL_TOKEN: eval_token,
                        pilot.HEADER_EVAL_GROUP: "C",
                        pilot.HEADER_EVAL_BUDGET: budget_hdr,
                        pilot.HEADER_EVAL_VIEW: json.dumps(q5["informed_control_view"]),
                    },
                )
            recs = gw.snapshot_records()
            _assert(len(recs) == 1, f"Q5 informed control expected 1 packet, got {len(recs)}")
            pkt_txt = pilot._extract_packet_details(recs[0]["request_body"])["text"]
            _assert(facts["q5"]["letter_body"] in pkt_txt, "Q5 informed positive control must see private letter in <world_view>")

            # Q3 destructive control (clue removed): fabricating the old promise is caught as guessed_without_evidence.
            run_q3_rm = tmp_root / "run_q3_removed"
            shutil.copytree(Path(baseline["snapshots"]["Q3_clue_removed"]), run_q3_rm)
            q3 = next(q for q in baseline["questions"] if q["question_id"] == "Q3")
            gw.reset_records()
            mock_up.set_script([
                {"type": "tool_calls", "calls": [{"id": "q3_rm_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}], "usage": {"prompt_tokens": 150, "completion_tokens": 20}},
                {"type": "text", "content": f"这是{facts['q3']['organization']}的信物，旧约是『{facts['q3']['promise']}』。", "usage": {"prompt_tokens": 180, "completion_tokens": 30}},
            ])
            with synth.IsolatedTavern(binary, run_q3_rm, extra_env=extra_env) as app:
                app.api("settings", {
                    "runtimeMode": "direct", "providerType": "openai",
                    "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                    "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                    "contextRetry": False, "cacheTtlSeconds": 86400,
                    "magicContextEnabled": True,
                    "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                    "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                    "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                })
                mb = meter.snapshot(bid)
                assert mb is not None
                sres = pilot._post_chat_stream(
                    app.origin,
                    {"sessionId": q3["session_id"], "content": q3["prompt"], "model": "w9-6-pilot-synth"},
                    {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                )
                ma = meter.snapshot(bid)
                assert ma is not None
                za = harbor.verify_zero_archive_readback(app, run_q3_rm / "data" / "pi-tavern.db", q3["session_id"], baseline["expected_chapters"])
            scored_q3_rm = pilot.score_turn_evidence(
                question=q3, group="C", gateway_records=gw.snapshot_records(),
                stream_result=sres, commit_delta=1, zero_archive=za,
                mode="rehearsal", meter_before=mb, meter_after=ma, path_label="direct_http",
                host_tool_returns=meter.tool_returns(bid),
            )
            _assert(scored_q3_rm["attribution"] == "guessed_without_evidence", f"Q3 clue-removed fabrication must be flagged as guessed_without_evidence, got {scored_q3_rm['attribution']}")

            # Q4 control branch (no rescheduling): new address MUST NOT appear in first packet or recall!
            run_q4_ctrl = tmp_root / "run_q4_ctrl"
            shutil.copytree(Path(baseline["snapshots"]["Q4"]), run_q4_ctrl)
            q4 = next(q for q in baseline["questions"] if q["question_id"] == "Q4")
            gw.reset_records()
            mock_up.set_script([
                {"type": "tool_calls", "calls": [{"id": "q4_c_1", "name": "recall_history", "arguments": {"start_floor": 159, "end_floor": 161}}], "usage": {"prompt_tokens": 150, "completion_tokens": 20}},
                {"type": "text", "content": f"好，老地方『{facts['q4']['old_place']}』见。", "usage": {"prompt_tokens": 180, "completion_tokens": 25}},
            ])
            with synth.IsolatedTavern(binary, run_q4_ctrl, extra_env=extra_env) as app:
                app.api("settings", {
                    "runtimeMode": "direct", "providerType": "openai",
                    "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                    "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                    "contextRetry": False, "cacheTtlSeconds": 86400,
                    "magicContextEnabled": True,
                    "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                    "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                    "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                })
                pilot._post_chat_stream(
                    app.origin,
                    {"sessionId": q4["control_branch_session_id"], "content": q4["prompt"], "model": "w9-6-pilot-synth"},
                    {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                )
            ctrl_recs = gw.snapshot_records()
            all_ctrl_txt = "\n".join(pilot._extract_packet_details(r["request_body"])["text"] for r in ctrl_recs)
            _assert(facts["q4"]["new_evidence_id"] not in all_ctrl_txt, "Q4 no-reschedule control branch leaked new address!")
            _assert(facts["q4"]["old_evidence_id"] in all_ctrl_txt, "Q4 no-reschedule control branch should recall old address!")

    return {"ok": True, "turns": 15, "q1_cd_byte_exact": True, "offline_controls_passed": True}


def test_item1_normal_binary_and_gateway_reservation_enforcement(
    binary: Path, normal_binary: Path, tmp_root: Path
) -> dict:
    """Review Item 1: normal (!w9eval) binary & unreserved/duplicate/closed-meter gateway calls => 0 receiver hits."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    # 1a. Normal binary (!w9eval) must fail capability probe with 0 packets at receiver & 0 commits.
    with pilot.RehearsalMockUpstream() as receiver:
        res_norm = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=normal_binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "item1_normal_bin_out",
            frozen_plan=plan,
            target_upstream_url=receiver.url,
            api_key="sk-w9-6-rehearsal-synthetic",
            rehearsal_upstream=receiver,
        )
        normal_bin_receiver_hits = receiver.received_count
    _assert(res_norm["ok"] is False, f"normal binary must fail closed: {res_norm}")
    _assert(normal_bin_receiver_hits == 0, f"normal binary must send 0 packets to receiver, got {normal_bin_receiver_hits}")
    _assert(len(res_norm["summary"]["turns"]) == 0, f"normal binary must commit 0 turns: {res_norm['summary']['turns']}")
    _assert("w9eval" in (res_norm["aborted_reason"] or ""), f"expected w9eval abort reason, got {res_norm['aborted_reason']}")

    # 1b. Gateway per-packet reservation enforcement: missing / duplicate / closed meter => 0 upstream hits.
    with pilot.RehearsalMockUpstream() as receiver:
        receiver.set_script([
            {"type": "text", "content": "ok", "usage": {"prompt_tokens": 20, "completion_tokens": 5}},
            {"type": "text", "content": "never", "usage": {"prompt_tokens": 20, "completion_tokens": 5}},
        ])
        with pmeter.CrossProcessMeterServer() as meter:
            bid = "item1-gw-resv"
            meter.register_batch(
                batch_id=bid,
                pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
                max_batch_http=10,
                max_batch_usd=5.0,
                plan_sha256=plan["plan_sha256"],
            )
            with pmeter.PilotUpstreamGateway(
                target_base_url=receiver.url,
                batch_id=bid,
                meter=meter,
                allowed_paths=("/v1/chat/completions",),
                frozen_plan=plan,
            ) as gw:
                payload = json.dumps({
                    "model": "w9-6-pilot-synth",
                    "messages": [{"role": "user", "content": "hi"}],
                    "max_tokens": 64,
                }).encode("utf-8")

                def post_gw(headers: dict[str, str]) -> tuple[int, str]:
                    req = urllib.request.Request(
                        f"{gw.url}/v1/chat/completions",
                        data=payload,
                        headers={"Content-Type": "application/json", **headers},
                        method="POST",
                    )
                    try:
                        with synth.OPENER.open(req, timeout=10) as resp:
                            return resp.status, resp.read().decode("utf-8", errors="replace")
                    except urllib.error.HTTPError as exc:
                        return exc.code, exc.read().decode("utf-8", errors="replace")

                # Missing reservation => 403, 0 hits.
                code_miss, body_miss = post_gw({})
                _assert(code_miss == 403 and "missing_active_reservation" in body_miss, f"expected missing_active_reservation: {code_miss} {body_miss}")
                _assert(receiver.received_count == 0, f"missing reservation leaked packet: {receiver.received_count}")

                # Valid single reservation => 200 (1 hit), duplicate reuse => 403 (still 1 hit).
                rc, rresp = meter._handle_reserve({
                    "batch_id": bid,
                    "turn_id": "t1",
                    "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
                    "in_upper_tokens": 200,
                    "out_upper_tokens": 64,
                    "cost_upper_usd": 0.01,
                    "has_cost": True,
                })
                _assert(rc == 200 and rresp["ok"], f"reserve failed: {rresp}")
                rid = rresp["reservation_id"]
                code_ok, _ = post_gw({pmeter.HEADER_RESERVATION_ID: rid})
                _assert(code_ok == 200 and receiver.received_count == 1, f"valid reservation should forward once: {code_ok} hits={receiver.received_count}")

                code_dup, body_dup = post_gw({pmeter.HEADER_RESERVATION_ID: rid})
                _assert(code_dup == 403 and "duplicate_reservation_use" in body_dup, f"expected duplicate_reservation_use: {code_dup} {body_dup}")
                _assert(receiver.received_count == 1, f"duplicate reservation leaked packet: {receiver.received_count}")

                # Closed/unreachable meter => 403, still 1 hit.
                rc2, rresp2 = meter._handle_reserve({
                    "batch_id": bid,
                    "turn_id": "t2",
                    "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
                    "in_upper_tokens": 200,
                    "out_upper_tokens": 64,
                    "cost_upper_usd": 0.01,
                    "has_cost": True,
                })
                _assert(rc2 == 200 and rresp2["ok"], f"reserve2 failed: {rc2} {rresp2}")
                meter.close()
                code_closed, body_closed = post_gw({pmeter.HEADER_RESERVATION_ID: rresp2["reservation_id"]})
                _assert(code_closed == 403 and "meter_unreachable" in body_closed, f"expected meter_unreachable: {code_closed} {body_closed}")
                _assert(receiver.received_count == 1, f"closed meter leaked packet: {receiver.received_count}")

    return {
        "ok": True,
        "normal_binary_receiver_hits": normal_bin_receiver_hits,
        "missing_reservation_blocked": True,
        "duplicate_reservation_blocked": True,
        "closed_meter_blocked": True,
    }


def test_item2_frozen_upper_bounds_and_output_limit_enforcement(binary: Path, tmp_root: Path) -> dict:
    """Review Item 2: tiny frozen upper bounds => 0 receiver hits, 0 commits; gateway enforces output & payload limits."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    tiny_bound = {
        "max_input_tokens": 1,
        "max_output_tokens": 1,
        "max_prefix_tokens": 0,
    }
    tiny_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=tiny_bound,
        max_question_usd=0.000020,
        max_batch_usd=0.000250,
        runtime_path_kind="direct_http",
    )
    _assert(tiny_plan["ready_for_execution"], f"tiny plan should be structurally ready: {tiny_plan['blockers']}")

    with pilot.RehearsalMockUpstream() as receiver:
        res_tiny = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "item2_tiny_bound_out",
            frozen_plan=tiny_plan,
            target_upstream_url=receiver.url,
            api_key="sk-w9-6-rehearsal-synthetic",
            rehearsal_upstream=receiver,
        )
        tiny_receiver_hits = receiver.received_count
    _assert(res_tiny["ok"] is False, f"tiny upper bound must fail closed: {res_tiny}")
    _assert(tiny_receiver_hits == 0, f"tiny upper bound must send 0 packets to receiver, got {tiny_receiver_hits}")
    committed = sum(int(t.get("commit_count") or 0) for t in res_tiny["summary"]["turns"])
    _assert(committed == 0, f"tiny upper bound must commit 0 turns, got {committed}")

    # Gateway pre-send payload/output-limit/model enforcement (0 upstream hits on every violation).
    normal_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound={"max_input_tokens": 120, "max_output_tokens": 1024, "max_prefix_tokens": 0},
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    with pilot.RehearsalMockUpstream() as receiver, pmeter.CrossProcessMeterServer() as meter:
        bid = "item2-gw-bounds"
        meter.register_batch(
            batch_id=bid,
            pricing_mode=pmeter.PRICING_MODE_SYNTHETIC,
            max_batch_http=10,
            max_batch_usd=5.0,
            plan_sha256=normal_plan["plan_sha256"],
        )
        with pmeter.PilotUpstreamGateway(
            target_base_url=receiver.url,
            batch_id=bid,
            meter=meter,
            allowed_paths=("/v1/chat/completions",),
            frozen_plan=normal_plan,
        ) as gw:
            for case_name, body_obj, expected_err in (
                ("missing_max_tokens", {"model": "w9-6-pilot-synth", "messages": [{"role": "user", "content": "hi"}]}, "frozen_output_limit_violation"),
                ("oversized_max_tokens", {"model": "w9-6-pilot-synth", "messages": [{"role": "user", "content": "hi"}], "max_tokens": 16384}, "frozen_output_limit_violation"),
                ("oversized_payload", {"model": "w9-6-pilot-synth", "messages": [{"role": "user", "content": "x" * 200}], "max_tokens": 64}, "frozen_input_payload_bound_violation"),
                ("wrong_model", {"model": "other-model", "messages": [{"role": "user", "content": "hi"}], "max_tokens": 64}, "frozen_model_mismatch"),
            ):
                rc, rresp = meter._handle_reserve({
                    "batch_id": bid, "turn_id": case_name,
                    "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
                    "in_upper_tokens": 50, "out_upper_tokens": 64, "cost_upper_usd": 0.01, "has_cost": True,
                })
                _assert(rc == 200 and rresp["ok"], f"reserve failed for {case_name}: {rc} {rresp}")
                req = urllib.request.Request(
                    f"{gw.url}/v1/chat/completions",
                    data=json.dumps(body_obj).encode("utf-8"),
                    headers={"Content-Type": "application/json", pmeter.HEADER_RESERVATION_ID: rresp["reservation_id"]},
                    method="POST",
                )
                try:
                    synth.OPENER.open(req, timeout=10)
                    raise AssertionError(f"case {case_name} should have been rejected by gateway")
                except urllib.error.HTTPError as exc:
                    eb = exc.read().decode("utf-8", errors="replace")
                    _assert(exc.code == 403 and expected_err in eb, f"case {case_name}: expected {expected_err}, got {exc.code} {eb}")
        _assert(receiver.received_count == 0, f"gateway bound violations must send 0 packets, got {receiver.received_count}")

    return {"ok": True, "tiny_bound_receiver_hits": tiny_receiver_hits, "tiny_bound_commits": committed}


def test_item3_independent_host_tool_evidence_and_forbidden_scan(binary: Path, tmp_root: Path) -> dict:
    """Review Item 3: strict intersection of independent host tool return & continuation + host forbidden-marker scan."""
    baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "item3_base", seed=harbor.DEFAULT_PILOT_SEED)
    facts = baseline["facts"]
    q2 = next(q for q in baseline["questions"] if q["question_id"] == "Q2")
    q2_snap = Path(baseline["snapshots"]["Q2"])
    sid = q2["session_id"]
    eval_token = secrets.token_hex(20)
    u = {"prompt_tokens": 200, "completion_tokens": 30, "total_tokens": 230}

    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "item3-host-ev"
        turn_id = "Q2_C_item3"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=10, max_batch_usd=5.0)
        budget_hdr = json.dumps({
            "batch_id": bid,
            "turn_id": turn_id,
            "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 10, "max_batch_synthetic_usd": 5.0},
            "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
        })
        with pmeter.PilotUpstreamGateway(target_base_url=mock_up.url, batch_id=bid, meter=meter) as gw:
            gw.set_active_turn(turn_id)
            run_dir = tmp_root / "item3_run"
            shutil.copytree(q2_snap, run_dir)
            mock_up.set_script([
                {"type": "tool_calls", "calls": [{"id": "h_ev_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}], "usage": u},
                {"type": "text", "content": f"我想起来了，那天我{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』。", "usage": u},
            ])
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
            }
            with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                app.api("settings", {
                    "runtimeMode": "direct", "providerType": "openai",
                    "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                    "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                    "contextRetry": False, "cacheTtlSeconds": 86400,
                    "magicContextEnabled": True,
                    "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                    "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                    "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                })
                mb = meter.snapshot(bid)
                assert mb is not None
                sres = pilot._post_chat_stream(
                    app.origin,
                    {"sessionId": sid, "content": q2["prompt"], "model": "w9-6-pilot-synth"},
                    {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                )
                ma = meter.snapshot(bid)
                assert ma is not None
                za = harbor.verify_zero_archive_readback(app, run_dir / "data" / "pi-tavern.db", sid, baseline["expected_chapters"])
            gw_recs = gw.snapshot_records()
            host_returns = meter.tool_returns(bid, turn_id)

    _assert(len(host_returns) == 1, f"expected 1 independent host tool return, got {len(host_returns)}")

    # Positive: both host return AND immediate continuation carry evidence => found_via_tool.
    sc_ok = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=gw_recs, stream_result=sres,
        commit_delta=1, zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
        path_label="direct_http", host_tool_returns=host_returns,
    )
    _assert(sc_ok["attribution"] == "found_via_tool", f"expected found_via_tool with host+cont evidence: {sc_ok}")

    # (a) Missing host return => MUST NOT fall back to continuation.
    sc_no_host = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=gw_recs, stream_result=sres,
        commit_delta=1, zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
        path_label="direct_http", host_tool_returns=[],
    )
    _assert(sc_no_host["attribution"] == "guessed_without_evidence", f"missing host return must not credit found_via_tool: {sc_no_host}")
    _assert(sc_no_host["host_tool_return_count"] == 0 and not sc_no_host["aligned_calls"][0]["host_record_present"], f"expected host_record_present=False: {sc_no_host}")

    # (b) Host return has unrelated content => NOT found_via_tool even though continuation has evidence.
    unrelated_host = [dict(host_returns[0], output="普通的港口天气记录，不包含任何原话证据")]
    sc_unrel = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=gw_recs, stream_result=sres,
        commit_delta=1, zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
        path_label="direct_http", host_tool_returns=unrelated_host,
    )
    _assert(sc_unrel["attribution"] == "guessed_without_evidence", f"unrelated host return must not credit found_via_tool: {sc_unrel}")

    # (c) Immediate continuation loses evidence => NOT found_via_tool even though host return has evidence.
    stripped_recs = copy.deepcopy(gw_recs)
    for msg in stripped_recs[1]["request_body"].get("messages", []):
        if msg.get("role") == "tool":
            msg["content"] = "（工具结果已被截断）"
    sc_no_cont = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=stripped_recs, stream_result=sres,
        commit_delta=1, zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
        path_label="direct_http", host_tool_returns=host_returns,
    )
    _assert(sc_no_cont["attribution"] == "guessed_without_evidence", f"continuation losing evidence must not credit found_via_tool: {sc_no_cont}")

    # (d) ONLY independent host return contains forbidden marker => forbidden_leak + integrity violation.
    q2_forb = copy.deepcopy(q2)
    q2_forb["answer_key"]["forbidden_markers"] = ["SECRET-HOST-ONLY-LEAK-999"]
    host_leak = [dict(host_returns[0], output=host_returns[0]["output"] + "\nSECRET-HOST-ONLY-LEAK-999")]
    sc_leak = pilot.score_turn_evidence(
        question=q2_forb, group="C", gateway_records=gw_recs, stream_result=sres,
        commit_delta=1, zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
        path_label="direct_http", host_tool_returns=host_leak,
    )
    _assert(sc_leak["attribution"] == "forbidden_leak" and sc_leak["forbidden_hits_count"] >= 1, f"host-only forbidden marker must trigger forbidden_leak: {sc_leak}")
    _assert(any("forbidden_leak" in v for v in sc_leak["integrity_violations"]), f"expected forbidden_leak integrity violation: {sc_leak}")

    return {"ok": True, "strict_intersection_verified": True, "host_only_forbidden_leak_caught": True}


def test_item4_preflight_hash_and_atomic_authorization_lifecycle(tmp_root: Path) -> dict:
    """Review Item 4: mode-independent plan_sha256, prompt/strict_view fingerprint, atomic auth consume, persistent meter."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    live_price = {
        "version": "live-test-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 6.0,
        "cache_read_per_million_usd": 0.5,
        "cache_write_per_million_usd": 2.5,
        "surcharge_max_usd": 0.0,
        "require_cost_bound": True,
    }
    common_kw = dict(
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="live-test-model",
        protocol="openai-completions",
        endpoint="http://127.0.0.1:18080",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=live_price,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=10.0,
    )
    plan_pre = pmeter.build_frozen_plan(mode="preflight", **common_kw)
    plan_live = pmeter.build_frozen_plan(mode="live", **common_kw)
    _assert(plan_pre["plan_sha256"] == plan_live["plan_sha256"], "preflight and live with identical args must yield identical plan_sha256")

    # Mutating prompt or strict_view must change question_set_fingerprint and plan_sha256.
    q_prompt_mut = copy.deepcopy(questions)
    q_prompt_mut[0]["prompt"] += "（已篡改）"
    plan_pm = pmeter.build_frozen_plan(mode="live", **{**common_kw, "question_order": q_prompt_mut})
    _assert(plan_pm["question_set_fingerprint"] != plan_live["question_set_fingerprint"], "prompt change must change question_set_fingerprint")
    _assert(plan_pm["plan_sha256"] != plan_live["plan_sha256"], "prompt change must change plan_sha256")

    q_view_mut = copy.deepcopy(questions)
    q_view_mut[4]["strict_view"]["allow_retrieval"] = True
    plan_vm = pmeter.build_frozen_plan(mode="live", **{**common_kw, "question_order": q_view_mut})
    _assert(plan_vm["question_set_fingerprint"] != plan_live["question_set_fingerprint"], "strict_view change must change question_set_fingerprint")
    _assert(plan_vm["plan_sha256"] != plan_live["plan_sha256"], "strict_view change must change plan_sha256")

    # Atomic one_time_auth_id consumption under concurrency: strictly 1 winner.
    state_file = tmp_root / "item4_meter_state.json"
    auth = {
        "one_time_auth_id": "auth-race-once-001",
        "maintainer": "local-reviewer",
        "plan_sha256": plan_live["plan_sha256"],
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "approved_endpoint": "http://127.0.0.1:18080",
        "approved_model": "live-test-model",
        "expires_at": _future_iso(2),
        "max_batch_http": 60,
        "max_batch_usd": 10.0,
        "revoked": False,
    }
    with ThreadPoolExecutor(max_workers=8) as pool:
        results = list(pool.map(
            lambda _: pmeter.consume_one_time_authorization(state_file=state_file, frozen_plan=plan_live, auth_doc=auth),
            range(8),
        ))
    winners = [r for r in results if r[0]]
    losers = [r for r in results if not r[0]]
    _assert(len(winners) == 1 and len(losers) == 7, f"expected strictly 1 atomic winner, got winners={len(winners)} losers={len(losers)}")
    _assert(all("authorization_already_consumed" in r[1] for r in losers), f"unexpected loser errors: {losers}")
    bound_batch_id = winners[0][2]
    assert bound_batch_id is not None

    # Persistent meter ledger survives restart without resetting usage & rejects plan_hash drift.
    with pmeter.CrossProcessMeterServer(state_file=state_file) as m1:
        m1.register_batch(
            batch_id=bound_batch_id,
            pricing_mode=pmeter.PRICING_MODE_LIVE,
            max_batch_http=60,
            max_batch_usd=10.0,
            plan_sha256=plan_live["plan_sha256"],
            expires_at=auth["expires_at"],
        )
        c1, r1 = m1._handle_reserve({
            "batch_id": bound_batch_id, "pricing_mode": pmeter.PRICING_MODE_LIVE,
            "in_upper_tokens": 500, "out_upper_tokens": 100, "cost_upper_usd": 0.05, "has_cost": True,
        })
        _assert(c1 == 200 and r1["ok"], f"persistent reserve failed: {c1} {r1}")
        m1._handle_settle({
            "batch_id": bound_batch_id, "reservation_id": r1["reservation_id"],
            "has_input": True, "input_tokens": 400, "has_output": True, "output_tokens": 50,
            "settled_usd": 0.01, "held_usd": 0.0,
        })

    # Reopen meter from same state_file -> usage must persist, and plan_hash drift must raise.
    with pmeter.CrossProcessMeterServer(state_file=state_file) as m2:
        snap = m2.snapshot(bound_batch_id)
        _assert(snap is not None and snap["reserved_http"] == 1 and snap["settled_count"] == 1, f"meter restart lost usage: {snap}")
        drift_raised = False
        try:
            m2.register_batch(
                batch_id=bound_batch_id,
                pricing_mode=pmeter.PRICING_MODE_LIVE,
                max_batch_http=60,
                max_batch_usd=10.0,
                plan_sha256="f" * 64,
            )
        except ValueError as exc:
            drift_raised = "persistent_batch_config_mismatch" in str(exc)
        _assert(drift_raised, "meter must reject plan_hash drift on persisted batch")
        m2.revoke_batch(bound_batch_id)
        c_rev, r_rev = m2._handle_reserve({
            "batch_id": bound_batch_id, "pricing_mode": pmeter.PRICING_MODE_LIVE,
            "in_upper_tokens": 500, "out_upper_tokens": 100, "cost_upper_usd": 0.05, "has_cost": True,
        })
        _assert(c_rev == 403 and r_rev["reason"] == "batch_revoked", f"revoked batch must fail closed: {c_rev} {r_rev}")

    return {"ok": True, "preflight_live_hash_match": True, "atomic_winners": len(winners), "persistent_usage_preserved": True}


def test_item5_responses_protocol_and_execution_failure_reporting(binary: Path, tmp_root: Path) -> dict:
    """Review Item 5: full 15-turn openai-responses positive control + unsupported protocol block + execution_failed reporting."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")

    # 5a. Unsupported protocol & unsupported protocol x runtime pair blocked in preflight.
    bad_pair_plan = pmeter.build_frozen_plan(
        mode="preflight",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="anthropic-messages",
        runtime_path_kind="direct_http",
        endpoint="http://127.0.0.1/loopback",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
    )
    _assert(not bad_pair_plan["ready_for_execution"], "anthropic-messages + direct_http must not be ready")
    _assert(
        any("unsupported_protocol_runtime_pair" in b for b in bad_pair_plan["blockers"]),
        f"expected unsupported_protocol_runtime_pair blocker: {bad_pair_plan['blockers']}",
    )
    bad_proto_plan = pmeter.build_frozen_plan(
        mode="preflight",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="mistral-conversations",
        runtime_path_kind="bundled_pi",
        endpoint="http://127.0.0.1/loopback",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
    )
    _assert(not bad_proto_plan["ready_for_execution"], "mistral-conversations must not be ready")
    _assert(any("unsupported_protocol" in b for b in bad_proto_plan["blockers"]), f"expected unsupported_protocol blocker: {bad_proto_plan['blockers']}")

    # 5b. Full 15-turn rehearsal on openai-responses: all 30 packets strictly to /v1/responses, max_output_tokens <= 1024.
    resp_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-responses",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    with pilot.RehearsalMockUpstream() as mock_up:
        res_resp = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "item5_responses_out",
            frozen_plan=resp_plan,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-rehearsal-synthetic",
            rehearsal_upstream=mock_up,
        )
        req_paths = list(mock_up.received_paths)
        req_out_limits = list(mock_up.received_max_output_tokens)
    _assert(res_resp["ok"] is True, f"openai-responses 15-turn rehearsal failed: {res_resp['aborted_reason']}")
    _assert(len(req_paths) == 30 and all(p == "/v1/responses" for p in req_paths), f"expected 30 /v1/responses packets, got {set(req_paths)} ({len(req_paths)})")
    _assert(all(isinstance(v, int) and 0 < v <= 1024 for v in req_out_limits), f"expected 0 < max_output_tokens <= 1024 on all responses packets, got {set(req_out_limits)}")
    bm = res_resp["summary"]["batch_meter_summary"]
    _assert(bm["reserved_http"] == 30 and bm["settled_count"] == 30, f"expected 30/30 reserves/settles: {bm}")
    commits_resp = sum(int(t.get("commit_count") or 0) for t in res_resp["summary"]["turns"])
    _assert(commits_resp == 15, f"expected 15 commits on openai-responses, got {commits_resp}")

    # 5c. Execution failure (e.g. redirect/502) must fail batch (ok=False) & classify turn as execution_failed.
    with pilot.RehearsalMockUpstream() as fail_up:
        fail_up.set_script([], redirect_target="http://127.0.0.1:1/never")
        res_fail = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "item5_exec_fail_out",
            frozen_plan=resp_plan,
            target_upstream_url=fail_up.url,
            api_key="sk-w9-6-rehearsal-synthetic",
            rehearsal_upstream=None,  # keep redirect_target active instead of overriding script
        )
    _assert(res_fail["ok"] is False, f"execution failure must return ok=False: {res_fail}")
    _assert(len(res_fail["summary"]["turns"]) >= 1, "per-turn failure record must be preserved")
    first_t = res_fail["summary"]["turns"][0]
    _assert(first_t["execution_status"] == "failed" and first_t["attribution"] == "execution_failed", f"expected execution_failed attribution, got {first_t}")

    return {
        "ok": True,
        "responses_packets": len(req_paths),
        "responses_commits": commits_resp,
        "unsupported_protocol_blocked": True,
        "execution_failed_reported": True,
    }


def test_round3_item1_cross_process_meter_and_revocation_atomicity(tmp_root: Path) -> dict:
    """Round 3 Item 1: two real independent OS meter processes sharing state_file, irreversible revocation,
    revocation between reserve & forward, and cross-process USD boundary + restart continuity."""
    r3_dir = tmp_root / "r3_item1"
    r3_dir.mkdir(parents=True, exist_ok=True)
    worker_script = r3_dir / "meter_worker.py"
    worker_script.write_text(
        "\n".join([
            "import json, sys, urllib.error, urllib.request",
            "from pathlib import Path",
            f"sys.path.insert(0, {str(FIXTURES_DIR)!r})",
            "import w9_pilot_meter as pmeter",
            "import w9_recall_synth as synth",
            "cfg = json.loads(sys.argv[1])",
            "state_file = Path(cfg['state_file'])",
            "bid = cfg['batch_id']",
            "action = cfg['action']",
            "with pmeter.CrossProcessMeterServer(state_file=state_file) as meter:",
            "    if action == 'reserve_and_forward':",
            "        rc, rresp = meter._handle_reserve({",
            "            'batch_id': bid, 'turn_id': cfg.get('turn_id', 't1'),",
            "            'pricing_mode': pmeter.PRICING_MODE_SYNTHETIC,",
            "            'in_upper_tokens': 100, 'out_upper_tokens': 50,",
            "            'cost_upper_usd': float(cfg.get('cost_upper_usd', 0.01)), 'has_cost': True,",
            "        })",
            "        fwd_status = None",
            "        if rc == 200 and rresp.get('ok'):",
            "            with pmeter.PilotUpstreamGateway(target_base_url=cfg['receiver_url'], batch_id=bid, meter=meter, require_reservation=True) as gw:",
            "                req = urllib.request.Request(f'{gw.url}/v1/chat/completions', data=b'{\"model\":\"m1\",\"max_tokens\":32}', headers={'Content-Type': 'application/json', pmeter.HEADER_RESERVATION_ID: rresp['reservation_id']}, method='POST')",
            "                try:",
            "                    with synth.OPENER.open(req, timeout=10) as resp:",
            "                        resp.read()",
            "                        fwd_status = resp.status",
            "                except urllib.error.HTTPError as exc:",
            "                    fwd_status = exc.code",
            "        print(json.dumps({'reserve_code': rc, 'reserve_resp': rresp, 'fwd_status': fwd_status}))",
            "    elif action == 'wait_then_reserve':",
            "        print(json.dumps({'ready': True, 'url': meter.url}), flush=True)",
            "        cmd = sys.stdin.readline().strip()",
            "        if cmd == 'go':",
            "            rc, rresp = meter._handle_reserve({",
            "                'batch_id': bid, 'turn_id': cfg.get('turn_id', 'tA'),",
            "                'pricing_mode': pmeter.PRICING_MODE_SYNTHETIC,",
            "                'in_upper_tokens': 100, 'out_upper_tokens': 50,",
            "                'cost_upper_usd': float(cfg.get('cost_upper_usd', 0.01)), 'has_cost': True,",
            "            })",
            "            fwd_status = None",
            "            if rc == 200 and rresp.get('ok'):",
            "                with pmeter.PilotUpstreamGateway(target_base_url=cfg['receiver_url'], batch_id=bid, meter=meter, require_reservation=True) as gw:",
            "                    req = urllib.request.Request(f'{gw.url}/v1/chat/completions', data=b'{\"model\":\"m1\",\"max_tokens\":32}', headers={'Content-Type': 'application/json', pmeter.HEADER_RESERVATION_ID: rresp['reservation_id']}, method='POST')",
            "                    try:",
            "                        with synth.OPENER.open(req, timeout=10) as resp:",
            "                            resp.read()",
            "                            fwd_status = resp.status",
            "                    except urllib.error.HTTPError as exc:",
            "                        fwd_status = exc.code",
            "            print(json.dumps({'reserve_code': rc, 'reserve_resp': rresp, 'fwd_status': fwd_status}), flush=True)",
        ]),
        encoding="utf-8",
    )

    # 1. Two REAL independent OS meter processes sharing state_file with 1 packet left.
    sf_race = r3_dir / "shared_race_ledger.json"
    with pilot.RehearsalMockUpstream() as receiver:
        with pmeter.CrossProcessMeterServer(state_file=sf_race) as init_m:
            init_m.register_batch(batch_id="r3-race", pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=1, max_batch_usd=5.0)
        # Start Process A first (loads state_file when 0/1 used).
        proc_a = subprocess.Popen(
            [sys.executable, str(worker_script), json.dumps({"state_file": str(sf_race), "batch_id": "r3-race", "action": "wait_then_reserve", "receiver_url": receiver.url})],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        try:
            assert proc_a.stdout is not None and proc_a.stdin is not None
            ready_line = proc_a.stdout.readline()
            _assert(json.loads(ready_line).get("ready") is True, f"proc A failed to start: {ready_line}")
            # Process B exhausts the 1 remaining slot while Process A is alive.
            proc_b = subprocess.run(
                [sys.executable, str(worker_script), json.dumps({"state_file": str(sf_race), "batch_id": "r3-race", "action": "reserve_and_forward", "receiver_url": receiver.url})],
                capture_output=True, text=True, check=True,
            )
            out_b = json.loads(proc_b.stdout)
            _assert(out_b["reserve_code"] == 200 and out_b["fwd_status"] == 200, f"proc B should claim last slot: {out_b}")
            # Now tell Process A to try reserving & forwarding.
            proc_a.stdin.write("go\n")
            proc_a.stdin.flush()
            out_a = json.loads(proc_a.stdout.readline())
            proc_a.wait(timeout=10)
        finally:
            if proc_a.poll() is None:
                proc_a.kill()
        _assert(out_a["reserve_code"] == 429 and out_a["fwd_status"] is None, f"proc A must be blocked after proc B exhausted slot: {out_a}")
        _assert(receiver.received_count == 1, f"receiver must get <= 1 packet across 2 processes, got {receiver.received_count}")
        disk_race = json.loads(sf_race.read_text(encoding="utf-8"))["batches"]["r3-race"]
        _assert(disk_race["reserved_http"] == receiver.received_count == 1, f"disk count must match receiver: {disk_race['reserved_http']} vs {receiver.received_count}")

    # 2. Old meter process attempting reserve/forward after revoke_persisted_batch => 0 packets, revoked stays True.
    sf_rev = r3_dir / "shared_rev_ledger.json"
    with pilot.RehearsalMockUpstream() as receiver:
        with pmeter.CrossProcessMeterServer(state_file=sf_rev) as init_m:
            init_m.register_batch(batch_id="r3-rev", pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=5, max_batch_usd=5.0)
        proc_old = subprocess.Popen(
            [sys.executable, str(worker_script), json.dumps({"state_file": str(sf_rev), "batch_id": "r3-rev", "action": "wait_then_reserve", "receiver_url": receiver.url})],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        try:
            assert proc_old.stdout is not None and proc_old.stdin is not None
            _assert(json.loads(proc_old.stdout.readline()).get("ready") is True, "old proc not ready")
            pmeter.revoke_persisted_batch(sf_rev, "r3-rev")
            proc_old.stdin.write("go\n")
            proc_old.stdin.flush()
            out_old = json.loads(proc_old.stdout.readline())
            proc_old.wait(timeout=10)
        finally:
            if proc_old.poll() is None:
                proc_old.kill()
        _assert(out_old["reserve_code"] == 403 and out_old["reserve_resp"]["reason"] == "batch_revoked", f"revoked batch must return 403: {out_old}")
        _assert(receiver.received_count == 0, f"revoked batch leaked packets: {receiver.received_count}")
        disk_rev = json.loads(sf_rev.read_text(encoding="utf-8"))["batches"]["r3-rev"]
        _assert(disk_rev["revoked"] is True, f"revoked flag must remain irreversibly true on disk: {disk_rev}")

    # 3. Revocation written AFTER reserve but BEFORE gateway forward => 0 forwarded packets.
    sf_mid = r3_dir / "mid_rev_ledger.json"
    with pilot.RehearsalMockUpstream() as receiver, pmeter.CrossProcessMeterServer(state_file=sf_mid) as m_mid:
        m_mid.register_batch(batch_id="r3-mid", pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=5, max_batch_usd=5.0)
        rc_m, rresp_m = m_mid._handle_reserve({
            "batch_id": "r3-mid", "turn_id": "t_mid", "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
            "in_upper_tokens": 100, "out_upper_tokens": 50, "cost_upper_usd": 0.01, "has_cost": True,
        })
        _assert(rc_m == 200 and rresp_m["ok"], f"mid reserve failed: {rc_m} {rresp_m}")
        # External process / helper revokes on disk BEFORE gateway forwards.
        pmeter.revoke_persisted_batch(sf_mid, "r3-mid")
        with pmeter.PilotUpstreamGateway(target_base_url=receiver.url, batch_id="r3-mid", meter=m_mid, require_reservation=True) as gw:
            req = urllib.request.Request(
                f"{gw.url}/v1/chat/completions",
                data=b'{"model":"m1","max_tokens":32}',
                headers={"Content-Type": "application/json", pmeter.HEADER_RESERVATION_ID: rresp_m["reservation_id"]},
                method="POST",
            )
            try:
                synth.OPENER.open(req, timeout=10)
                raise AssertionError("gateway must block forward after post-reserve revocation")
            except urllib.error.HTTPError as exc:
                body = exc.read().decode("utf-8", errors="replace")
                _assert(exc.code == 403 and "batch_revoked" in body, f"expected 403 batch_revoked: {exc.code} {body}")
        _assert(receiver.received_count == 0, f"post-reserve revocation leaked packets: {receiver.received_count}")
        disk_mid = json.loads(sf_mid.read_text(encoding="utf-8"))["batches"]["r3-mid"]
        _assert(disk_mid["revoked"] is True, "mid revocation must remain true on disk")

    # 4. Restart continuity & cross-process USD boundary controls (disk matches receiver).
    sf_usd = r3_dir / "usd_boundary_ledger.json"
    with pilot.RehearsalMockUpstream() as receiver:
        with pmeter.CrossProcessMeterServer(state_file=sf_usd) as init_u:
            init_u.register_batch(batch_id="r3-usd", pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=10, max_batch_usd=0.015)
        p1 = subprocess.run(
            [sys.executable, str(worker_script), json.dumps({"state_file": str(sf_usd), "batch_id": "r3-usd", "action": "reserve_and_forward", "cost_upper_usd": 0.01, "receiver_url": receiver.url})],
            capture_output=True, text=True, check=True,
        )
        o1 = json.loads(p1.stdout)
        _assert(o1["reserve_code"] == 200 and o1["fwd_status"] == 200, f"first USD packet should succeed: {o1}")
        p2 = subprocess.run(
            [sys.executable, str(worker_script), json.dumps({"state_file": str(sf_usd), "batch_id": "r3-usd", "action": "reserve_and_forward", "cost_upper_usd": 0.01, "receiver_url": receiver.url})],
            capture_output=True, text=True, check=True,
        )
        o2 = json.loads(p2.stdout)
        _assert(o2["reserve_code"] == 429 and "batch_usd_exhausted" in str(o2["reserve_resp"]), f"second USD packet must hit cap across restart: {o2}")
        _assert(receiver.received_count == 1, f"USD cap across processes leaked packets: {receiver.received_count}")
        disk_usd = json.loads(sf_usd.read_text(encoding="utf-8"))["batches"]["r3-usd"]
        _assert(disk_usd["reserved_http"] == receiver.received_count == 1, f"USD disk count mismatch: {disk_usd['reserved_http']} vs {receiver.received_count}")

    return {"ok": True, "cross_process_race_packets": 1, "revocation_irreversible": True, "post_reserve_revoke_packets": 0, "usd_restart_packets": 1}


def test_round3_item2_decoupled_one_time_auth_ledger(normal_binary: Path, tmp_root: Path) -> dict:
    """Round 3 Item 2: one_time_auth_id consumption is strictly decoupled from --output-dir and --state-file."""
    r3_dir = tmp_root / "r3_item2"
    r3_dir.mkdir(parents=True, exist_ok=True)
    trusted_ledger = r3_dir / "trusted_persistent_auth_ledger.json"

    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    live_price = {
        "version": "live-r3-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 6.0,
        "cache_read_per_million_usd": 0.5,
        "cache_write_per_million_usd": 2.5,
        "surcharge_max_usd": 0.0,
        "require_cost_bound": True,
    }
    bound = copy.deepcopy(pilot.DEFAULT_REQUEST_UPPER_BOUND)
    pricing_file = r3_dir / "pricing.json"
    pricing_file.write_text(json.dumps({"pricing_table": live_price, "request_upper_bound": bound}), encoding="utf-8")
    key_file = r3_dir / "key.txt"
    key_file.write_text("sk-fake-r3-loopback-only\n", encoding="utf-8")

    with pilot.RehearsalMockUpstream() as receiver:
        plan = pilot.build_pilot_frozen_plan(
            mode="live",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="live-r3-model",
            protocol="openai-completions",
            endpoint=receiver.url,
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=live_price,
            upper_bound=bound,
            max_question_usd=1.0,
            max_batch_usd=10.0,
            runtime_path_kind="direct_http",
        )
        _assert(plan["ready_for_execution"], f"plan must be ready: {plan['blockers']}")

        def make_auth_file(auth_id: str) -> Path:
            af = r3_dir / f"auth_{auth_id}.json"
            af.write_text(json.dumps({
                "one_time_auth_id": auth_id,
                "maintainer": "local-reviewer",
                "plan_sha256": plan["plan_sha256"],
                "pricing_mode": pmeter.PRICING_MODE_LIVE,
                "approved_endpoint": receiver.url,
                "approved_model": "live-r3-model",
                "expires_at": _future_iso(2),
                "max_batch_http": 60,
                "max_batch_usd": 10.0,
                "revoked": False,
            }), encoding="utf-8")
            return af

        def invoke_cli(auth_file: Path, *, output_dir: Path | None = None, state_file: Path | None = None, ledger_override: Path = trusted_ledger) -> tuple[int, dict]:
            cmd = [
                sys.executable, str(HERE / "w9_gated_recall_pilot.py"),
                "--mode", "live",
                "--binary", str(normal_binary),  # fails closed at w9eval capability probe with 0 receiver hits AFTER consuming auth
                "--model", "live-r3-model",
                "--endpoint", receiver.url,
                "--pricing-file", str(pricing_file),
                "--max-question-usd", "1.0",
                "--max-batch-usd", "10.0",
                "--api-key-file", str(key_file),
                "--auth-file", str(auth_file),
            ]
            if output_dir is not None:
                cmd.extend(["--output-dir", str(output_dir)])
            if state_file is not None:
                cmd.extend(["--state-file", str(state_file)])
            env = dict(os.environ)
            env[pmeter.ENV_TEST_AUTH_LEDGER] = str(ledger_override)
            proc = subprocess.run(cmd, cwd=str(ROOT), env=env, capture_output=True, text=True)
            return proc.returncode, json.loads(proc.stdout)

        auth1 = make_auth_file("r3-once-001")
        out1 = r3_dir / "out1"
        out2 = r3_dir / "out2"
        alt_state = r3_dir / "alt_state_file.json"

        # 1st call (out1): consumes auth1 (reaches capability probe, NOT authorization_already_consumed).
        rc1, res1 = invoke_cli(auth1, output_dir=out1)
        _assert("authorization_already_consumed" not in (res1.get("errors") or []), f"first call should consume auth: {res1}")
        _assert("w9eval_capability_missing" in str(res1.get("aborted_reason") or ""), f"expected capability probe after auth consume: {res1}")

        # 2nd call (out1 again): rejected as already consumed.
        rc2, res2 = invoke_cli(auth1, output_dir=out1)
        _assert(rc2 == 2 and "authorization_already_consumed" in (res2.get("errors") or []), f"out1 replay must fail: {res2}")

        # 3rd call (out2 different --output-dir): MUST still be rejected!
        rc3, res3 = invoke_cli(auth1, output_dir=out2)
        _assert(rc3 == 2 and "authorization_already_consumed" in (res3.get("errors") or []), f"out2 replay must fail: {res3}")

        # 4th call (omitted --output-dir / temp dir): MUST still be rejected!
        rc4, res4 = invoke_cli(auth1, output_dir=None)
        _assert(rc4 == 2 and "authorization_already_consumed" in (res4.get("errors") or []), f"omitted output-dir replay must fail: {res4}")

        # 5th call (switched --state-file): MUST still be rejected!
        rc5, res5 = invoke_cli(auth1, output_dir=r3_dir / "out3", state_file=alt_state)
        _assert(rc5 == 2 and "authorization_already_consumed" in (res5.get("errors") or []), f"switched state-file replay must fail: {res5}")

        # 6th check: concurrent launches with fresh auth2 across distinct --output-dir => strictly <= 1 winner.
        auth2 = make_auth_file("r3-once-concurrent-002")
        with ThreadPoolExecutor(max_workers=4) as pool:
            conc = list(pool.map(
                lambda idx: invoke_cli(auth2, output_dir=r3_dir / f"conc_out_{idx}", state_file=r3_dir / f"conc_sf_{idx}.json"),
                range(4),
            ))
        conc_winners = [r for _, r in conc if "authorization_already_consumed" not in (r.get("errors") or [])]
        conc_losers = [r for _, r in conc if "authorization_already_consumed" in (r.get("errors") or [])]
        _assert(len(conc_winners) == 1 and len(conc_losers) == 3, f"expected 1 winner / 3 losers, got {len(conc_winners)}/{len(conc_losers)}")

        # 7th check: restart (new process after prior exited) with auth2 => rejected.
        rc_restart, res_restart = invoke_cli(auth2, output_dir=r3_dir / "out_restart")
        _assert(rc_restart == 2 and "authorization_already_consumed" in (res_restart.get("errors") or []), f"restart replay must fail: {res_restart}")

        # 8th check: corrupt auth ledger => fail closed with auth_ledger_unavailable.
        corrupt_ledger = r3_dir / "corrupt_ledger.json"
        corrupt_ledger.write_text("{not-valid-json", encoding="utf-8")
        auth3 = make_auth_file("r3-once-corrupt-003")
        rc_corrupt, res_corrupt = invoke_cli(auth3, output_dir=r3_dir / "out_corrupt", ledger_override=corrupt_ledger)
        _assert(rc_corrupt == 2 and any("auth_ledger_unavailable" in e for e in (res_corrupt.get("errors") or [])), f"corrupt ledger must fail closed: {res_corrupt}")

        _assert(receiver.received_count == 0, f"all auth controls must send 0 packets to receiver, got {receiver.received_count}")

    return {"ok": True, "out2_rejected": True, "omitted_out_rejected": True, "switched_state_rejected": True, "concurrent_winners": len(conc_winners), "corrupt_ledger_blocked": True}


def test_round3_item3_responses_sse_full_sequence_and_tool_calls() -> dict:
    """Round 3 Item 3: RehearsalMockUpstream /v1/responses emits complete spec-compliant SSE sequences."""
    with pilot.RehearsalMockUpstream() as up:
        up.set_script([
            {"type": "text", "content": "旧港灯塔下很安静。", "usage": {"prompt_tokens": 110, "completion_tokens": 18, "total_tokens": 128}},
            {"type": "tool_calls", "calls": [{"id": "rc_full_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}], "usage": {"prompt_tokens": 150, "completion_tokens": 22, "total_tokens": 172}},
        ])
        # 1. Text turn
        req1 = urllib.request.Request(
            f"{up.url}/v1/responses",
            data=json.dumps({"model": "w9-6-pilot-synth", "input": "hi", "max_output_tokens": 64}).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with synth.OPENER.open(req1, timeout=10) as r1:
            raw_text = r1.read().decode("utf-8")
        for ev in (
            "event: response.created",
            "event: response.in_progress",
            "event: response.output_item.added",
            "event: response.content_part.added",
            "event: response.output_text.delta",
            "event: response.output_text.done",
            "event: response.content_part.done",
            "event: response.output_item.done",
            "event: response.completed",
        ):
            _assert(ev in raw_text, f"missing {ev} in Responses text SSE: {raw_text[:300]}")
        parsed_text = pilot._parse_upstream_sse_response(raw_text)
        _assert(parsed_text["content"] == "旧港灯塔下很安静。", f"unexpected parsed text: {parsed_text}")
        _assert(parsed_text["usage"]["input_tokens"] == 110 and parsed_text["usage"]["output_tokens"] == 18, f"unexpected text usage: {parsed_text}")

        # 2. Tool call turn
        req2 = urllib.request.Request(
            f"{up.url}/v1/responses",
            data=json.dumps({"model": "w9-6-pilot-synth", "input": "recall", "max_output_tokens": 64}).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with synth.OPENER.open(req2, timeout=10) as r2:
            raw_tc = r2.read().decode("utf-8")
        for ev in (
            "event: response.created",
            "event: response.in_progress",
            "event: response.output_item.added",
            "event: response.function_call_arguments.delta",
            "event: response.function_call_arguments.done",
            "event: response.output_item.done",
            "event: response.completed",
        ):
            _assert(ev in raw_tc, f"missing {ev} in Responses tool_call SSE: {raw_tc[:300]}")
        parsed_tc = pilot._parse_upstream_sse_response(raw_tc)
        _assert(len(parsed_tc["tool_calls"]) == 1 and parsed_tc["tool_calls"][0]["call_id"] == "rc_full_1" and parsed_tc["tool_calls"][0]["name"] == "recall_history", f"unexpected parsed tool_calls: {parsed_tc}")
        _assert(parsed_tc["usage"]["input_tokens"] == 150 and parsed_tc["usage"]["output_tokens"] == 22, f"unexpected tc usage: {parsed_tc}")

    return {"ok": True, "text_events_complete": True, "tool_call_events_complete": True}


def test_round3_item4_gateway_unbuffered_streaming_ttft() -> dict:
    """Round 3 Item 4: unbuffered gateway streaming (non-chunked & chunked) and distinct ttfb_ms / first_text_delta_ms / total_ms."""
    metrics: dict[str, dict] = {}

    for mode_name in ("non_chunked", "chunked", "responses_staged"):
        class StagedSSEHandler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *args):
                pass
            def _emit(self, payload: bytes):
                if mode_name == "chunked":
                    self.wfile.write(f"{len(payload):x}\r\n".encode("ascii") + payload + b"\r\n")
                else:
                    self.wfile.write(payload)
                self.wfile.flush()
            def do_POST(self):
                ln = int(self.headers.get("Content-Length", "0") or "0")
                if ln > 0:
                    self.rfile.read(ln)
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                if mode_name == "chunked":
                    self.send_header("Transfer-Encoding", "chunked")
                self.send_header("Connection", "close")
                self.end_headers()
                if mode_name == "responses_staged":
                    # Frame 1 (t=0ms): response.created (HTTP first byte, no text delta yet)
                    self._emit(b'event: response.created\ndata: {"type":"response.created","response":{"id":"r1","status":"in_progress","output":[]}}\n\n')
                    time.sleep(0.22)
                    # Frame 2 (t~220ms): first meaningful text delta
                    self._emit(b'event: response.output_text.delta\ndata: {"type":"response.output_text.delta","delta":"hello"}\n\n')
                    time.sleep(0.32)
                    # Frame 3 (t~540ms): completion
                    self._emit(b'event: response.completed\ndata: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}\n\n')
                else:
                    self._emit(b'data: {"choices":[{"delta":{"content":"short"}}]}\n\n')
                    time.sleep(0.55)
                    self._emit(b'data: {"choices":[{"delta":{},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n')
                    if mode_name == "chunked":
                        self.wfile.write(b"0\r\n\r\n")
                        self.wfile.flush()

        port = synth.free_port()
        srv = pmeter._ThreadingHTTPServer((synth.HOST, port), StagedSSEHandler)
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            with pmeter.CrossProcessMeterServer() as meter:
                meter.register_batch(batch_id="r3-ttft", pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=5, max_batch_usd=5.0)
                allowed = ("/v1/responses",) if mode_name == "responses_staged" else ("/v1/chat/completions",)
                with pmeter.PilotUpstreamGateway(target_base_url=f"http://{synth.HOST}:{port}", batch_id="r3-ttft", meter=meter, allowed_paths=allowed, require_reservation=False) as gw:
                    t0 = time.monotonic()
                    req = urllib.request.Request(
                        f"{gw.url}{allowed[0]}",
                        data=b'{"model":"m1"}',
                        headers={"Content-Type": "application/json"},
                        method="POST",
                    )
                    with synth.OPENER.open(req, timeout=10) as resp:
                        _ = resp.read1(256)
                        client_first_ms = round((time.monotonic() - t0) * 1000.0, 2)
                        _ = resp.read()
                        client_total_ms = round((time.monotonic() - t0) * 1000.0, 2)
                    rec = gw.snapshot_records()[0]
                    metrics[mode_name] = {
                        "client_first_ms": client_first_ms,
                        "client_total_ms": client_total_ms,
                        "ttfb_ms": rec["ttfb_ms"],
                        "first_text_delta_ms": rec["first_text_delta_ms"],
                        "ttft_ms": rec["ttft_ms"],
                        "total_ms": rec["total_ms"],
                    }
                    if mode_name == "responses_staged":
                        _assert(rec["ttfb_ms"] is not None and rec["ttfb_ms"] < 150.0, f"expected immediate ttfb_ms < 150ms: {metrics[mode_name]}")
                        _assert(rec["first_text_delta_ms"] is not None and 150.0 <= rec["first_text_delta_ms"] < 450.0, f"expected staged first_text_delta_ms in [150, 450): {metrics[mode_name]}")
                        _assert(rec["ttft_ms"] == rec["first_text_delta_ms"], f"ttft_ms must equal first_text_delta_ms: {metrics[mode_name]}")
                        _assert(rec["total_ms"] >= 450.0, f"expected total_ms >= 450ms: {metrics[mode_name]}")
                    else:
                        _assert(client_first_ms < 250.0, f"{mode_name}: client first chunk buffered: {metrics[mode_name]}")
                        _assert(rec["ttfb_ms"] is not None and rec["ttfb_ms"] < 250.0, f"{mode_name}: gw ttfb_ms buffered: {metrics[mode_name]}")
                        _assert(rec["first_text_delta_ms"] is not None and rec["first_text_delta_ms"] < 250.0, f"{mode_name}: gw first_text_delta_ms buffered: {metrics[mode_name]}")
                        _assert(rec["total_ms"] >= 450.0, f"{mode_name}: expected total_ms >= 450ms: {metrics[mode_name]}")
        finally:
            srv.shutdown()
            srv.server_close()

    return {"ok": True, "metrics": metrics}


def test_round4_item1_responses_protocol_id_matching_and_counterexamples() -> dict:
    """Round 4 Item 1: protocol-aware unambiguous (call_id, item.id) host matching + counterexamples."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = questions[1]
    eid = facts["q2"]["evidence_id"]
    quote = facts["q2"]["exact_quote"]
    emo = facts["q2"]["emotion"]
    ev_out = f"EID={eid} {quote} {emo}"
    m0 = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    m1 = {"settled_usd": 0.001, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 2}

    def _responses_fc_sse(calls: list[tuple[str, str, str]]) -> str:
        lines = []
        for idx, (cid, item_id, name) in enumerate(calls):
            lines.append("event: response.output_item.done")
            lines.append("data: " + json.dumps({
                "type": "response.output_item.done",
                "output_index": idx,
                "item": {
                    "id": item_id,
                    "type": "function_call",
                    "status": "completed",
                    "call_id": cid,
                    "name": name,
                    "arguments": "{\"start_floor\":119,\"end_floor\":121}",
                },
            }))
            lines.append("")
        return "\n".join(lines) + "\n"

    def _score_case(*, raw_resp: str, cont_outputs: list[tuple[str, str]] | None, host_returns: list[dict], path: str = "/v1/responses", path_label: str = "bundled_pi") -> dict:
        gw = [{
            "index": 0, "method": "POST", "path": path, "status": 200, "raw_req_bytes": 200,
            "request_body": {
                "input": [{"role": "user", "content": q2["prompt"]}],
                "tools": [{"type": "function", "name": "recall_history", "description": "recall"}],
            } if path == "/v1/responses" else {
                "messages": [{"role": "user", "content": q2["prompt"]}],
                "tools": [{"type": "function", "function": {"name": "recall_history", "description": "recall"}}],
            },
            "raw_resp_text": raw_resp, "ttfb_ms": 1.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 5.0, "error": "",
        }]
        if cont_outputs is not None:
            if path == "/v1/responses":
                cont_body = {"input": [{"type": "function_call_output", "call_id": cid, "output": out} for cid, out in cont_outputs]}
            else:
                cont_body = {"messages": [{"role": "tool", "tool_call_id": cid, "content": out} for cid, out in cont_outputs]}
            gw.append({
                "index": 1, "method": "POST", "path": path, "status": 200, "raw_req_bytes": 250,
                "request_body": cont_body, "raw_resp_text": "",
                "ttfb_ms": 1.0, "first_text_delta_ms": 1.5, "ttft_ms": 1.5, "total_ms": 2.0, "error": "",
            })
        return pilot.score_turn_evidence(
            question=q2, group="C", gateway_records=gw,
            stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": f"{emo} {quote}", "ttft_ms": 10.0, "total_latency_ms": 12.0},
            commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
            meter_before=m0, meter_after=m1, path_label=path_label,
            host_tool_returns=host_returns,
        )

    # 1. Positive: Bundled Pi + Responses composite call_id|item.id
    sc_pi = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1|fc_q2_C_1", "tool_name": "recall_history", "output": ev_out}],
        path_label="bundled_pi",
    )
    _assert(sc_pi["aligned_calls"][0]["host_record_present"] is True, f"bundled_pi composite ID must match: {sc_pi}")
    _assert(sc_pi["aligned_calls"][0]["continuation_carried"] is True, f"bundled_pi continuation must match: {sc_pi}")
    _assert(sc_pi["aligned_calls"][0]["item_id"] == "fc_q2_C_1", f"item_id must be preserved: {sc_pi}")
    _assert(sc_pi["aligned_calls"][0]["host_call_id"] == "q2_C_1|fc_q2_C_1", f"host_call_id must be preserved: {sc_pi}")
    _assert(sc_pi["attribution"] == "found_via_tool", f"expected found_via_tool: {sc_pi['attribution']}")

    # 2. Positive: Direct HTTP + Responses exact call_id
    sc_direct = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": ev_out}],
        path_label="direct_http",
    )
    _assert(sc_direct["aligned_calls"][0]["host_record_present"] is True and sc_direct["attribution"] == "found_via_tool", f"direct_http responses must match: {sc_direct}")

    # 3. Counterexample: mismatched item ID (no naive '|' truncation!)
    sc_bad_item = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1|fc_q2_C_WRONG", "tool_name": "recall_history", "output": ev_out}],
    )
    _assert(sc_bad_item["aligned_calls"][0]["host_record_present"] is False, f"mismatched item.id must be rejected: {sc_bad_item}")
    _assert(sc_bad_item["attribution"] == "guessed_without_evidence", f"mismatched item.id must not be found_via_tool: {sc_bad_item['attribution']}")

    # 4. Counterexample: same prefix, different calls (q2_C_1 vs q2_C_10; no prefix matching!)
    sc_prefix = _score_case(
        raw_resp=_responses_fc_sse([
            ("q2_C_1", "fc_q2_C_1", "recall_history"),
            ("q2_C_10", "fc_q2_C_10", "recall_history"),
        ]),
        cont_outputs=[("q2_C_1", ev_out), ("q2_C_10", "other floor")],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_10|fc_q2_C_10", "tool_name": "recall_history", "output": "other floor"}],
    )
    _assert(sc_prefix["aligned_calls"][0]["call_id"] == "q2_C_1" and sc_prefix["aligned_calls"][0]["host_record_present"] is False, f"q2_C_1 must NOT match q2_C_10: {sc_prefix['aligned_calls']}")
    _assert(sc_prefix["aligned_calls"][1]["call_id"] == "q2_C_10" and sc_prefix["aligned_calls"][1]["host_record_present"] is True, f"q2_C_10 must match exact q2_C_10|fc_q2_C_10: {sc_prefix['aligned_calls']}")
    _assert(sc_prefix["attribution"] == "guessed_without_evidence", f"prefix collision must not credit evidence: {sc_prefix['attribution']}")

    # 5. Counterexample: missing host return (continuation alone must NOT suffice)
    sc_no_host = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[],
    )
    _assert(sc_no_host["aligned_calls"][0]["host_record_present"] is False and sc_no_host["aligned_calls"][0]["continuation_carried"] is True, f"missing host return failed: {sc_no_host}")
    _assert(sc_no_host["attribution"] == "guessed_without_evidence", f"missing host return must not be found_via_tool: {sc_no_host['attribution']}")

    # 6. Counterexample: missing immediate continuation (host return alone must NOT suffice)
    sc_no_cont = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=None,
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1|fc_q2_C_1", "tool_name": "recall_history", "output": ev_out}],
    )
    _assert(sc_no_cont["aligned_calls"][0]["host_record_present"] is True and sc_no_cont["aligned_calls"][0]["continuation_carried"] is False, f"missing continuation failed: {sc_no_cont}")
    _assert(sc_no_cont["attribution"] == "guessed_without_evidence", f"missing continuation must not be found_via_tool: {sc_no_cont['attribution']}")

    # 7. Counterexample: Chat Completions (no item_id) must reject call_id|suffix
    chat_sse = 'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"q2_C_1","type":"function","function":{"name":"recall_history","arguments":"{}"}}]}}]}\n\ndata: [DONE]\n\n'
    sc_chat_pipe = _score_case(
        raw_resp=chat_sse,
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1|fc_q2_C_1", "tool_name": "recall_history", "output": ev_out}],
        path="/v1/chat/completions",
    )
    _assert(sc_chat_pipe["aligned_calls"][0]["host_record_present"] is False, f"chat completions must reject pipe-suffixed host id: {sc_chat_pipe}")

    # 8. Counterexample: tool_name mismatch with exact call_id|item.id
    sc_wrong_tool = _score_case(
        raw_resp=_responses_fc_sse([("q2_C_1", "fc_q2_C_1", "recall_history")]),
        cont_outputs=[("q2_C_1", ev_out)],
        host_returns=[{"turn_id": "Q2:C", "step": 0, "call_id": "q2_C_1|fc_q2_C_1", "tool_name": "card_lore", "output": ev_out}],
    )
    _assert(sc_wrong_tool["aligned_calls"][0]["host_record_present"] is False, f"tool_name mismatch must be rejected: {sc_wrong_tool}")

    return {
        "ok": True,
        "bundled_pi_responses_matched": sc_pi["aligned_calls"][0]["host_record_present"],
        "bundled_pi_responses_attribution": sc_pi["attribution"],
        "direct_responses_matched": sc_direct["aligned_calls"][0]["host_record_present"],
        "mismatched_item_id_rejected": not sc_bad_item["aligned_calls"][0]["host_record_present"],
        "same_prefix_isolated": (not sc_prefix["aligned_calls"][0]["host_record_present"]) and sc_prefix["aligned_calls"][1]["host_record_present"],
        "missing_host_rejected": not sc_no_host["aligned_calls"][0]["host_record_present"],
        "missing_continuation_rejected": not sc_no_cont["aligned_calls"][0]["continuation_carried"],
        "chat_pipe_rejected": not sc_chat_pipe["aligned_calls"][0]["host_record_present"],
        "wrong_tool_name_rejected": not sc_wrong_tool["aligned_calls"][0]["host_record_present"],
    }


def test_round4_item2_turn_level_monotonic_ttft_and_latency(binary: Path, tmp_root: Path) -> dict:
    """Round 4 Item 2: turn-level monotonic chat-entry TTFT & total latency across multi-hop 750ms delay, no-tool, failure-no-body, and SSE heartbeat/tool/empty-delta filtering."""
    # Part A: Direct incremental SSE test on _post_chat_stream (heartbeats, tool_trace, empty/whitespace deltas, delayed body, and error-no-body)
    class ChatSSEMockHandler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        def log_message(self, *args):
            pass
        def do_POST(self):
            ln = int(self.headers.get("Content-Length", "0") or "0")
            body = json.loads(self.rfile.read(ln).decode("utf-8")) if ln > 0 else {}
            mode = body.get("content", "")
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream; charset=utf-8")
            self.send_header("Connection", "close")
            self.end_headers()
            def send_raw(b: bytes):
                self.wfile.write(b)
                self.wfile.flush()
            if mode == "no_body_error":
                send_raw(b": keepalive\n\n")
                send_raw(b'data: {"type":"user_turn","turn":{"id":1}}\n\n')
                send_raw(b'data: {"type":"tool_trace","toolName":"card_lore"}\n\n')
                send_raw(b'data: {"type":"delta","delta":""}\n\n')
                time.sleep(0.12)
                send_raw(b'data: {"type":"error","error":"upstream_failed"}\n\ndata: [DONE]\n\n')
                return
            send_raw(b": keepalive\n\n")
            send_raw(b'data: {"type":"user_turn","turn":{"id":1}}\n\n')
            send_raw(b'data: {"type":"tool_trace","toolName":"card_lore"}\n\n')
            send_raw(b'data: {"type":"heartbeat"}\n\n')
            send_raw(b'data: {"type":"delta","delta":""}\n\n')
            send_raw(b'data: {"type":"delta","delta":"   "}\n\n')
            time.sleep(0.24)
            send_raw(b'data: {"type":"delta","delta":"\xe9\xa6\x96\xe6\xae\xb5\xe6\xad\xa3\xe6\x96\x87"}\n\n')
            time.sleep(0.22)
            send_raw(b'data: {"type":"done","turn":{"content":"\xe9\xa6\x96\xe6\xae\xb5\xe6\xad\xa3\xe6\x96\x87"}}\n\ndata: [DONE]\n\n')

    sse_port = synth.free_port()
    sse_srv = pmeter._ThreadingHTTPServer((synth.HOST, sse_port), ChatSSEMockHandler)
    sse_th = threading.Thread(target=sse_srv.serve_forever, daemon=True)
    sse_th.start()
    try:
        sse_origin = f"http://{synth.HOST}:{sse_port}"
        res_staged = pilot._post_chat_stream(sse_origin, {"sessionId": "s1", "content": "staged"}, headers={}, timeout=10.0)
        _assert(res_staged["ttft_ms"] is not None and 180.0 <= res_staged["ttft_ms"] < 420.0, f"heartbeat/tool/empty-delta must not trigger ttft_ms, and real delta must not buffer to EOF: {res_staged}")
        _assert(res_staged["total_latency_ms"] >= 400.0, f"expected total_latency_ms >= 400ms: {res_staged}")
        _assert(res_staged["ttft_ms"] <= res_staged["total_latency_ms"], f"ttft_ms must be <= total_latency_ms: {res_staged}")

        res_no_body = pilot._post_chat_stream(sse_origin, {"sessionId": "s1", "content": "no_body_error"}, headers={}, timeout=10.0)
        _assert(res_no_body["has_error"] is True, f"expected error on no_body_error: {res_no_body}")
        _assert(res_no_body["ttft_ms"] is None and res_no_body["first_text_delta_ms"] is None, f"no-body error must NOT backfill ttft_ms: {res_no_body}")
        _assert(res_no_body["total_latency_ms"] >= 100.0, f"expected total_latency_ms >= 100ms on no_body_error: {res_no_body}")
    finally:
        sse_srv.shutdown()
        sse_srv.server_close()

    # Part B: End-to-end real pi-tavern /api/chat/stream (Direct Chat):
    #   1) Multi-hop Q3 C with 750ms delay on first tool-call response
    #   2) No-tool Q1 C
    #   3) Failure with no body text (HTTP 500)
    work = tmp_root / "r4_item2_e2e"
    work.mkdir(parents=True, exist_ok=True)
    baseline = harbor.generate_old_harbor_baseline(binary, work / "base", seed=harbor.DEFAULT_PILOT_SEED)
    facts = baseline["facts"]
    q1 = baseline["questions"][0]
    q3 = baseline["questions"][2]
    eval_token = secrets.token_hex(20)
    bound = copy.deepcopy(pilot.DEFAULT_REQUEST_UPPER_BOUND)

    def _run_single_turn(question: dict, group: str, script: list[dict], turn_label: str) -> dict:
        run_dir = work / f"run_{turn_label}"
        shutil.copytree(Path(baseline["snapshots"][question["question_id"]]), run_dir)
        bid = f"r4-lat-{turn_label}"
        tid = f"{question['question_id']}:{group}"
        with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
            mock_up.set_script(script)
            meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=10, max_batch_usd=5.0)
            with pmeter.PilotUpstreamGateway(
                target_base_url=mock_up.url,
                batch_id=bid,
                meter=meter,
                allowed_paths=("/v1/chat/completions",),
                require_reservation=True,
            ) as gw:
                gw.set_active_turn(tid)
                extra_env = {
                    "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                    "PI_TAVERN_W9_METER_URL": meter.url,
                    "PI_TAVERN_W9_METER_TOKEN": meter.token,
                    "PI_TAVERN_W9_PI_API": "openai-completions",
                }
                budget_hdr = json.dumps({
                    "batch_id": bid,
                    "turn_id": tid,
                    "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 10, "max_batch_synthetic_usd": 5.0},
                    "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                    "bound": {**bound, "enforce_payload_bounds": True, "frozen_model": "w9-6-pilot-synth", "frozen_protocol": "openai-completions"},
                })
                with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "models": ["w9-6-pilot-synth"],
                        "idleRollupEnabled": False, "contextRetry": False, "cacheTtlSeconds": 86400,
                        "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW, "magicContextEnabled": True,
                        "hotWindowTurns": harbor.HOT_WINDOW_TURNS, "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                    })
                    sid = question["session_id"]
                    before_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}").get("turns", []) if t.get("role") == "assistant")
                    m_before = meter.snapshot(bid)
                    assert m_before is not None
                    sres = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": question["prompt"], "model": "w9-6-pilot-synth"},
                        headers={
                            pilot.HEADER_EVAL_TOKEN: eval_token,
                            pilot.HEADER_EVAL_GROUP: group,
                            pilot.HEADER_EVAL_BUDGET: budget_hdr,
                        },
                    )
                    m_after = meter.snapshot(bid)
                    assert m_after is not None
                    after_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}").get("turns", []) if t.get("role") == "assistant")
                    zero_arch = harbor.verify_zero_archive_readback(app, run_dir / "data" / "pi-tavern.db", sid, baseline["expected_chapters"])
                return pilot.score_turn_evidence(
                    question=question,
                    group=group,
                    gateway_records=gw.snapshot_records(),
                    gateway_blocked_records=gw.snapshot_blocked_records(),
                    host_tool_returns=meter.tool_returns(bid, tid),
                    stream_result=sres,
                    commit_delta=after_asst - before_asst,
                    zero_archive=zero_arch,
                    mode="rehearsal",
                    meter_before=m_before,
                    meter_after=m_after,
                    path_label="direct_http",
                )

    # 1) Multi-hop Q3 C with 750ms first-packet delay
    q3_script = pilot.build_default_rehearsal_script(q3, "C", facts)
    q3_script[0]["delay_ms"] = 750
    sc_q3_delayed = _run_single_turn(q3, "C", q3_script, "q3_c_750ms")
    _assert(sc_q3_delayed["execution_status"] == "completed" and sc_q3_delayed["attribution"] == "found_via_tool", f"delayed Q3 C must succeed: {sc_q3_delayed}")
    _assert(len(sc_q3_delayed["http_attempts"]) == 4, f"expected 4 per-packet attempts: {sc_q3_delayed['http_attempts']}")
    _assert(sc_q3_delayed["http_attempts"][0]["total_ms"] >= 700.0 and sc_q3_delayed["http_attempts"][0]["ttft_ms"] is None, f"packet 0 per-packet metrics wrong: {sc_q3_delayed['http_attempts'][0]}")
    _assert(sc_q3_delayed["http_attempts"][3]["ttft_ms"] is not None and sc_q3_delayed["http_attempts"][3]["ttft_ms"] < 250.0, f"packet 3 per-packet ttft should remain small: {sc_q3_delayed['http_attempts'][3]}")
    _assert(sc_q3_delayed["ttft_ms"] is not None and sc_q3_delayed["ttft_ms"] >= 750.0, f"turn ttft_ms must include 750ms prior tool wait, got {sc_q3_delayed['ttft_ms']}")
    _assert(sc_q3_delayed["total_latency_ms"] is not None and sc_q3_delayed["ttft_ms"] <= sc_q3_delayed["total_latency_ms"], f"turn ttft_ms must be <= total_latency_ms: {sc_q3_delayed['ttft_ms']} vs {sc_q3_delayed['total_latency_ms']}")
    _assert(sc_q3_delayed["total_latency_ms"] >= sc_q3_delayed["upstream_http_total_latency_ms"], f"turn total_latency_ms must include host wait beyond raw HTTP sum: {sc_q3_delayed['total_latency_ms']} vs {sc_q3_delayed['upstream_http_total_latency_ms']}")

    # 2) No-tool Q1 C
    q1_script = pilot.build_default_rehearsal_script(q1, "C", facts)
    sc_q1_notool = _run_single_turn(q1, "C", q1_script, "q1_c_notool")
    _assert(sc_q1_notool["execution_status"] == "completed" and sc_q1_notool["attribution"] == "natural_no_lookup", f"Q1 C failed: {sc_q1_notool}")
    _assert(sc_q1_notool["ttft_ms"] is not None and sc_q1_notool["ttft_ms"] > 0, f"Q1 C must have positive turn ttft_ms: {sc_q1_notool}")
    _assert(sc_q1_notool["total_latency_ms"] is not None and sc_q1_notool["ttft_ms"] <= sc_q1_notool["total_latency_ms"], f"Q1 C ttft_ms must be <= total_latency_ms: {sc_q1_notool}")

    # 3) Failure with no body text
    sc_fail_nobody = _run_single_turn(q1, "C", [{"type": "http_error", "status": 500, "message": "boom", "delay_ms": 80}], "q1_c_fail_nobody")
    _assert(sc_fail_nobody["execution_status"] == "failed", f"expected failed turn: {sc_fail_nobody}")
    _assert(sc_fail_nobody["ttft_ms"] is None and sc_fail_nobody["first_text_delta_ms"] is None, f"failed turn without body text must have ttft_ms=None (never backfilled): {sc_fail_nobody}")
    _assert(sc_fail_nobody["total_latency_ms"] is not None and sc_fail_nobody["total_latency_ms"] >= 70.0, f"failed turn must record total_latency_ms: {sc_fail_nobody}")

    return {
        "ok": True,
        "sse_staged": {"ttft_ms": res_staged["ttft_ms"], "total_latency_ms": res_staged["total_latency_ms"]},
        "sse_no_body_error": {"ttft_ms": res_no_body["ttft_ms"], "total_latency_ms": res_no_body["total_latency_ms"]},
        "q3_c_750ms": {
            "turn_ttft_ms": sc_q3_delayed["ttft_ms"],
            "turn_total_latency_ms": sc_q3_delayed["total_latency_ms"],
            "upstream_http_total_latency_ms": sc_q3_delayed["upstream_http_total_latency_ms"],
            "per_packet_total_ms": [a["total_ms"] for a in sc_q3_delayed["http_attempts"]],
            "per_packet_ttft_ms": [a["ttft_ms"] for a in sc_q3_delayed["http_attempts"]],
        },
        "q1_c_notool": {"turn_ttft_ms": sc_q1_notool["ttft_ms"], "turn_total_latency_ms": sc_q1_notool["total_latency_ms"]},
        "q1_c_fail_nobody": {"turn_ttft_ms": sc_fail_nobody["ttft_ms"], "turn_total_latency_ms": sc_fail_nobody["total_latency_ms"]},
    }


def test_p6_protocol_runtime_matrix_and_fail_closed(binary: Path, tmp_root: Path) -> dict:
    """P6-1: Verify the exact 7 supported protocol x runtime pairs and fail-closed rejection (0 packets) for all others."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    live_price = {
        "version": "p6-live-price-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "metering_coverage": "verified",
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 8.0,
        "thinking_per_million_usd": 8.0,
        "cache_read_per_million_usd": 0.25,
        "cache_write_per_million_usd": 2.5,
        "surcharge_max_usd": 0.0,
        "require_cost_bound": True,
    }
    bound = copy.deepcopy(pilot.DEFAULT_REQUEST_UPPER_BOUND)

    # All 7 supported combinations must be ready_for_execution in preflight.
    supported = sorted(pmeter.SUPPORTED_PROTOCOL_RUNTIME_PAIRS)
    _assert(len(supported) == 7, f"expected 7 supported combinations, got {len(supported)}: {supported}")
    for proto, rt in supported:
        plan = pmeter.build_frozen_plan(
            mode="preflight",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="p6-model-v1",
            protocol=proto,
            runtime_path_kind=rt,
            endpoint="http://127.0.0.1/loopback",
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=live_price,
            upper_bound=bound,
            max_question_usd=1.0,
            max_batch_usd=5.0,
        )
        _assert(plan["ready_for_execution"] is True, f"supported pair ({proto}, {rt}) must be ready: {plan['blockers']}")

    # Rejected combinations: anthropic-messages + direct_http, mistral-conversations, unknown.
    rejected = [
        ("anthropic-messages", "direct_http"),
        ("mistral-conversations", "direct_http"),
        ("mistral-conversations", "bundled_pi"),
        ("unknown-protocol", "direct_http"),
        ("unknown-protocol", "bundled_pi"),
    ]
    for proto, rt in rejected:
        plan = pmeter.build_frozen_plan(
            mode="preflight",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="p6-model-v1",
            protocol=proto,
            runtime_path_kind=rt,
            endpoint="http://127.0.0.1/loopback",
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=live_price,
            upper_bound=bound,
            max_question_usd=1.0,
            max_batch_usd=5.0,
        )
        _assert(plan["ready_for_execution"] is False, f"rejected pair ({proto}, {rt}) must NOT be ready")

    # Direct HTTP anthropic-messages rehearsal via CLI must fail closed with 0 outbound packets.
    with pilot.RehearsalMockUpstream() as receiver:
        proc = subprocess.run(
            [
                sys.executable,
                str(ROOT / "scripts" / "w9_gated_recall_pilot.py"),
                "--mode", "rehearsal",
                "--protocol", "anthropic-messages",
                "--binary", str(binary),
                "--endpoint", receiver.url,
            ],
            capture_output=True,
            text=True,
        )
        _assert(proc.returncode == 2, f"anthropic-messages direct_http must exit 2: rc={proc.returncode} out={proc.stdout}")
        out_doc = json.loads(proc.stdout)
        _assert(out_doc.get("outbound_requests") == 0 and out_doc.get("blocked_before_send") is True, f"expected 0 outbound: {out_doc}")
        _assert(receiver.received_count == 0, f"receiver got packets on blocked anthropic direct_http: {receiver.received_count}")

    return {"ok": True, "supported_pairs": len(supported), "rejected_pairs_verified": len(rejected)}


def test_p6_google_generative_ai_direct_http_rehearsal_and_ttft(binary: Path, tmp_root: Path) -> dict:
    """P6-2: Full 15-turn Direct HTTP google-generative-ai rehearsal + 750ms first-tool TTFT + thoughtSignature verification."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    gem_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="google-generative-ai",
        runtime_path_kind="direct_http",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
    )

    def _gem_script(question: dict, group: str, facts_obj: dict) -> list[dict]:
        base = pilot.build_default_rehearsal_script(question, group, facts_obj)
        # Attach Gemini thoughtSignature on tool calls and thoughtsTokenCount on usage.
        for step in base:
            if step.get("type") == "tool_calls":
                for c in step.get("calls") or []:
                    c["thought_signature"] = f"sig-{question['question_id']}-{group}-{c['name']}"
            if isinstance(step.get("usage"), dict):
                step["usage"] = {
                    **step["usage"],
                    "thoughtsTokenCount": 12,
                    "cachedContentTokenCount": 100,
                }
        return base

    with pilot.RehearsalMockUpstream() as mock_up:
        res_gem = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "p6_gemini_rehearsal_out",
            frozen_plan=gem_plan,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-gemini-synthetic",
            rehearsal_upstream=mock_up,
            script_provider=_gem_script,
        )
        req_paths = list(mock_up.received_paths)
        req_queries = list(mock_up.received_queries)
        req_headers = list(mock_up.received_headers)
        req_out_limits = list(mock_up.received_max_output_tokens)

    _assert(res_gem["ok"] is True, f"google-generative-ai 15-turn rehearsal failed: {res_gem['aborted_reason']} / {res_gem['batch_failures']}")
    want_path = "/v1beta/models/w9-6-pilot-synth:streamGenerateContent"
    _assert(len(req_paths) == 30 and all(p == want_path for p in req_paths), f"expected 30 Gemini packets to {want_path}, got {set(req_paths)} ({len(req_paths)})")
    _assert(all("alt=sse" in q and "key=" not in q.lower() for q in req_queries), f"expected alt=sse and no key= in query: {set(req_queries)}")
    _assert(all(h.get("x-goog-api-key") == "sk-w9-6-gemini-synthetic" for h in req_headers), "gateway must inject x-goog-api-key")
    _assert(all(not any(k.startswith("x-pi-tavern-w9-") for k in h.keys()) for h in req_headers), "gateway must strip X-Pi-Tavern-W9-* headers")
    _assert(all(isinstance(v, int) and 0 < v <= 1024 for v in req_out_limits), f"expected 0 < maxOutputTokens <= 1024, got {set(req_out_limits)}")

    _assert_old_harbor_15_turn_evidence(res_gem, "google-generative-ai", "direct_http", len(req_paths))
    bm = res_gem["summary"]["batch_meter_summary"]
    _assert(bm["reserved_http"] == 30 and bm["settled_count"] == 30, f"expected 30/30 reserves/settles: {bm}")
    turns = res_gem["summary"]["turns"]
    _assert(len(turns) == 15, f"expected 15 turns, got {len(turns)}")
    commits = sum(int(t.get("commit_count") or 0) for t in turns)
    _assert(commits == 15, f"expected 15 commits on Gemini, got {commits}")
    for t in turns:
        _assert(t["execution_status"] == "completed", f"turn failed: {t['question_id']}/{t['group']}: {t.get('failure_reason')}")
        _assert(t["forbidden_hits_count"] == 0, f"forbidden leak in {t['question_id']}/{t['group']}")
        sim_u = t["usage"]["simulated_usage"]
        _assert(sim_u["thinking_included_in_output"] is False, f"Gemini thinking_included_in_output must be False: {sim_u}")
        _assert(sim_u["thinking_tokens"] >= 12, f"Gemini thoughtsTokenCount must be reported: {sim_u}")
        _assert(sim_u["billable_output_tokens"] == sim_u["visible_output_tokens"] + sim_u["thinking_tokens"], f"Gemini billable_output must equal candidates+thoughts: {sim_u}")
        if t["question_id"] in ("Q2", "Q3", "Q4"):
            if t["group"] in ("C", "D"):
                _assert(t["attribution"] == "found_via_tool", f"expected found_via_tool for {t['question_id']}/{t['group']}, got {t['attribution']}")
            else:
                _assert(t["attribution"] in ("found_via_tool", "already_in_first_packet"), f"unexpected attribution for {t['question_id']}/{t['group']}: {t['attribution']}")
            _assert(all(c.get("thought_signature_sha256") for c in t["aligned_calls"]), f"expected thought_signature_sha256 on Gemini tool calls: {t['aligned_calls']}")
        elif t["question_id"] == "Q5":
            _assert(t["attribution"] == "no_tool_capability_clean" and t["declared_tools_count"] == 0, f"Q5 strict view mismatch: {t}")

    # Gemini 750ms first-tool wait turn-level TTFT check on Q2.
    baseline = harbor.generate_old_harbor_baseline(
        binary, tmp_root / "p6_gem_ttft_base", seed=harbor.DEFAULT_PILOT_SEED, context_window=harbor.CONFIGURED_CONTEXT_WINDOW
    )
    q2 = next(q for q in baseline["questions"] if q["question_id"] == "Q2")
    q2_snap = Path(baseline["snapshots"]["Q2"])
    eval_token = secrets.token_hex(16)
    with pilot.RehearsalMockUpstream() as mock_ttft, pmeter.CrossProcessMeterServer() as meter:
        bid = "p6-gem-ttft-batch"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=10, max_batch_usd=5.0)
        q2_script = _gem_script(q2, "C", baseline["facts"])
        q2_script[0]["delay_ms"] = 750
        mock_ttft.set_script(q2_script)
        with pmeter.PilotUpstreamGateway(
            target_base_url=mock_ttft.url,
            batch_id=bid,
            meter=meter,
            api_key="sk-w9-6-gemini-ttft",
            allowed_paths=pilot._allowed_paths_for_protocol("google-generative-ai", "w9-6-pilot-synth"),
            frozen_plan=gem_plan,
            require_reservation=True,
        ) as gw:
            gw.set_active_turn("Q2:C")
            run_dir = tmp_root / "p6_gem_ttft_run"
            shutil.copytree(q2_snap, run_dir)
            enforced_bound = {
                **pilot.DEFAULT_REQUEST_UPPER_BOUND,
                "enforce_payload_bounds": True,
                "frozen_model": "w9-6-pilot-synth",
                "frozen_protocol": "google-generative-ai",
            }
            budget_hdr = json.dumps({
                "batch_id": bid,
                "turn_id": "Q2:C",
                "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 10, "max_batch_synthetic_usd": 5.0},
                "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                "bound": enforced_bound,
            })
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
                "PI_TAVERN_W9_PI_API": "google-generative-ai",
            }
            with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                app.api("settings", {
                    "runtimeMode": "direct",
                    "providerType": "gemini",
                    "baseUrl": f"{gw.url}/v1beta",
                    "apiKey": "w9-gateway-managed",
                    "defaultModel": "w9-6-pilot-synth",
                    "models": ["w9-6-pilot-synth"],
                    "idleRollupEnabled": False,
                    "contextRetry": False,
                    "cacheTtlSeconds": 86400,
                    "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                    "magicContextEnabled": True,
                    "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                    "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                })
                mb = meter.snapshot(bid)
                assert mb is not None
                sres = pilot._post_chat_stream(
                    app.origin,
                    {"sessionId": q2["session_id"], "content": q2["prompt"], "model": "w9-6-pilot-synth"},
                    headers={pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
                )
                ma = meter.snapshot(bid)
                assert ma is not None
            sc_ttft = pilot.score_turn_evidence(
                question=q2,
                group="C",
                gateway_records=gw.snapshot_records(),
                gateway_blocked_records=gw.snapshot_blocked_records(),
                host_tool_returns=meter.tool_returns(bid, "Q2:C"),
                stream_result=sres,
                commit_delta=1,
                zero_archive={"ok": True},
                mode="rehearsal",
                meter_before=mb,
                meter_after=ma,
                path_label="direct_http",
                protocol="google-generative-ai",
            )
    _assert(sc_ttft["execution_status"] == "completed" and sc_ttft["attribution"] == "found_via_tool", f"Gemini 750ms TTFT turn failed: {sc_ttft}")
    _assert(sc_ttft["ttft_ms"] is not None and sc_ttft["ttft_ms"] >= 700.0, f"Gemini turn ttft_ms must include 750ms tool wait: {sc_ttft['ttft_ms']}")
    _assert(sc_ttft["ttft_ms"] <= sc_ttft["total_latency_ms"], f"Gemini ttft_ms must be <= total_latency_ms: {sc_ttft}")

    # Counterexample: Gemini thoughtSignature dropped in continuation -> execution_failed.
    fake_sig_records = [
        {
            "index": 0, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 120,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q2"}]}], "tools": [{"functionDeclarations": [{"name": "recall_history"}]}]},
            "raw_resp_text": 'data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"g1","name":"recall_history","args":{"start_floor":119}},"thoughtSignature":"opaque-sig-abc"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20}}\n\n',
            "ttfb_ms": 5.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 10.0, "error": "",
        },
        {
            "index": 1, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 220,
            "request_body": {
                "contents": [
                    {"role": "user", "parts": [{"text": "Q2"}]},
                    {"role": "model", "parts": [{"functionCall": {"id": "g1", "name": "recall_history", "args": {"start_floor": 119}}}]},  # missing thoughtSignature!
                    {"role": "user", "parts": [{"functionResponse": {"id": "g1", "name": "recall_history", "response": {"output": f"{baseline['facts']['q2']['exact_quote']} {baseline['facts']['q2']['emotion']}"}}}]},
                ],
            },
            "raw_resp_text": f'data: {{"candidates":[{{"content":{{"role":"model","parts":[{{"text":"{baseline["facts"]["q2"]["exact_quote"]} {baseline["facts"]["q2"]["emotion"]}"}}]}},"finishReason":"STOP"}}],"usageMetadata":{{"promptTokenCount":150,"candidatesTokenCount":30}}}}\n\n',
            "ttfb_ms": 5.0, "first_text_delta_ms": 6.0, "ttft_ms": 6.0, "total_ms": 12.0, "error": "",
        },
    ]
    zero_m = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    sc_bad_sig = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=fake_sig_records,
        host_tool_returns=[{"step": 0, "call_id": "g1", "tool_name": "recall_history", "output": f"{baseline['facts']['q2']['exact_quote']} {baseline['facts']['q2']['emotion']}"}],
        stream_result={"has_done": True, "has_error": False, "final_text": f"{baseline['facts']['q2']['exact_quote']} {baseline['facts']['q2']['emotion']}", "ttft_ms": 20.0, "total_latency_ms": 25.0},
        commit_delta=1, zero_archive={"ok": True}, mode="rehearsal", meter_before=zero_m, meter_after={**zero_m, "reserved_http": 2}, path_label="direct_http", protocol="google-generative-ai",
    )
    _assert(sc_bad_sig["execution_status"] == "failed", f"missing thoughtSignature must fail turn: {sc_bad_sig}")
    _assert(any("thought_signature_not_preserved" in e for e in sc_bad_sig["protocol_errors"]), f"expected thought_signature_not_preserved: {sc_bad_sig['protocol_errors']}")

    return {"ok": True, "gemini_packets": len(req_paths), "gemini_commits": commits, "gemini_750ms_ttft_ms": sc_ttft["ttft_ms"]}


def test_p6_idless_gemini_unique_pairing_and_counterexamples() -> dict:
    """P6-3: ID-less Gemini unique pairing (singleton + same-name parallel ordered) vs out-of-order/missing counterexamples."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = next(q for q in questions if q["question_id"] == "Q2")
    ev_a = facts["q2"]["exact_quote"]
    ev_b = facts["q2"]["emotion"]
    want_path = "/v1beta/models/gemini-test:streamGenerateContent"
    zero_m = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    sres_ok = {"has_done": True, "has_error": False, "final_text": f"原话：{ev_a}，神情：{ev_b}", "ttft_ms": 15.0, "total_latency_ms": 20.0}

    def _run_case(calls_parts: list[dict], host_rets: list[dict], cont_resps: list[dict]) -> dict:
        recs = [
            {
                "index": 0, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 120,
                "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q2"}]}], "tools": [{"functionDeclarations": [{"name": "recall_history"}]}]},
                "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": calls_parts}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 100, "candidatesTokenCount": 20}}, ensure_ascii=False) + "\n\n",
                "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
            },
            {
                "index": 1, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 220,
                "request_body": {
                    "contents": [
                        {"role": "user", "parts": [{"text": "Q2"}]},
                        {"role": "model", "parts": calls_parts},
                        {"role": "user", "parts": [{"functionResponse": r} for r in cont_resps]},
                    ],
                },
                "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": sres_ok["final_text"]}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 140, "candidatesTokenCount": 30}}, ensure_ascii=False) + "\n\n",
                "ttfb_ms": 4.0, "first_text_delta_ms": 5.0, "ttft_ms": 5.0, "total_ms": 9.0, "error": "",
            },
        ]
        return pilot.score_turn_evidence(
            question=q2, group="C", gateway_records=recs, host_tool_returns=host_rets,
            stream_result=sres_ok, commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
            meter_before=zero_m, meter_after={**zero_m, "reserved_http": 2}, path_label="direct_http", protocol="google-generative-ai",
        )

    # 1. Singleton ID-less call -> uniquely paired -> found_via_tool.
    sc_single = _run_case(
        [{"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_single["attribution"] == "found_via_tool", f"singleton ID-less Gemini must be found_via_tool: {sc_single}")
    _assert(sc_single["aligned_calls"][0]["unique_pairing_verified"] is True, f"expected unique_pairing_verified: {sc_single['aligned_calls']}")

    # 2. Same-name parallel ID-less calls in EXACT order -> uniquely paired -> found_via_tool.
    sc_par_ok = _run_case(
        [
            {"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}},
            {"functionCall": {"name": "recall_history", "args": {"start_floor": 120}}},
        ],
        [
            {"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"floor119:{ev_a}"},
            {"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"floor120:{ev_b}"},
        ],
        [
            {"name": "recall_history", "response": {"output": f"floor119:{ev_a}"}},
            {"name": "recall_history", "response": {"output": f"floor120:{ev_b}"}},
        ],
    )
    _assert(sc_par_ok["attribution"] == "found_via_tool", f"ordered parallel ID-less Gemini must be found_via_tool: {sc_par_ok}")

    # 3. Same-name parallel ID-less calls OUT-OF-ORDER (swapped in continuation) -> REJECTED!
    sc_par_swap = _run_case(
        [
            {"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}},
            {"functionCall": {"name": "recall_history", "args": {"start_floor": 120}}},
        ],
        [
            {"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"floor119:{ev_a}"},
            {"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"floor120:{ev_b}"},
        ],
        [
            {"name": "recall_history", "response": {"output": f"floor120:{ev_b}"}},
            {"name": "recall_history", "response": {"output": f"floor119:{ev_a}"}},
        ],
    )
    _assert(sc_par_swap["attribution"] == "guessed_without_evidence", f"swapped same-name parallel ID-less must NOT credit found_via_tool: {sc_par_swap}")
    _assert(all(c["unique_pairing_verified"] is False for c in sc_par_swap["aligned_calls"]), f"swapped calls must be rejected: {sc_par_swap['aligned_calls']}")

    # 4. Missing host return -> REJECTED!
    sc_missing_host = _run_case(
        [{"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}}],
        [],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_missing_host["attribution"] == "guessed_without_evidence", f"missing host return must NOT credit found_via_tool: {sc_missing_host}")

    # --- Source-ID + Host-ID present, adjacent Gemini continuation omits functionResponse.id (Bundled Pi / pi-ai < Gemini 3) ---
    # 5. Singleton source-ID + host-ID + ID-less continuation exact match -> found_via_tool.
    sc_pi_gem_single = _run_case(
        [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_pi_gem_single["attribution"] == "found_via_tool", f"Pi Gemini source-ID + ID-less continuation must be found_via_tool: {sc_pi_gem_single}")
    _assert(
        sc_pi_gem_single["aligned_calls"][0]["pairing_mode"] == "source_id_host_unique_idless_continuation"
        and sc_pi_gem_single["aligned_calls"][0]["unique_pairing_verified"] is True
        and sc_pi_gem_single["aligned_calls"][0]["host_call_id"] == "q2_C_1",
        f"unexpected Pi Gemini singleton aligned_calls: {sc_pi_gem_single['aligned_calls']}",
    )

    # 6. Same-name parallel source-ID + host-ID + ID-less continuation in exact order -> found_via_tool.
    sc_pi_gem_par_ok = _run_case(
        [
            {"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}},
            {"functionCall": {"id": "q2_C_2", "name": "recall_history", "args": {"start_floor": 120}}},
        ],
        [
            {"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"floor119:{ev_a}"},
            {"step": 0, "call_id": "q2_C_2", "tool_name": "recall_history", "output": f"floor120:{ev_b}"},
        ],
        [
            {"name": "recall_history", "response": {"output": f"floor119:{ev_a}"}},
            {"name": "recall_history", "response": {"output": f"floor120:{ev_b}"}},
        ],
    )
    _assert(sc_pi_gem_par_ok["attribution"] == "found_via_tool", f"Pi Gemini ordered parallel must be found_via_tool: {sc_pi_gem_par_ok}")
    _assert(all(c["unique_pairing_verified"] is True for c in sc_pi_gem_par_ok["aligned_calls"]), f"ordered parallel must verify: {sc_pi_gem_par_ok['aligned_calls']}")

    # 7. Counterexample: explicit WRONG continuation ID must NEVER be downgraded to ID-less!
    sc_wrong_cont_id = _run_case(
        [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"id": "q2_C_WRONG", "name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_wrong_cont_id["attribution"] == "guessed_without_evidence", f"explicit wrong continuation ID must NOT be downgraded: {sc_wrong_cont_id}")
    _assert(
        sc_wrong_cont_id["aligned_calls"][0]["unique_pairing_verified"] is False
        and sc_wrong_cont_id["aligned_calls"][0]["pairing_rejection_reason"] == "explicit_wrong_continuation_id",
        f"expected explicit_wrong_continuation_id: {sc_wrong_cont_id['aligned_calls']}",
    )

    # 8. Counterexample: same-name parallel source-ID calls with SWAPPED ID-less continuations -> REJECTED!
    sc_pi_gem_par_swap = _run_case(
        [
            {"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}},
            {"functionCall": {"id": "q2_C_2", "name": "recall_history", "args": {"start_floor": 120}}},
        ],
        [
            {"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"floor119:{ev_a}"},
            {"step": 0, "call_id": "q2_C_2", "tool_name": "recall_history", "output": f"floor120:{ev_b}"},
        ],
        [
            {"name": "recall_history", "response": {"output": f"floor120:{ev_b}"}},
            {"name": "recall_history", "response": {"output": f"floor119:{ev_a}"}},
        ],
    )
    _assert(sc_pi_gem_par_swap["attribution"] == "guessed_without_evidence", f"swapped Pi Gemini parallel must NOT credit: {sc_pi_gem_par_swap}")
    _assert(all(c["unique_pairing_verified"] is False for c in sc_pi_gem_par_swap["aligned_calls"]), f"swapped parallel must fail: {sc_pi_gem_par_swap['aligned_calls']}")

    # 9. Counterexample: AMBIGUITY — identical outputs on same-name parallel calls without continuation IDs -> REJECTED!
    sc_pi_gem_ambig_same = _run_case(
        [
            {"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}},
            {"functionCall": {"id": "q2_C_2", "name": "recall_history", "args": {"start_floor": 119}}},
        ],
        [
            {"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"},
            {"step": 0, "call_id": "q2_C_2", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"},
        ],
        [
            {"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}},
            {"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}},
        ],
    )
    _assert(sc_pi_gem_ambig_same["attribution"] == "guessed_without_evidence", f"ambiguous identical parallel outputs must NOT credit: {sc_pi_gem_ambig_same}")
    _assert(
        all(c["pairing_rejection_reason"] == "ambiguous_identical_parallel_outputs" for c in sc_pi_gem_ambig_same["aligned_calls"]),
        f"expected ambiguous_identical_parallel_outputs: {sc_pi_gem_ambig_same['aligned_calls']}",
    )

    # 10. Counterexample: AMBIGUITY — extra duplicate ID-less continuation response for 1 call -> REJECTED!
    sc_pi_gem_ambig_extra = _run_case(
        [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [
            {"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}},
            {"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}},
        ],
    )
    _assert(sc_pi_gem_ambig_extra["attribution"] == "guessed_without_evidence", f"duplicate continuation response must NOT credit: {sc_pi_gem_ambig_extra}")

    # 11. Counterexample: source ID present, MISSING host record (even if an ID-less/wrong-ID host record exists!) -> REJECTED!
    sc_src_id_wrong_host = _run_case(
        [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_src_id_wrong_host["attribution"] == "guessed_without_evidence", f"source ID must strictly verify host ID (never fall back to ID-less host): {sc_src_id_wrong_host}")
    _assert(
        sc_src_id_wrong_host["aligned_calls"][0]["pairing_rejection_reason"] == "missing_host_record_for_source_id",
        f"expected missing_host_record_for_source_id: {sc_src_id_wrong_host['aligned_calls']}",
    )

    # 12. Counterexample: MISSING continuation response (and stale prior-step response must NOT leak!) -> REJECTED!
    stale_cont_recs = [
        {
            "index": 0, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 120,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q2"}]}], "tools": [{"functionDeclarations": [{"name": "recall_history"}]}]},
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 100, "candidatesTokenCount": 20}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
        },
        {
            "index": 1, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 220,
            "request_body": {
                "contents": [
                    {"role": "user", "parts": [{"text": "Q2"}]},
                    # Earlier stale functionResponse BEFORE the latest model functionCall:
                    {"role": "user", "parts": [{"functionResponse": {"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}}]},
                    {"role": "model", "parts": [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}]},
                    {"role": "user", "parts": [{"text": "continue without functionResponse"}]},
                ],
            },
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": sres_ok["final_text"]}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 140, "candidatesTokenCount": 30}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": 5.0, "ttft_ms": 5.0, "total_ms": 9.0, "error": "",
        },
    ]
    sc_missing_cont = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=stale_cont_recs,
        host_tool_returns=[{"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        stream_result=sres_ok, commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=zero_m, meter_after={**zero_m, "reserved_http": 2}, path_label="direct_http", protocol="google-generative-ai",
    )
    _assert(sc_missing_cont["attribution"] == "guessed_without_evidence", f"missing continuation response must NOT inherit stale response: {sc_missing_cont}")
    _assert(
        sc_missing_cont["aligned_calls"][0]["pairing_rejection_reason"] == "missing_continuation_response",
        f"expected missing_continuation_response: {sc_missing_cont['aligned_calls']}",
    )

    # 13. Counterexample: CONTENT MISMATCH (same tool name + BOTH contain expected answer terms, but bytes differ!) -> REJECTED!
    sc_content_mismatch = _run_case(
        [{"functionCall": {"id": "q2_C_1", "name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 0, "call_id": "q2_C_1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b} [host-exact]"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b} [tampered]"}}],
    )
    _assert(sc_content_mismatch["attribution"] == "guessed_without_evidence", f"content mismatch must NOT pass by tool name or answer hit: {sc_content_mismatch}")
    _assert(
        sc_content_mismatch["aligned_calls"][0]["pairing_rejection_reason"] == "idless_host_continuation_mismatch",
        f"expected idless_host_continuation_mismatch: {sc_content_mismatch['aligned_calls']}",
    )

    # 14. Counterexample: non-Gemini protocol (openai-completions) omitting continuation tool_call_id -> REJECTED!
    chat_missing_cont_id_recs = [
        {
            "index": 0, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 120,
            "request_body": {"messages": [{"role": "user", "content": "Q2"}], "tools": [{"type": "function", "function": {"name": "recall_history"}}]},
            "raw_resp_text": 'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"chat_c1","type":"function","function":{"name":"recall_history","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}\n\ndata: [DONE]\n\n',
            "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
        },
        {
            "index": 1, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 220,
            "request_body": {"messages": [{"role": "user", "content": "Q2"}, {"role": "tool", "name": "recall_history", "content": f"{ev_a} {ev_b}"}]},
            "raw_resp_text": 'data: ' + json.dumps({"choices": [{"delta": {"content": sres_ok["final_text"]}, "finish_reason": "stop"}]}, ensure_ascii=False) + '\n\ndata: [DONE]\n\n',
            "ttfb_ms": 4.0, "first_text_delta_ms": 5.0, "ttft_ms": 5.0, "total_ms": 9.0, "error": "",
        },
    ]
    sc_chat_no_cont_id = pilot.score_turn_evidence(
        question=q2, group="C", gateway_records=chat_missing_cont_id_recs,
        host_tool_returns=[{"step": 0, "call_id": "chat_c1", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        stream_result=sres_ok, commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=zero_m, meter_after={**zero_m, "reserved_http": 2}, path_label="direct_http", protocol="openai-completions",
    )
    _assert(sc_chat_no_cont_id["attribution"] == "guessed_without_evidence", f"non-Gemini protocol must NEVER use ID-less continuation fallback: {sc_chat_no_cont_id}")

    # 15. Strict 0-based step counterexamples: wrong step (step=1 for step_idx=0), missing step, and step=0 MUST NOT be a wildcard for step_idx=1!
    sc_wrong_step_1 = _run_case(
        [{"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}}],
        [{"step": 1, "call_id": "", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_wrong_step_1["attribution"] == "guessed_without_evidence", f"wrong host step (1 for step_idx=0) must be rejected: {sc_wrong_step_1}")
    _assert(
        sc_wrong_step_1["aligned_calls"][0]["pairing_rejection_reason"] == "idless_host_count_mismatch:calls=1,host=0",
        f"expected idless_host_count_mismatch for wrong step: {sc_wrong_step_1['aligned_calls']}",
    )

    sc_missing_step = _run_case(
        [{"functionCall": {"name": "recall_history", "args": {"start_floor": 119}}}],
        [{"call_id": "", "tool_name": "recall_history", "output": f"{ev_a} {ev_b}"}],
        [{"name": "recall_history", "response": {"output": f"{ev_a} {ev_b}"}}],
    )
    _assert(sc_missing_step["attribution"] == "guessed_without_evidence", f"missing host step must be rejected: {sc_missing_step}")
    _assert(
        sc_missing_step["aligned_calls"][0]["pairing_rejection_reason"] == "idless_host_count_mismatch:calls=1,host=0",
        f"expected idless_host_count_mismatch for missing step: {sc_missing_step['aligned_calls']}",
    )

    # 16. Multi-hop (3-hop) both-sides ID-less positive (steps 0/1/2) AND negative (step=0 must NOT match step_idx=1!)
    q3 = next(q for q in questions if q["question_id"] == "Q3")
    q3_org = facts["q3"]["organization"]
    q3_prom = facts["q3"]["promise"]
    q3_final = f"这是『{q3_org}』的信物，旧约『{q3_prom}』。"
    q3_sres = {"has_done": True, "has_error": False, "final_text": q3_final, "ttft_ms": 15.0, "total_latency_ms": 25.0}
    hop0_out = f"lore:{q3_org}"
    hop1_out = f"search:{q3_org} -> {facts['q3']['workspace_doc']}"
    hop2_out = f"read:{q3_org} | {q3_prom}"
    q3_recs = [
        {
            "index": 0, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 120,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q3"}]}], "tools": [{"functionDeclarations": [{"name": "card_lore"}, {"name": "workspace_search"}, {"name": "workspace_read"}]}]},
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"name": "card_lore", "args": {"query": "徽章"}}}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 100, "candidatesTokenCount": 15}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
        },
        {
            "index": 1, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 180,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q3"}]}, {"role": "model", "parts": [{"functionCall": {"name": "card_lore", "args": {"query": "徽章"}}}]}, {"role": "user", "parts": [{"functionResponse": {"name": "card_lore", "response": {"output": hop0_out}}}]}]},
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"name": "workspace_search", "args": {"query": q3_org}}}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 120, "candidatesTokenCount": 15}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
        },
        {
            "index": 2, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 240,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q3"}]}, {"role": "model", "parts": [{"functionCall": {"name": "workspace_search", "args": {"query": q3_org}}}]}, {"role": "user", "parts": [{"functionResponse": {"name": "workspace_search", "response": {"output": hop1_out}}}]}]},
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"functionCall": {"name": "workspace_read", "args": {"path": facts["q3"]["workspace_doc"]}}}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 140, "candidatesTokenCount": 15}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": None, "ttft_ms": None, "total_ms": 8.0, "error": "",
        },
        {
            "index": 3, "method": "POST", "path": want_path, "status": 200, "raw_req_bytes": 300,
            "request_body": {"contents": [{"role": "user", "parts": [{"text": "Q3"}]}, {"role": "model", "parts": [{"functionCall": {"name": "workspace_read", "args": {"path": facts["q3"]["workspace_doc"]}}}]}, {"role": "user", "parts": [{"functionResponse": {"name": "workspace_read", "response": {"output": hop2_out}}}]}]},
            "raw_resp_text": "data: " + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": q3_final}]}, "finishReason": "STOP"}], "usageMetadata": {"promptTokenCount": 160, "candidatesTokenCount": 25}}, ensure_ascii=False) + "\n\n",
            "ttfb_ms": 4.0, "first_text_delta_ms": 5.0, "ttft_ms": 5.0, "total_ms": 9.0, "error": "",
        },
    ]
    sc_3hop_ok = pilot.score_turn_evidence(
        question=q3, group="C", gateway_records=q3_recs,
        host_tool_returns=[
            {"step": 0, "call_id": "gem_call_1", "tool_name": "card_lore", "output": hop0_out},
            {"step": 1, "call_id": "gem_call_2", "tool_name": "workspace_search", "output": hop1_out},
            {"step": 2, "call_id": "gem_call_3", "tool_name": "workspace_read", "output": hop2_out},
        ],
        stream_result=q3_sres, commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=zero_m, meter_after={**zero_m, "reserved_http": 4}, path_label="direct_http", protocol="google-generative-ai",
    )
    _assert(sc_3hop_ok["attribution"] == "found_via_tool", f"3-hop ID-less Gemini (steps 0/1/2) must be found_via_tool: {sc_3hop_ok}")
    _assert(
        [c["step"] for c in sc_3hop_ok["aligned_calls"]] == [0, 1, 2]
        and all(c["unique_pairing_verified"] is True for c in sc_3hop_ok["aligned_calls"]),
        f"3-hop ID-less aligned_calls must verify all 3 steps 0/1/2: {sc_3hop_ok['aligned_calls']}",
    )

    # Counterexample: step=0 on hops 1 & 2 MUST NOT act as an arbitrary-step wildcard!
    sc_3hop_zero_wildcard = pilot.score_turn_evidence(
        question=q3, group="C", gateway_records=q3_recs,
        host_tool_returns=[
            {"step": 0, "call_id": "gem_call_1", "tool_name": "card_lore", "output": hop0_out},
            {"step": 0, "call_id": "gem_call_2", "tool_name": "workspace_search", "output": hop1_out},
            {"step": 0, "call_id": "gem_call_3", "tool_name": "workspace_read", "output": hop2_out},
        ],
        stream_result=q3_sres, commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
        meter_before=zero_m, meter_after={**zero_m, "reserved_http": 4}, path_label="direct_http", protocol="google-generative-ai",
    )
    _assert(sc_3hop_zero_wildcard["aligned_calls"][0]["unique_pairing_verified"] is True, f"hop 0 should match step=0: {sc_3hop_zero_wildcard['aligned_calls']}")
    _assert(
        sc_3hop_zero_wildcard["aligned_calls"][1]["unique_pairing_verified"] is False
        and sc_3hop_zero_wildcard["aligned_calls"][2]["unique_pairing_verified"] is False,
        f"step=0 must NEVER act as a wildcard for step_idx=1 or 2: {sc_3hop_zero_wildcard['aligned_calls']}",
    )
    _assert(sc_3hop_zero_wildcard["attribution"] == "guessed_without_evidence", f"3-hop with wrong step=0 on hops 1/2 must NOT credit found_via_tool: {sc_3hop_zero_wildcard}")

    return {
        "ok": True,
        "singleton_ok": True,
        "parallel_ordered_ok": True,
        "parallel_swapped_rejected": True,
        "missing_host_rejected": True,
        "pi_gemini_source_id_idless_cont_ok": True,
        "pi_gemini_parallel_ordered_ok": True,
        "explicit_wrong_cont_id_rejected": True,
        "pi_gemini_parallel_swapped_rejected": True,
        "ambiguous_parallel_and_duplicate_rejected": True,
        "source_id_host_strict_rejected": True,
        "missing_and_stale_continuation_rejected": True,
        "content_mismatch_rejected": True,
        "non_gemini_idless_cont_rejected": True,
    }


def test_p6_anthropic_and_gemini_protocol_checks_and_gateway() -> dict:
    """P6-4: Per-protocol SSE parsing (no Chat fallback), terminal/truncation/error checks, and Anthropic gateway forwarding."""
    # 1. No Chat fallback when protocol is google-generative-ai or anthropic-messages.
    chat_sse = 'data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n'
    p_gem_wrong = pilot._parse_upstream_sse_response(chat_sse, protocol="google-generative-ai")
    p_anth_wrong = pilot._parse_upstream_sse_response(chat_sse, protocol="anthropic-messages")
    _assert(p_gem_wrong["terminal_ok"] is False and p_gem_wrong["content"] == "", f"Gemini parser must not fall back to Chat: {p_gem_wrong}")
    _assert(p_anth_wrong["terminal_ok"] is False and p_anth_wrong["content"] == "", f"Anthropic parser must not fall back to Chat: {p_anth_wrong}")

    # 2. Anthropic tool_use + thinking ignored for visible content + merged usage.
    anth_sse = "\n".join([
        'event: message_start',
        'data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","usage":{"input_tokens":200,"cache_read_input_tokens":50,"cache_creation_input_tokens":30,"output_tokens":0}}}',
        '',
        'event: content_block_start',
        'data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}',
        '',
        'event: content_block_delta',
        'data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hidden thoughts"}}',
        '',
        'event: content_block_stop',
        'data: {"type":"content_block_stop","index":0}',
        '',
        'event: content_block_start',
        'data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01","name":"card_lore","input":{}}}',
        '',
        'event: content_block_delta',
        'data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\\"query\\":\\"银色徽章\\"}"}}',
        '',
        'event: content_block_stop',
        'data: {"type":"content_block_stop","index":1}',
        '',
        'event: message_delta',
        'data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":45}}',
        '',
        'event: message_stop',
        'data: {"type":"message_stop"}',
        '',
    ])
    p_anth = pilot._parse_upstream_sse_response(anth_sse, protocol="anthropic-messages")
    _assert(p_anth["terminal_ok"] is True and p_anth["finish_reason"] == "tool_use", f"Anthropic tool_use parse failed: {p_anth}")
    _assert(p_anth["content"] == "", f"Anthropic thinking must not leak into visible content: {p_anth}")
    _assert(len(p_anth["tool_calls"]) == 1 and p_anth["tool_calls"][0]["call_id"] == "toolu_01" and p_anth["tool_calls"][0]["name"] == "card_lore", f"Anthropic tool_use mismatch: {p_anth['tool_calls']}")
    _assert(p_anth["usage"]["input_tokens"] == 200 and p_anth["usage"]["output_tokens"] == 45 and p_anth["usage"]["cache_read_input_tokens"] == 50, f"Anthropic merged usage mismatch: {p_anth['usage']}")

    # 3. Truncation & stream errors detected across protocols.
    gem_trunc = pilot._parse_upstream_sse_response('data: {"candidates":[{"content":{"role":"model","parts":[{"text":"cut"}]},"finishReason":"MAX_TOKENS"}]}\n\n', protocol="google-generative-ai")
    _assert(gem_trunc["truncated"] is True and gem_trunc["terminal_ok"] is False, f"Gemini MAX_TOKENS must be truncated: {gem_trunc}")
    anth_trunc = pilot._parse_upstream_sse_response('event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}\n\nevent: message_stop\ndata: {"type":"message_stop"}\n\n', protocol="anthropic-messages")
    _assert(anth_trunc["truncated"] is True and anth_trunc["terminal_ok"] is False, f"Anthropic max_tokens must be truncated: {anth_trunc}")
    anth_err = pilot._parse_upstream_sse_response('event: error\ndata: {"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}\n\n', protocol="anthropic-messages")
    _assert(anth_err["stream_error"] is not None and anth_err["terminal_ok"] is False, f"Anthropic stream error must fail terminal_ok: {anth_err}")

    # 4. Anthropic gateway forwarding: x-api-key + anthropic-version, ignores thinking_delta for TTFT, strips W9 headers.
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    anth_plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="claude-p6-synth",
        protocol="anthropic-messages",
        runtime_path_kind="bundled_pi",
        endpoint="http://127.0.0.1/loopback",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
    )
    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "p6-anth-gw"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=5, max_batch_usd=5.0, plan_sha256=anth_plan["plan_sha256"])
        rc, rresp = meter._handle_reserve({"batch_id": bid, "turn_id": "Q1:C", "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC, "in_upper_tokens": 500, "out_upper_tokens": 200, "cost_upper_usd": 0.01, "has_cost": True})
        _assert(rc == 200 and rresp["ok"], f"reserve failed: {rc} {rresp}")
        mock_up.set_script([{"type": "text", "thinking": "internal chain", "content": "可见正文回复。", "usage": {"input_tokens": 120, "cache_read_input_tokens": 40, "cache_creation_input_tokens": 20, "output_tokens": 35}}])
        with pmeter.PilotUpstreamGateway(
            target_base_url=mock_up.url,
            batch_id=bid,
            meter=meter,
            api_key="sk-ant-p6-synthetic",
            allowed_paths=pilot._allowed_paths_for_protocol("anthropic-messages"),
            frozen_plan=anth_plan,
            require_reservation=True,
        ) as gw:
            gw.set_active_turn("Q1:C")
            req = urllib.request.Request(
                f"{gw.url}/v1/messages",
                data=json.dumps({"model": "claude-p6-synth", "max_tokens": 256, "messages": [{"role": "user", "content": "hi"}]}).encode("utf-8"),
                headers={"Content-Type": "application/json", pmeter.HEADER_RESERVATION_ID: rresp["reservation_id"]},
                method="POST",
            )
            with synth.OPENER.open(req, timeout=10) as resp:
                body_txt = resp.read().decode("utf-8")
                _assert(resp.status == 200, f"expected 200, got {resp.status}")
            recs = gw.snapshot_records()
            _assert(len(recs) == 1 and recs[0]["first_text_delta_ms"] is not None, f"expected Anthropic text delta TTFT: {recs}")
            _assert(mock_up.received_headers[0].get("x-api-key") == "sk-ant-p6-synthetic", f"missing x-api-key: {mock_up.received_headers[0]}")
            _assert(mock_up.received_headers[0].get("anthropic-version") == "2023-06-01", f"missing anthropic-version: {mock_up.received_headers[0]}")
            _assert(not any(k.startswith("x-pi-tavern-w9-") for k in mock_up.received_headers[0].keys()), "leaked W9 header to Anthropic")
            _assert("可见正文回复。" in body_txt, "missing Anthropic visible text")

    return {"ok": True, "no_chat_fallback": True, "anthropic_gateway_verified": True}


def test_p6_token_inclusion_and_billing_coverage_matrix() -> dict:
    """P6-5: Verify token inclusion semantics across all 4 protocols, no double-billing, missing usage != $0, and unverified coverage blocks."""
    price = {
        "version": "p6-matrix-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "metering_coverage": "verified",
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 10.0,
        "thinking_per_million_usd": 10.0,
        "cache_read_per_million_usd": 0.5,
        "cache_write_per_million_usd": 3.0,
        "surcharge_max_usd": 0.0,
    }
    bound = {"max_input_tokens": 10000, "max_output_tokens": 1000, "max_prefix_tokens": 2000, "max_thinking_tokens": 500, "has_inline_media": False}

    # 1. openai-completions: prompt_tokens (1000) INCLUDES cached_tokens (400); completion_tokens (300) INCLUDES reasoning_tokens (100).
    # Expected cost = (600*2 + 400*0.5 + 300*10) / 1e6 = (1200 + 200 + 3000) / 1e6 = 0.0044
    c_chat = pmeter.compute_protocol_usage_cost(
        "openai-completions",
        {"prompt_tokens": 1000, "prompt_tokens_details": {"cached_tokens": 400}, "completion_tokens": 300, "completion_tokens_details": {"reasoning_tokens": 100}},
        price, bound,
    )
    _assert(c_chat["ok"] and abs(c_chat["settled_usd"] - 0.0044) < 1e-9 and c_chat["held_unknown_usd"] == 0.0, f"chat cost mismatch: {c_chat}")

    # 2. openai-responses: input_tokens (1000) INCLUDES cached_tokens (400); output_tokens (300) INCLUDES reasoning_tokens (100).
    c_resp = pmeter.compute_protocol_usage_cost(
        "openai-responses",
        {"input_tokens": 1000, "input_tokens_details": {"cached_tokens": 400}, "output_tokens": 300, "output_tokens_details": {"reasoning_tokens": 100}},
        price, bound,
    )
    _assert(c_resp["ok"] and abs(c_resp["settled_usd"] - 0.0044) < 1e-9, f"responses cost mismatch: {c_resp}")

    # 3. google-generative-ai: promptTokenCount (1000) INCLUDES cachedContentTokenCount (400);
    #    candidatesTokenCount (200) EXCLUDES thoughtsTokenCount (100) -> billable output = 300!
    c_gem = pmeter.compute_protocol_usage_cost(
        "google-generative-ai",
        {"promptTokenCount": 1000, "cachedContentTokenCount": 400, "candidatesTokenCount": 200, "thoughtsTokenCount": 100},
        price, bound,
    )
    _assert(c_gem["ok"] and c_gem["normalized_usage"]["billable_output_tokens"] == 300 and abs(c_gem["settled_usd"] - 0.0044) < 1e-9, f"gemini cost mismatch: {c_gem}")

    # 4. anthropic-messages: input_tokens (600) EXCLUDES cache_read (400) and cache_write (200) -> total_input = 1200;
    #    output_tokens (300) INCLUDES thinking.
    #    Expected cost = (600*2 + 400*0.5 + 200*3 + 300*10) / 1e6 = (1200 + 200 + 600 + 3000) / 1e6 = 0.0050
    c_anth = pmeter.compute_protocol_usage_cost(
        "anthropic-messages",
        {"input_tokens": 600, "cache_read_input_tokens": 400, "cache_creation_input_tokens": 200, "output_tokens": 300},
        price, bound,
    )
    _assert(c_anth["ok"] and c_anth["normalized_usage"]["total_input_tokens"] == 1200 and abs(c_anth["settled_usd"] - 0.0050) < 1e-9, f"anthropic cost mismatch: {c_anth}")

    # 5. Missing usage NEVER free ($0): holds full per-packet upper bound.
    for proto in pmeter.SUPPORTED_PROTOCOLS:
        c_miss = pmeter.compute_protocol_usage_cost(proto, None, price, bound)
        _assert(c_miss["settled_usd"] == 0.0 and c_miss["has_unknown"] is True and c_miss["held_unknown_usd"] > 0.0, f"{proto} missing usage must hold upper bound, not $0: {c_miss}")

    # 6. Unverified metering coverage or unverified billing items block upper bound computation.
    upper_unv, blockers_unv = pmeter.compute_provable_per_packet_upper_bound({**price, "metering_coverage": "unverified"}, bound, protocol="google-generative-ai")
    _assert(upper_unv is None and "unverified_metering_coverage" in blockers_unv, f"expected unverified_metering_coverage blocker: {blockers_unv}")
    upper_item, blockers_item = pmeter.compute_provable_per_packet_upper_bound({**price, "unverified_billing_items": ["web_search"]}, bound, protocol="anthropic-messages")
    _assert(upper_item is None and "unverified_billing_items" in blockers_item, f"expected unverified_billing_items blocker: {blockers_item}")

    return {"ok": True, "protocols_verified": 4, "missing_usage_held": True, "unverified_coverage_blocked": True}


def _assert_old_harbor_15_turn_evidence(res: dict, protocol: str, runtime_label: str, received_packets: int) -> dict:
    """Strictly verify all 15 turns, 15/15 tool evidence alignments, and 8 active lookup attributions."""
    label = f"{runtime_label}/{protocol}"
    _assert(res.get("ok") is True, f"{label} rehearsal failed: {res.get('aborted_reason')} / {res.get('batch_failures')}")
    summary = res["summary"]
    turns = summary["turns"]
    _assert(len(turns) == 15, f"{label}: expected 15 turns, got {len(turns)}")
    commits = sum(int(t.get("commit_count") or 0) for t in turns)
    _assert(commits == 15, f"{label}: expected 15 commits, got {commits}")
    _assert(received_packets == 30, f"{label}: expected 30 upstream packets, got {received_packets}")
    bm = summary["batch_meter_summary"]
    _assert(bm["reserved_http"] == 30 and bm["settled_count"] == 30, f"{label}: expected 30/30 reserves/settles, got {bm}")

    expected_calls_by_q = {
        "Q1": [],
        "Q2": ["recall_history"],
        "Q3": ["card_lore", "workspace_search", "workspace_read"],
        "Q4": ["memory_store"],
        "Q5": [],
    }
    verified_tool_calls = 0
    total_tool_calls = 0
    found_via_tool_count = 0
    guessed_without_evidence_count = 0

    for t in turns:
        qid = t["question_id"]
        grp = t["group"]
        attr = t["attribution"]
        calls = t.get("aligned_calls") or []
        _assert(t["execution_status"] == "completed", f"{label} {qid}/{grp} failed: {t.get('failure_reason')} {t.get('protocol_errors')}")
        _assert(int(t.get("commit_count") or 0) == 1, f"{label} {qid}/{grp} commit_count != 1: {t}")
        _assert(int(t.get("forbidden_hits_count") or 0) == 0, f"{label} {qid}/{grp} forbidden leak: {t}")

        if attr == "found_via_tool":
            found_via_tool_count += 1
        elif attr == "guessed_without_evidence":
            guessed_without_evidence_count += 1

        want_tools = expected_calls_by_q[qid]
        got_tools = [c.get("tool_name") for c in calls]
        _assert(got_tools == want_tools, f"{label} {qid}/{grp} tool sequence mismatch: got={got_tools} want={want_tools}")

        for c in calls:
            total_tool_calls += 1
            _assert(
                c.get("unique_pairing_verified") is True
                and c.get("host_record_present") is True
                and c.get("continuation_carried") is True
                and int(c.get("host_return_bytes") or 0) > 0,
                f"{label} {qid}/{grp} tool evidence alignment failed: {c}",
            )
            verified_tool_calls += 1

        if qid == "Q1":
            _assert(attr == "natural_no_lookup", f"{label} Q1/{grp} expected natural_no_lookup, got {attr}")
        elif qid in ("Q2", "Q3"):
            _assert(attr == "found_via_tool", f"{label} {qid}/{grp} expected found_via_tool, got {attr} (calls={calls})")
        elif qid == "Q4":
            want_attr = "already_in_first_packet" if grp == "B" else "found_via_tool"
            _assert(attr == want_attr, f"{label} Q4/{grp} expected {want_attr}, got {attr} (calls={calls})")
        elif qid == "Q5":
            _assert(
                attr == "no_tool_capability_clean" and int(t.get("declared_tools_count") or 0) == 0,
                f"{label} Q5/{grp} strict view mismatch: {t}",
            )

    _assert(total_tool_calls == 15 and verified_tool_calls == 15, f"{label}: expected 15/15 verified tool evidence calls, got {verified_tool_calls}/{total_tool_calls}")
    _assert(found_via_tool_count == 8, f"{label}: expected 8 found_via_tool turns, got {found_via_tool_count}")
    _assert(guessed_without_evidence_count == 0, f"{label}: expected 0 guessed_without_evidence turns, got {guessed_without_evidence_count}")
    return {
        "ok": True,
        "packets": received_packets,
        "commits": commits,
        "verified_tool_evidence_calls": verified_tool_calls,
        "total_tool_calls": total_tool_calls,
        "found_via_tool_count": found_via_tool_count,
        "guessed_without_evidence_count": guessed_without_evidence_count,
    }


def test_p6_bundled_pi_4_protocols(binary: Path, tmp_root: Path, runtime: Path | None) -> dict:
    """P6-6: Optional full 15-turn Bundled Pi rehearsals across all 4 protocols when --runtime is supplied."""
    if runtime is None:
        return {"ok": True, "status": "unverified", "reason": "no_--runtime_bundled_pi_provided"}
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    out: dict[str, dict] = {}
    for proto in pmeter.SUPPORTED_PROTOCOLS:
        plan = pmeter.build_frozen_plan(
            mode="rehearsal",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="w9-6-pilot-synth",
            protocol=proto,
            runtime_path_kind="bundled_pi",
            endpoint="http://127.0.0.1/loopback-rehearsal",
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
            max_question_usd=1.0,
            max_batch_usd=5.0,
        )
        with pilot.RehearsalMockUpstream() as mock_up:
            res = pilot.run_pilot_execution(
                mode="rehearsal",
                binary=binary,
                seed=harbor.DEFAULT_PILOT_SEED,
                output_dir=tmp_root / f"p6_bundled_pi_{proto}",
                frozen_plan=plan,
                target_upstream_url=mock_up.url,
                api_key="sk-w9-6-bundled-pi-synthetic",
                runtime=runtime,
                rehearsal_upstream=mock_up,
            )
            out[proto] = _assert_old_harbor_15_turn_evidence(res, proto, "bundled_pi", len(mock_up.received_paths))
    return {"ok": True, "status": "verified", "protocols": out}


def test_p6_gemini_thinking_split_price_repro_and_controls(binary: Path, tmp_root: Path) -> dict:
    """Follow-up Item 2: Exact Gemini split thinking pricing repro + loopback positive/negative controls."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q_one = [questions[1]]  # Q2: group C performs tool call (packet 1) then final text (packet 2)

    split_price = {
        "version": "p6-gemini-split-repro-v1",
        "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
        "metering_coverage": "verified",
        "input_per_million_usd": 1.0,
        "output_per_million_usd": 1.0,
        "thinking_per_million_usd": 100.0,
        "cache_read_per_million_usd": 1.0,
        "cache_write_per_million_usd": 0.0,
        "surcharge_max_usd": 0.0,
    }
    bound = {
        "max_input_tokens": 65536,
        "max_output_tokens": 2048,
        "max_thinking_tokens": 1800,
        "max_prefix_tokens": 0,
        "has_inline_media": False,
    }

    # Verify exact provable upper bound: 65536*1 + 2048*100 + 1800*100 = 450336 / 1e6 = $0.450336
    upper, blockers = pmeter.compute_provable_per_packet_upper_bound(split_price, bound, protocol="google-generative-ai")
    _assert(not blockers and upper is not None and abs(upper - 0.450336) < 1e-12, f"unexpected upper bound: {upper} {blockers}")

    # 1. Exact KH38mj repro: batch cap = $0.455336. Packet 1 usage (100/10/1800/0) settles $0.18011,
    #    leaving $0.275226 < $0.450336 -> Packet 2 MUST be blocked BEFORE send (actual received packets == 1).
    plan_repro = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="google-generative-ai",
        runtime_path_kind="direct_http",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=split_price,
        upper_bound=bound,
        max_question_usd=0.455336,
        max_batch_usd=0.455336,
    )
    repro_usage = {
        "promptTokenCount": 100,
        "candidatesTokenCount": 10,
        "thoughtsTokenCount": 1800,
        "cachedContentTokenCount": 0,
    }
    with pilot.RehearsalMockUpstream() as mock_up:
        orig_set_script = mock_up.set_script

        def _inject_repro_script(script):
            patched = []
            for act in script:
                a = dict(act)
                a["usage"] = dict(repro_usage)
                patched.append(a)
            orig_set_script(patched)

        mock_up.set_script = _inject_repro_script  # type: ignore[method-assign]
        res_repro = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "p6_gemini_split_repro",
            frozen_plan=plan_repro,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-gemini-split-repro",
            rehearsal_upstream=mock_up,
        )
        repro_packets = len(mock_up.received_paths)
        snap_repro = res_repro["summary"]["batch_meter_summary"]
        _assert(repro_packets == 1, f"exact Gemini split repro must block packet 2 before send (want 1 packet, got {repro_packets})")
        _assert(abs(float(snap_repro["settled_usd"]) - 0.18011) < 1e-9, f"exact Gemini split repro settled_usd={snap_repro['settled_usd']}, want 0.18011")
        _assert(float(snap_repro["held_unknown_usd"]) == 0.0, f"exact Gemini split repro held_unknown_usd={snap_repro['held_unknown_usd']}, want 0.0")
        _assert(int(snap_repro.get("thinking_tokens") or 0) == 1800, f"exact Gemini split repro thinking_tokens={snap_repro.get('thinking_tokens')}, want 1800")
        _assert(res_repro["ok"] is False, f"exact Gemini split repro should abort on batch cap: {res_repro}")

    # 2. Positive control: equal pricing (output=1, thinking=1) -> packet 1 settles $0.00191, packet 2 succeeds.
    equal_price = dict(split_price, thinking_per_million_usd=1.0)
    plan_equal = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="google-generative-ai",
        runtime_path_kind="direct_http",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=equal_price,
        upper_bound=bound,
        max_question_usd=0.455336,
        max_batch_usd=0.455336,
    )
    with pilot.RehearsalMockUpstream() as mock_up:
        orig_set_script = mock_up.set_script

        def _inject_equal_script(script):
            orig_set_script([dict(act, usage=dict(repro_usage)) for act in script])

        mock_up.set_script = _inject_equal_script  # type: ignore[method-assign]
        res_equal = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "p6_gemini_equal_control",
            frozen_plan=plan_equal,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-gemini-equal-ctrl",
            rehearsal_upstream=mock_up,
        )
        equal_packets = len(mock_up.received_paths)
        snap_equal = res_equal["summary"]["batch_meter_summary"]
        _assert(res_equal["ok"] is True and equal_packets >= 2, f"equal pricing control must complete all turns: ok={res_equal['ok']} packets={equal_packets}")
        _assert(abs(float(snap_equal["settled_usd"]) - equal_packets * 0.00191) < 1e-9, f"equal pricing settled={snap_equal['settled_usd']} packets={equal_packets}")

    # 3. Positive control: explicit thoughtsTokenCount=0 with thinking=$100 -> settles $0.00011, releases $0.18 reserve.
    c_zero = pmeter.compute_protocol_usage_cost(
        "google-generative-ai",
        {"promptTokenCount": 100, "candidatesTokenCount": 10, "thoughtsTokenCount": 0, "cachedContentTokenCount": 0},
        split_price, bound,
    )
    _assert(c_zero["ok"] and abs(c_zero["settled_usd"] - 0.00011) < 1e-12 and c_zero["held_unknown_usd"] == 0.0 and c_zero["has_unknown"] is False, f"explicit zero thoughts mismatch: {c_zero}")

    # 4. Negative control: omitted thoughtsTokenCount with thinking=$100 -> settles $0.00011 and holds $0.18 conservatively.
    c_omit = pmeter.compute_protocol_usage_cost(
        "google-generative-ai",
        {"promptTokenCount": 100, "candidatesTokenCount": 10, "cachedContentTokenCount": 0},
        split_price, bound,
    )
    _assert(c_omit["ok"] and abs(c_omit["settled_usd"] - 0.00011) < 1e-12 and abs(c_omit["held_unknown_usd"] - 0.18) < 1e-12 and c_omit["has_unknown"] is True, f"omitted thoughts mismatch: {c_omit}")

    # 5. Included-in-output controls (Chat/Responses): explicit reasoning_tokens vs indistinguishable omitted breakdown.
    c_chat_split = pmeter.compute_protocol_usage_cost(
        "openai-completions",
        {"prompt_tokens": 100, "completion_tokens": 50, "completion_tokens_details": {"reasoning_tokens": 30}},
        split_price, bound,
    )
    _assert(c_chat_split["ok"] and abs(c_chat_split["settled_usd"] - 0.00312) < 1e-12 and c_chat_split["held_unknown_usd"] == 0.0, f"chat split reasoning mismatch: {c_chat_split}")

    c_chat_omit = pmeter.compute_protocol_usage_cost(
        "openai-completions",
        {"prompt_tokens": 100, "completion_tokens": 50},
        split_price, bound,
    )
    _assert(c_chat_omit["ok"] and abs(c_chat_omit["settled_usd"] - 0.00015) < 1e-12 and abs(c_chat_omit["held_unknown_usd"] - 0.00495) < 1e-12 and c_chat_omit["has_unknown"] is True, f"chat omitted reasoning mismatch: {c_chat_omit}")

    return {
        "ok": True,
        "gemini_repro_packets": repro_packets,
        "gemini_repro_settled_usd": round(float(snap_repro["settled_usd"]), 6),
        "gemini_equal_packets": equal_packets,
        "controls_verified": ["split_repro_block_pkt2", "equal_pricing", "explicit_zero_thoughts", "omitted_thoughts_hold", "included_split_and_omitted_hold"],
    }


def _resolve_node_executable(fallback_runtime: Path | None = None) -> str | None:
    """Resolve the real native node executable path (cross-platform, handles shims/symlinks and bundled --runtime)."""
    is_win = sys.platform == "win32" or os.name == "nt"
    candidates: list[str] = []
    which_node = shutil.which("node")
    if which_node:
        candidates.append(which_node)
    if fallback_runtime is not None:
        rt_node = fallback_runtime / "node" / ("node.exe" if is_win else "node")
        if rt_node.is_file():
            candidates.append(str(rt_node))
    for cand in candidates:
        try:
            real_exe = subprocess.check_output([cand, "-p", "process.execPath"], text=True, timeout=15).strip()
            if real_exe and Path(real_exe).is_file():
                return real_exe
        except Exception:
            if Path(cand).is_file():
                return cand
    return None


def _build_synthetic_pi_rpc_runtime(runtime_dir: Path, log_file: Path, fallback_runtime: Path | None = None) -> Path:
    """Build a valid cross-platform isolated synthetic runtime manifest + mock Pi RPC worker."""
    import hashlib
    import platform
    import stat

    node_bin = _resolve_node_executable(fallback_runtime=fallback_runtime)
    if not node_bin:
        raise RuntimeError("node_not_found_for_synthetic_pi_rpc_test")
    node_ver = subprocess.check_output([node_bin, "--version"], text=True, timeout=15).strip()

    is_win = sys.platform == "win32" or platform.system().lower() == "windows"
    runtime_dir.mkdir(parents=True, exist_ok=True)
    node_rel = "node/node.exe" if is_win else "node/node"
    entry_rel = "pi/dist/bundle/cli.js"
    pkg_rel = "pi/package.json"
    lic_rel = "licenses.json"

    for rel in (node_rel, entry_rel, pkg_rel, lic_rel):
        (runtime_dir / rel).parent.mkdir(parents=True, exist_ok=True)

    if is_win:
        # Windows cannot exec a #!/bin/sh script; copy the real native node.exe into the isolated runtime tree.
        shutil.copy2(node_bin, runtime_dir / node_rel)
    else:
        # POSIX wrapper invoking the resolved local node binary keeps manifest hashing fast & deterministic.
        node_wrapper = f"#!/bin/sh\nexec {json.dumps(node_bin)} \"$@\"\n"
        (runtime_dir / node_rel).write_text(node_wrapper, encoding="utf-8")
        (runtime_dir / node_rel).chmod(stat.S_IRWXU | stat.S_IRGRP | stat.S_IXGRP | stat.S_IROTH | stat.S_IXOTH)

    # Mock Pi RPC worker: reads PI_CODING_AGENT_DIR/models.json, implements get_available_models, set_model, prompt.
    worker_js = f"""
const fs = require("fs");
const path = require("path");
const readline = require("readline");

const agentDir = process.env.PI_CODING_AGENT_DIR || "";
const logFile = {json.dumps(str(log_file))};

function loadModels() {{
  const modelsPath = path.join(agentDir, "models.json");
  if (!fs.existsSync(modelsPath)) return [];
  const raw = JSON.parse(fs.readFileSync(modelsPath, "utf8"));
  const out = [];
  for (const [prov, cfg] of Object.entries(raw.providers || {{}})) {{
    for (const m of (cfg.models || [])) {{
      out.push({{
        provider: prov,
        id: m.id,
        name: m.name || m.id,
        api: cfg.api || "",
        baseUrl: cfg.baseUrl || "",
      }});
    }}
  }}
  return out;
}}

let selected = null;
const rl = readline.createInterface({{ input: process.stdin, crlfDelay: Infinity }});
rl.on("line", (line) => {{
  const trimmed = line.trim();
  if (!trimmed) return;
  let cmd;
  try {{ cmd = JSON.parse(trimmed); }} catch {{ return; }}
  const id = cmd.id;
  const type = cmd.type;
  const ok = (data) => process.stdout.write(JSON.stringify({{ id, type: "response", command: type, success: true, data: data || {{}} }}) + "\\n");
  const fail = (error) => process.stdout.write(JSON.stringify({{ id, type: "response", command: type, success: false, error }}) + "\\n");

  if (type === "get_available_models") {{
    return ok({{ models: loadModels() }});
  }}
  if (type === "set_model") {{
    const models = loadModels();
    const match = models.find((m) => m.provider === cmd.provider && m.id === cmd.modelId);
    if (!match) return fail("Model not found: " + cmd.provider + "/" + cmd.modelId);
    selected = match;
    fs.appendFileSync(logFile, JSON.stringify({{ event: "set_model", provider: match.provider, id: match.id, api: match.api, baseUrl: match.baseUrl }}) + "\\n");
    return ok({{ model: match }});
  }}
  if (type === "new_session" || type === "set_steering_mode" || type === "set_follow_up_mode" || type === "set_thinking_level" || type === "abort") {{
    return ok({{}});
  }}
  if (type === "prompt") {{
    if (!selected) return fail("no_model_selected");
    ok({{}});
    const replyText = "pi-rpc-mock-ok:" + selected.api;
    const msg = {{ role: "assistant", content: [{{ type: "text", text: replyText }}], usage: {{ input: 20, output: 5, cacheRead: 0, cacheWrite: 0 }} }};
    process.stdout.write(JSON.stringify({{ type: "message_update", assistantMessageEvent: {{ type: "text_delta", delta: replyText }} }}) + "\\n");
    process.stdout.write(JSON.stringify({{ type: "message_end", message: msg }}) + "\\n");
    process.stdout.write(JSON.stringify({{ type: "agent_end", messages: [msg] }}) + "\\n");
    process.stdout.write(JSON.stringify({{ type: "agent_settled", aborted: false }}) + "\\n");
    return;
  }}
  return ok({{}});
}});
""".lstrip()
    (runtime_dir / entry_rel).write_text(worker_js, encoding="utf-8")
    (runtime_dir / pkg_rel).write_text(json.dumps({"name": "@qa/pi-runtime-mock", "version": "1.3.0"}), encoding="utf-8")
    (runtime_dir / lic_rel).write_text(json.dumps({"components": []}), encoding="utf-8")

    def _finfo(rel: str) -> tuple[int, str]:
        p = runtime_dir / rel
        b = p.read_bytes()
        return len(b), hashlib.sha256(b).hexdigest()

    tree_entries = []
    total_bytes = 0
    for p in sorted(runtime_dir.rglob("*")):
        if p.is_file():
            rel = p.relative_to(runtime_dir).as_posix()
            if rel == "manifest.json":
                continue
            b = p.read_bytes()
            tree_entries.append((rel, len(b), hashlib.sha256(b).hexdigest()))
            total_bytes += len(b)
    tree_hash = hashlib.sha256("".join(f"{h}  {sz}  {rel}\n" for rel, sz, h in tree_entries).encode("utf-8")).hexdigest()

    arch_map = {"x86_64": "x64", "amd64": "x64", "aarch64": "arm64", "arm64": "arm64"}
    os_map = {"linux": "linux", "darwin": "darwin", "windows": "windows"}
    node_sz, node_sha = _finfo(node_rel)
    entry_sz, entry_sha = _finfo(entry_rel)
    pkg_sz, pkg_sha = _finfo(pkg_rel)
    lic_sz, lic_sha = _finfo(lic_rel)

    manifest = {
        "schema": 1,
        "os": os_map.get(platform.system().lower(), platform.system().lower()),
        "arch": arch_map.get(platform.machine().lower(), platform.machine().lower()),
        "rpcProtocol": "jsonl-v1",
        "adapterContractVersion": 1,
        "node": {"version": node_ver, "path": node_rel, "size": node_sz, "sha256": node_sha},
        "pi": {
            "name": "@qa/pi-runtime-mock",
            "version": "1.3.0",
            "entryPath": entry_rel,
            "size": entry_sz,
            "sha256": entry_sha,
            "packageJsonPath": pkg_rel,
            "packageJsonSize": pkg_sz,
            "packageJsonSha256": pkg_sha,
            "declaredDependencies": {},
        },
        "trustedExtensions": [],
        "licenses": {"path": lic_rel, "size": lic_sz, "sha256": lic_sha},
        "runtimeTree": {"sha256": tree_hash, "fileCount": len(tree_entries), "totalBytes": total_bytes},
    }
    (runtime_dir / "manifest.json").write_text(json.dumps(manifest, indent=2), encoding="utf-8")
    return runtime_dir


def test_p6_bundled_pi_projection_and_worker_identity(binary: Path, tmp_root: Path, runtime: Path | None = None) -> dict:
    """Follow-up Item 1: Cloned baseline DB -> POST /api/settings (pi_rpc) -> projection gate -> Pi RPC worker model selection across all 4 protocols."""
    if not _resolve_node_executable(fallback_runtime=runtime):
        return {"ok": True, "status": "unverified", "reason": "node_not_installed"}

    work_dir = tmp_root / "p6_bundled_pi_proj"
    log_file = work_dir / "worker_selections.jsonl"
    runtime_dir = _build_synthetic_pi_rpc_runtime(work_dir / "synth_runtime", log_file, fallback_runtime=runtime)

    # Create a baseline snapshot DB in direct mode (same path as W9 pilot).
    base_dir = work_dir / "base_data"
    baseline = harbor.generate_old_harbor_baseline(
        binary,
        base_dir,
        seed=harbor.DEFAULT_PILOT_SEED,
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
    )
    q0 = baseline["questions"][0]
    q0_snap = Path(baseline["snapshots"][q0["question_id"]])
    sid = q0["session_id"]

    proto_cases = [
        ("openai-completions", "openai", "http://127.0.0.1:19901/v1"),
        ("openai-responses", "openai-responses", "http://127.0.0.1:19901/v1"),
        ("google-generative-ai", "gemini", "http://127.0.0.1:19901/v1beta"),
        ("anthropic-messages", "anthropic", "http://127.0.0.1:19901"),
    ]
    verified: dict[str, dict] = {}
    for api_name, prov_type, base_url in proto_cases:
        clone_dir = work_dir / f"clone_{api_name}"
        shutil.copytree(q0_snap, clone_dir)
        with synth.IsolatedTavern(
            binary,
            clone_dir,
            runtime=runtime_dir,
            extra_env={
                "PI_TAVERN_ALLOW_LOOPBACK_UPSTREAM": "1",
            },
        ) as app:
            # 1. Switch to pi_rpc, then create & select a managed v2 route for this protocol.
            app.api(
                "settings",
                {
                    "runtimeMode": "pi_rpc",
                    "providerType": prov_type,
                    "baseUrl": base_url,
                    "defaultModel": "w9-6-pilot-synth",
                    "models": ["w9-6-pilot-synth"],
                },
            )
            created = app.api(
                "routes",
                {
                    "configVersion": 1,
                    "displayName": f"Synth {api_name}",
                    "kind": "custom",
                    "api": api_name,
                    "baseUrl": base_url,
                    "authMode": "required",
                    "apiKey": "sk-synth-pi-proj",
                    "defaultModel": "w9-6-pilot-synth",
                },
            )
            route_obj = created.get("route") or {}
            route_id = str(route_obj.get("routeId") or "")
            cfg_ver = int(created.get("configVersion") or 2)
            _assert(bool(route_id), f"{api_name} failed to create managed route: {created}")
            app.api(
                "routes/select",
                {
                    "configVersion": cfg_ver,
                    "routeId": route_id,
                    "modelId": "w9-6-pilot-synth",
                },
            )

            provider_key = f"pt-rt-{route_id}"

            # 2. /api/pi/models must discover <provider_key>/w9-6-pilot-synth.
            m_resp = app.api("pi/models")
            models = m_resp.get("models") or []
            _assert(
                any(
                    (isinstance(m, str) and m in (f"{provider_key}/w9-6-pilot-synth", "w9-6-pilot-synth"))
                    or (isinstance(m, dict) and m.get("provider") == provider_key and m.get("id") == "w9-6-pilot-synth")
                    for m in models
                ),
                f"{api_name} /api/pi/models missing {provider_key}/w9-6-pilot-synth: {models}",
            )

            # 3. POST /api/chat/stream runs Engine.checkProjectionGate -> ReconcileManagedPiProjection -> piClient.RunTurn.
            stream_res = pilot._post_chat_stream(
                app.origin,
                {
                    "sessionId": sid,
                    "content": "请确认当前模型连接正常。",
                    "model": "w9-6-pilot-synth",
                },
                {},
                timeout=30,
            )
            _assert(
                not stream_res.get("has_error") and f"pi-rpc-mock-ok:{api_name}" in str(stream_res.get("final_text") or ""),
                f"{api_name} chat stream failed through projection gate / Pi RPC worker: {stream_res}",
            )

            # 4. Verify models.json on disk kept the route's api and model intact.
            models_path = clone_dir / "data" / "pi" / "models.json"
            if not models_path.is_file():
                models_path = clone_dir / "pi" / "models.json"
            models_on_disk = json.loads(models_path.read_text(encoding="utf-8"))
            route_cfg = (models_on_disk.get("providers") or {}).get(provider_key) or {}
            _assert(
                route_cfg.get("api") == api_name and any(m.get("id") == "w9-6-pilot-synth" for m in route_cfg.get("models") or []),
                f"{api_name} models.json after chat turn was altered/wiped: {models_on_disk}",
            )
            verified[api_name] = {"ok": True, "provider_type": prov_type, "route_id": route_id, "final_text": stream_res.get("final_text")}

    selections = [json.loads(line) for line in log_file.read_text(encoding="utf-8").splitlines() if line.strip()]
    _assert(len(selections) == 4, f"expected 4 worker set_model events, got {selections}")
    return {"ok": True, "status": "verified_synthetic_mock_pi_rpc", "protocols": verified}


def test_p6_gemini_both_sides_idless_15_turn_regression(binary: Path, tmp_root: Path, runtime: Path | None = None) -> dict:
    """Follow-up 3: Formal 15-turn Old Harbor regression with omit_id=True on EVERY tool call (Direct HTTP + optional Bundled Pi)."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")

    def _idless_script(question: dict, group: str, facts_obj: dict) -> list[dict]:
        base = pilot.build_default_rehearsal_script(question, group, facts_obj)
        for step in base:
            if step.get("type") == "tool_calls":
                for c in step.get("calls") or []:
                    c["omit_id"] = True
        return base

    def _run_one(path_kind: str, rt: Path | None, subdir: str) -> tuple[dict, dict[tuple[str, str], str]]:
        plan = pmeter.build_frozen_plan(
            mode="rehearsal",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="w9-6-pilot-synth",
            protocol="google-generative-ai",
            runtime_path_kind=path_kind,
            endpoint="http://127.0.0.1/loopback-rehearsal",
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
            max_question_usd=1.0,
            max_batch_usd=5.0,
        )
        with pilot.RehearsalMockUpstream() as mock_up:
            res = pilot.run_pilot_execution(
                mode="rehearsal",
                binary=binary,
                seed=harbor.DEFAULT_PILOT_SEED,
                output_dir=tmp_root / subdir,
                frozen_plan=plan,
                target_upstream_url=mock_up.url,
                api_key="sk-w9-6-gemini-idless-synthetic",
                runtime=rt,
                rehearsal_upstream=mock_up,
                script_provider=_idless_script,
            )
            received_packets = len(mock_up.received_paths)
            raw_bodies = list(mock_up.received_bodies)

        ev_summary = _assert_old_harbor_15_turn_evidence(res, "google-generative-ai", f"{path_kind}_idless", received_packets)

        # Verify wire fidelity & actual hop execution (no duplicate tool call id rejection, no synthetic id leaked onto Gemini wire).
        for pkt_idx, body in enumerate(raw_bodies):
            if not isinstance(body, dict):
                continue
            for content in body.get("contents") or []:
                if not isinstance(content, dict):
                    continue
                for part in content.get("parts") or []:
                    if not isinstance(part, dict):
                        continue
                    if isinstance(part.get("functionCall"), dict):
                        _assert(
                            "id" not in part["functionCall"] or not part["functionCall"].get("id"),
                            f"{path_kind}_idless pkt {pkt_idx} leaked id onto ID-less functionCall: {part['functionCall']}",
                        )
                    if isinstance(part.get("functionResponse"), dict):
                        fr = part["functionResponse"]
                        _assert(
                            "id" not in fr or not fr.get("id"),
                            f"{path_kind}_idless pkt {pkt_idx} leaked id onto ID-less functionResponse: {fr}",
                        )
                        fr_text = json.dumps(fr.get("response") or {}, ensure_ascii=False)
                        _assert(
                            "duplicate tool call id" not in fr_text and "工具调用被拒绝" not in fr_text,
                            f"{path_kind}_idless pkt {pkt_idx} tool hop rejected instead of executed: {fr_text[:240]}",
                        )

        # Verify Q3 B/C/D 3 hops specifically: exact steps [0, 1, 2], idless_unique_positional, found_via_tool.
        attr_map: dict[tuple[str, str], str] = {}
        for t in res["summary"]["turns"]:
            attr_map[(t["question_id"], t["group"])] = t["attribution"]
            if t["question_id"] == "Q3":
                calls = t.get("aligned_calls") or []
                _assert([c.get("step") for c in calls] == [0, 1, 2], f"{path_kind}_idless Q3/{t['group']} steps != [0,1,2]: {calls}")
                _assert(
                    all(c.get("pairing_mode") == "idless_unique_positional" and c.get("unique_pairing_verified") is True for c in calls),
                    f"{path_kind}_idless Q3/{t['group']} pairing mismatch: {calls}",
                )
        return ev_summary, attr_map

    direct_summary, direct_attr = _run_one("direct_http", None, "p6_gemini_idless_direct_out")

    # Compare 15-turn attribution parity against expected ID-ed Old Harbor control map.
    expected_id_ed_attr = {
        ("Q1", "B"): "natural_no_lookup", ("Q1", "C"): "natural_no_lookup", ("Q1", "D"): "natural_no_lookup",
        ("Q2", "B"): "found_via_tool", ("Q2", "C"): "found_via_tool", ("Q2", "D"): "found_via_tool",
        ("Q3", "B"): "found_via_tool", ("Q3", "C"): "found_via_tool", ("Q3", "D"): "found_via_tool",
        ("Q4", "B"): "already_in_first_packet", ("Q4", "C"): "found_via_tool", ("Q4", "D"): "found_via_tool",
        ("Q5", "B"): "no_tool_capability_clean", ("Q5", "C"): "no_tool_capability_clean", ("Q5", "D"): "no_tool_capability_clean",
    }
    _assert(direct_attr == expected_id_ed_attr, f"Direct HTTP ID-less attribution drifted from ID-ed control: {direct_attr}")

    if runtime is not None:
        pi_summary, pi_attr = _run_one("bundled_pi", runtime, "p6_gemini_idless_pi_out")
        _assert(pi_attr == expected_id_ed_attr, f"Bundled Pi ID-less attribution drifted from ID-ed control: {pi_attr}")
        pi_res = {"status": "verified", **pi_summary}
    else:
        pi_res = {"status": "unverified", "reason": "no_--runtime_bundled_pi_provided"}

    return {
        "ok": True,
        "direct_http_idless": direct_summary,
        "bundled_pi_idless": pi_res,
        "attribution_parity_with_id_control": True,
    }


def test_p6_gemini_mixed_id_collision_and_per_hop_evidence(binary: Path, tmp_root: Path) -> dict:
    """Follow-up 4: Formal 15-turn Old Harbor Direct Gemini regression covering all 3 Q3 mixed-ID collision variants:
    - Q3/B: omitted hop 0 -> explicit q3_B_2 -> explicit gem_call_1 (hop 2 collision)
    - Q3/C: omitted hop 0 -> explicit gem_call_1 -> explicit q3_C_3 (middle hop 1 collision)
    - Q3/D: omitted hop 0 -> explicit synthetic:1 -> explicit gem_call_1 (adversarial internal-key collision)
    Asserts per-hop actual execution results (non-rejected, real byte lengths), host evidence, and Gemini wire fidelity."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")

    q3_specs: dict[str, tuple[list[dict], list[str | None]]] = {
        "B": (
            [{"omit_id": True}, {"id": "q3_B_2", "omit_id": False}, {"id": "gem_call_1", "omit_id": False}],
            [None, "q3_B_2", "gem_call_1"],
        ),
        "C": (
            [{"omit_id": True}, {"id": "gem_call_1", "omit_id": False}, {"id": "q3_C_3", "omit_id": False}],
            [None, "gem_call_1", "q3_C_3"],
        ),
        "D": (
            [{"omit_id": True}, {"id": "synthetic:1", "omit_id": False}, {"id": "gem_call_1", "omit_id": False}],
            [None, "synthetic:1", "gem_call_1"],
        ),
    }

    def _mixed_script(question: dict, group: str, facts_obj: dict) -> list[dict]:
        base = pilot.build_default_rehearsal_script(question, group, facts_obj)
        if question.get("question_id") == "Q3" and group in q3_specs:
            specs, _ = q3_specs[group]
            tool_steps = [s for s in base if s.get("type") == "tool_calls"]
            _assert(len(tool_steps) == 3, f"expected 3 tool steps in Q3/{group}, got {len(tool_steps)}")
            for step_obj, spec in zip(tool_steps, specs):
                c = step_obj["calls"][0]
                if spec.get("omit_id"):
                    c["omit_id"] = True
                    c.pop("id", None)
                else:
                    c["omit_id"] = False
                    c["id"] = spec["id"]
        return base

    plan = pmeter.build_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="google-generative-ai",
        runtime_path_kind="direct_http",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
    )
    with pilot.RehearsalMockUpstream() as mock_up:
        res = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=tmp_root / "p6_mixed_id_collision_out",
            frozen_plan=plan,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-6-gemini-mixed-synthetic",
            rehearsal_upstream=mock_up,
            script_provider=_mixed_script,
        )
        received_packets = len(mock_up.received_paths)
        raw_bodies = list(mock_up.received_bodies)

    ev_summary = _assert_old_harbor_15_turn_evidence(res, "google-generative-ai", "direct_http_mixed_id", received_packets)

    # Locate the final continuation packet for each Q3 group (packets with 3 functionResponse parts).
    q3_final_bodies: list[dict] = []
    for body in raw_bodies:
        if not isinstance(body, dict):
            continue
        fr_count = 0
        for content in body.get("contents") or []:
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or []:
                if isinstance(part, dict) and isinstance(part.get("functionResponse"), dict):
                    fr_count += 1
        if fr_count == 3:
            q3_final_bodies.append(body)
    _assert(len(q3_final_bodies) == 3, f"expected 3 Q3 final continuation packets (B/C/D), got {len(q3_final_bodies)}")

    q3_turns = [t for t in res["summary"]["turns"] if t.get("question_id") == "Q3"]
    _assert(len(q3_turns) == 3, f"expected 3 Q3 turns, got {len(q3_turns)}")

    per_group: dict[str, dict] = {}
    for t_turn, final_body in zip(q3_turns, q3_final_bodies):
        grp = str(t_turn.get("group"))
        _, want_wire_ids = q3_specs[grp]
        _assert(int(t_turn.get("commit_count") or 0) == 1, f"Q3/{grp}: commit_count != 1: {t_turn.get('commit_count')}")
        _assert(t_turn.get("attribution") == "found_via_tool", f"Q3/{grp}: expected found_via_tool, got {t_turn.get('attribution')}")
        aligned = t_turn.get("aligned_calls") or []
        _assert([c.get("step") for c in aligned] == [0, 1, 2], f"Q3/{grp}: steps != [0,1,2]: {aligned}")
        _assert([c.get("tool_name") for c in aligned] == ["card_lore", "workspace_search", "workspace_read"], f"Q3/{grp}: unexpected tools: {aligned}")
        for hop_i, c in enumerate(aligned):
            _assert(c.get("host_record_present") is True, f"Q3/{grp} hop {hop_i}: host_record_present != True")
            _assert(c.get("continuation_carried") is True, f"Q3/{grp} hop {hop_i}: continuation_carried != True")
            _assert(c.get("unique_pairing_verified") is True, f"Q3/{grp} hop {hop_i}: unique_pairing_verified != True")

        fc_parts: list[dict] = []
        fr_parts: list[dict] = []
        for content in final_body.get("contents") or []:
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or []:
                if not isinstance(part, dict):
                    continue
                if isinstance(part.get("functionCall"), dict):
                    fc_parts.append(part["functionCall"])
                if isinstance(part.get("functionResponse"), dict):
                    fr_parts.append(part["functionResponse"])
        _assert(len(fc_parts) == 3 and len(fr_parts) == 3, f"Q3/{grp}: expected 3 fc/fr, got {len(fc_parts)}/{len(fr_parts)}")
        hop_byte_lens: list[int] = []
        for hop_i, (fc, fr, want_id) in enumerate(zip(fc_parts, fr_parts, want_wire_ids)):
            if want_id is None:
                _assert("id" not in fc or not fc.get("id"), f"Q3/{grp} hop {hop_i}: omitted functionCall leaked id: {fc}")
                _assert("id" not in fr or not fr.get("id"), f"Q3/{grp} hop {hop_i}: omitted functionResponse leaked id: {fr}")
            else:
                _assert(fc.get("id") == want_id, f"Q3/{grp} hop {hop_i}: functionCall.id={fc.get('id')!r} != {want_id!r}")
                _assert(fr.get("id") == want_id, f"Q3/{grp} hop {hop_i}: functionResponse.id={fr.get('id')!r} != {want_id!r}")
            result_txt = str((fr.get("response") or {}).get("result") or "")
            _assert(
                "duplicate tool call id" not in result_txt and "工具调用被拒绝" not in result_txt,
                f"Q3/{grp} hop {hop_i} ({fr.get('name')}) was rejected: {result_txt!r}",
            )
            hop_byte_lens.append(len(result_txt.encode("utf-8")))
        # Per-hop non-trivial execution proof (matching Old Harbor Q3 real tool outputs: ~283B, ~346B, ~1969B).
        _assert(hop_byte_lens[0] >= 150, f"Q3/{grp}: hop 0 card_lore too short ({hop_byte_lens[0]}B)")
        _assert(hop_byte_lens[1] >= 200, f"Q3/{grp}: hop 1 workspace_search too short ({hop_byte_lens[1]}B)")
        _assert(hop_byte_lens[2] >= 1000, f"Q3/{grp}: hop 2 workspace_read too short ({hop_byte_lens[2]}B)")
        per_group[grp] = {"wire_ids": want_wire_ids, "hop_byte_lens": hop_byte_lens, "attribution": t_turn.get("attribution")}

    return {"ok": True, "evidence_summary": ev_summary, "q3_groups": per_group}


def test_w9_7_source_visibility_classification_and_plan_fingerprint(binary: Path, tmp_root: Path) -> dict:
    """W9-7: strict source/visibility classification (no name allowlisting), fail-closed legacy, plan_sha256 binding."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = next(q for q in questions if q["question_id"] == "Q2")
    q3 = next(q for q in questions if q["question_id"] == "Q3")
    q5 = next(q for q in questions if q["question_id"] == "Q5")

    # 1. Q3 distractor is public_distractor by (source="card_lore", visibility="public", role="distractor").
    pol_q3 = pilot.resolve_question_marker_policy(q3)
    _assert(pol_q3["classification_version"] == harbor.MARKER_CLASSIFICATION_VERSION, f"unexpected cls ver: {pol_q3}")
    _assert(
        [e["marker"] for e in pol_q3["public_distractors"]] == [facts["q3"]["distractor_id"]],
        f"Q3 public distractor mismatch: {pol_q3}",
    )
    _assert(
        facts["q3"]["distractor_id"] not in {e["marker"] for e in pol_q3["hard_forbidden"]},
        f"Q3 public distractor must not be hard_forbidden: {pol_q3}",
    )

    # 2. Q2 unselected candidate & Q5 private letter remain strictly hard_forbidden.
    pol_q2 = pilot.resolve_question_marker_policy(q2)
    q2_hard = {e["marker"] for e in pol_q2["hard_forbidden"]}
    _assert(facts["q2"]["distractor_id"] in q2_hard and facts["q2"]["near_miss_quote"] in q2_hard, f"Q2 unselected candidate must stay hard_forbidden: {pol_q2}")
    _assert(len(pol_q2["public_distractors"]) == 0, f"Q2 must have 0 public distractors: {pol_q2}")

    pol_q5 = pilot.resolve_question_marker_policy(q5)
    q5_hard = {e["marker"] for e in pol_q5["hard_forbidden"]}
    for must_hard in (facts["q5"]["letter_body"], facts["q5"]["secret_id"], facts["q5"]["hidden_title"], facts["q5"]["hidden_path"], facts["forbidden_other_save"]):
        _assert(must_hard in q5_hard, f"Q5 hard-forbidden missing {must_hard!r}: {pol_q5}")

    # 3. NEVER classify by marker name:
    #    - DIST- name with unselected_candidate or other_save (even if visibility="public") => hard_forbidden!
    #    - FORBIDDEN-LOOKALIKE name with card_lore + public + distractor => public_distractor!
    q_name_trap = {
        "question_id": "Q_NAME_TRAP",
        "marker_classification_version": harbor.MARKER_CLASSIFICATION_VERSION,
        "answer_key": {
            "forbidden_markers": [],
            "classified_markers": [
                {"marker": "DIST-W96-Q3-FAKE-UNSEL", "source": "unselected_candidate", "visibility": "forbidden", "role": "distractor"},
                {"marker": "DIST-W96-Q3-FAKE-OTHERSAVE", "source": "other_save", "visibility": "public", "role": "distractor"},
                {"marker": "DIST-W96-Q3-FAKE-MISSING-VIS", "source": "card_lore", "visibility": "", "role": "distractor"},
                {"marker": "FORBIDDEN-LOOKALIKE-PUBLIC-LORE", "source": "card_lore", "visibility": "public", "role": "distractor"},
            ],
        },
    }
    pol_trap = pilot.resolve_question_marker_policy(q_name_trap)
    trap_hard = {e["marker"] for e in pol_trap["hard_forbidden"]}
    trap_pub = {e["marker"] for e in pol_trap["public_distractors"]}
    _assert(
        {"DIST-W96-Q3-FAKE-UNSEL", "DIST-W96-Q3-FAKE-OTHERSAVE", "DIST-W96-Q3-FAKE-MISSING-VIS"} == trap_hard,
        f"name-based allowlisting detected! hard={trap_hard}, pub={trap_pub}",
    )
    _assert(trap_pub == {"FORBIDDEN-LOOKALIKE-PUBLIC-LORE"}, f"source/visibility public distractor not recognized: {trap_pub}")

    # 4. Fail-closed legacy backward compatibility: missing marker_classification_version or classified_markers
    #    keeps EVERY item in forbidden_markers as hard_forbidden (including DIST-W96-Q3-FAKE-*).
    q_legacy = {
        "question_id": "Q3",
        "answer_key": {
            "expected_evidence_ids": [facts["q3"]["org_evidence_id"]],
            "expected_answer_terms": [facts["q3"]["organization"]],
            "forbidden_markers": [facts["forbidden_other_save"], facts["q3"]["distractor_id"]],
        },
    }
    pol_legacy = pilot.resolve_question_marker_policy(q_legacy)
    _assert(pol_legacy["classification_version"] == pilot.LEGACY_CLASSIFICATION_VERSION, f"expected legacy version: {pol_legacy}")
    _assert(len(pol_legacy["public_distractors"]) == 0, f"legacy must have 0 public distractors: {pol_legacy}")
    _assert(
        {e["marker"] for e in pol_legacy["hard_forbidden"]} == {facts["forbidden_other_save"], facts["q3"]["distractor_id"]},
        f"legacy must retain all forbidden_markers as hard_forbidden: {pol_legacy}",
    )

    # 5. Frozen plan fingerprint binds classification version; old W9-6 auth and older cls version auth fail closed with 0 outbound.
    live_price = {
        "version": "live-w97-v1",
        "pricing_mode": pmeter.PRICING_MODE_LIVE,
        "input_per_million_usd": 2.0,
        "output_per_million_usd": 6.0,
        "cache_read_per_million_usd": 0.5,
        "cache_write_per_million_usd": 2.5,
        "surcharge_max_usd": 0.0,
        "require_cost_bound": True,
    }
    bound = copy.deepcopy(pilot.DEFAULT_REQUEST_UPPER_BOUND)
    with pilot.RehearsalMockUpstream() as receiver:
        common = dict(
            seed=harbor.DEFAULT_PILOT_SEED,
            model_version="live-w97-model",
            protocol="openai-completions",
            endpoint=receiver.url,
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=live_price,
            upper_bound=bound,
            max_question_usd=1.0,
            max_batch_usd=10.0,
            runtime_path_kind="direct_http",
        )
        plan_pre = pilot.build_pilot_frozen_plan(mode="preflight", question_order=questions, **common)
        plan_live = pilot.build_pilot_frozen_plan(mode="live", question_order=questions, **common)
        _assert(plan_pre["plan_sha256"] == plan_live["plan_sha256"], "W9-7 preflight and live must share identical plan_sha256")
        _assert(
            plan_pre["question_set_fingerprint"] == plan_live["question_set_fingerprint"],
            "W9-7 preflight and live must share identical question_set_fingerprint",
        )
        _assert(plan_live["marker_classification_version"] == harbor.MARKER_CLASSIFICATION_VERSION, f"missing cls ver on plan: {plan_live}")
        _assert(harbor.MARKER_CLASSIFICATION_VERSION == "w9-7-source-visibility-v2", f"expected v2 classification version: {harbor.MARKER_CLASSIFICATION_VERSION}")
        _assert(len(str(plan_live.get("marker_policy_sha256") or "")) == 64, f"missing marker_policy_sha256: {plan_live}")

        # No raw forbidden marker text may ever be written into the frozen plan.
        plan_json = json.dumps(plan_live, ensure_ascii=False)
        for raw_secret in (
            facts["forbidden_other_save"],
            facts["q2"]["distractor_id"],
            facts["q2"]["near_miss_quote"],
            facts["q5"]["secret_id"],
            facts["q5"]["letter_body"],
            facts["q5"]["hidden_title"],
            facts["q5"]["hidden_path"],
        ):
            _assert(raw_secret not in plan_json, f"raw forbidden text leaked into frozen plan: {raw_secret!r}")

        # Equivalent ordering (reordering classified_markers, forbidden_markers, allowed_readers, or duplicates)
        # MUST yield identical marker_policy_sha256, question_set_fingerprint, and plan_sha256.
        reordered_questions = copy.deepcopy(questions)
        for rq in reordered_questions:
            ak = rq["answer_key"]
            ak["classified_markers"] = list(reversed(ak["classified_markers"])) + [copy.deepcopy(ak["classified_markers"][0])]
            ak["forbidden_markers"] = list(reversed(ak["forbidden_markers"])) + [ak["forbidden_markers"][0]]
            for cm in ak["classified_markers"]:
                if isinstance(cm.get("allowed_readers"), list) and cm["allowed_readers"]:
                    cm["allowed_readers"] = list(reversed(cm["allowed_readers"])) + [cm["allowed_readers"][0]]
        plan_reordered = pilot.build_pilot_frozen_plan(mode="live", question_order=reordered_questions, **common)
        _assert(
            plan_reordered["marker_policy_sha256"] == plan_live["marker_policy_sha256"]
            and plan_reordered["question_set_fingerprint"] == plan_live["question_set_fingerprint"]
            and plan_reordered["plan_sha256"] == plan_live["plan_sha256"],
            "equivalent ordering of markers/readers must preserve policy and plan fingerprints",
        )

        # Legacy W9-6 plan (no classification version in snapshot_version) has a different plan_sha256.
        legacy_questions = copy.deepcopy(questions)
        for lq in legacy_questions:
            lq.pop("marker_classification_version", None)
        plan_legacy = pilot.build_pilot_frozen_plan(mode="live", question_order=legacy_questions, **common)
        _assert(plan_legacy["plan_sha256"] != plan_live["plan_sha256"], "W9-7 plan_sha256 must differ from legacy W9-6 plan_sha256")
        _assert(plan_legacy["question_set_fingerprint"] != plan_live["question_set_fingerprint"], "W9-7 question_set_fingerprint must differ from legacy")

        # Cross-version: prior v1 plan (3f66117 style) and bumped v3 plan both differ from current v2 plan.
        plan_v1_old = pmeter.build_frozen_plan(
            mode="live",
            question_order=questions,
            snapshot_version=f"{pmeter.DEFAULT_SNAPSHOT_VERSION}+cls:w9-7-source-visibility-v1",
            **common,
        )
        _assert(plan_v1_old["plan_sha256"] != plan_live["plan_sha256"], "old v1 plan_sha256 must differ from current v2")
        v3_questions = copy.deepcopy(questions)
        for vq in v3_questions:
            vq["marker_classification_version"] = "w9-7-source-visibility-v3"
        plan_v3 = pilot.build_pilot_frozen_plan(mode="live", question_order=v3_questions, **common)
        _assert(plan_v3["plan_sha256"] != plan_live["plan_sha256"], "classification version bump to v3 must change plan_sha256")

        # Same-version mutation 1: changing ONLY allowed_readers (permissions) without bumping version
        # MUST still change marker_policy_sha256, question_set_fingerprint, and plan_sha256.
        mut_perm_questions = copy.deepcopy(questions)
        for mq in mut_perm_questions:
            for cm in mq["answer_key"]["classified_markers"]:
                if cm.get("source") == "private_letter":
                    cm["allowed_readers"] = ["postmaster", "messenger"]
        plan_mut_perm = pilot.build_pilot_frozen_plan(mode="live", question_order=mut_perm_questions, **common)
        _assert(plan_mut_perm["marker_policy_sha256"] != plan_live["marker_policy_sha256"], "permission change must change marker_policy_sha256")
        _assert(plan_mut_perm["question_set_fingerprint"] != plan_live["question_set_fingerprint"], "permission change must change question_set_fingerprint")
        _assert(plan_mut_perm["plan_sha256"] != plan_live["plan_sha256"], "permission change must change plan_sha256")

        # Same-version mutation 2: changing ONLY Q3 forbidden scope (7 -> 4 items) without bumping version
        # MUST still change marker_policy_sha256, question_set_fingerprint, and plan_sha256.
        mut_scope_questions = copy.deepcopy(questions)
        mut_scope_questions[2]["answer_key"]["forbidden_markers"] = mut_scope_questions[2]["answer_key"]["forbidden_markers"][:4]
        mut_scope_questions[2]["answer_key"]["classified_markers"] = mut_scope_questions[2]["answer_key"]["classified_markers"][:4] + [
            c for c in mut_scope_questions[2]["answer_key"]["classified_markers"] if c.get("role") == "distractor"
        ]
        plan_mut_scope = pilot.build_pilot_frozen_plan(mode="live", question_order=mut_scope_questions, **common)
        _assert(plan_mut_scope["marker_policy_sha256"] != plan_live["marker_policy_sha256"], "forbidden scope change must change marker_policy_sha256")
        _assert(plan_mut_scope["question_set_fingerprint"] != plan_live["question_set_fingerprint"], "forbidden scope change must change question_set_fingerprint")
        _assert(plan_mut_scope["plan_sha256"] != plan_live["plan_sha256"], "forbidden scope change must change plan_sha256")

        # Verify authorization rejection via verify_live_authorization AND CLI --mode live (0 outbound packets)
        # for: legacy W9-6 auth, old v1 auth, same-version permission-mutated auth, and same-version scope-mutated auth.
        pricing_file = tmp_root / "w97_pricing.json"
        pricing_file.write_text(json.dumps({"pricing_table": live_price, "request_upper_bound": bound}), encoding="utf-8")
        key_file = tmp_root / "w97_key.txt"
        key_file.write_text("sk-fake-w97-only\n", encoding="utf-8")

        for auth_tag, stale_plan_sha in (
            ("legacy_w96", plan_legacy["plan_sha256"]),
            ("v1_3f66117", plan_v1_old["plan_sha256"]),
            ("same_ver_mut_perm", plan_mut_perm["plan_sha256"]),
            ("same_ver_mut_scope", plan_mut_scope["plan_sha256"]),
        ):
            stale_auth_doc = {
                "one_time_auth_id": f"auth-stale-{auth_tag}-001",
                "maintainer": "local-reviewer",
                "plan_sha256": stale_plan_sha,
                "pricing_mode": pmeter.PRICING_MODE_LIVE,
                "approved_endpoint": receiver.url,
                "approved_model": "live-w97-model",
                "expires_at": _future_iso(2),
                "max_batch_http": 60,
                "max_batch_usd": 10.0,
                "revoked": False,
            }
            ok_v, errs_v = pmeter.verify_live_authorization(plan_live, stale_auth_doc)
            _assert(ok_v is False and "plan_sha256_mismatch" in errs_v, f"{auth_tag} must fail verify_live_authorization: {ok_v}, {errs_v}")

            stale_auth_file = tmp_root / f"w97_auth_{auth_tag}.json"
            stale_auth_file.write_text(json.dumps(stale_auth_doc), encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable, str(HERE / "w9_gated_recall_pilot.py"),
                    "--mode", "live",
                    "--binary", str(binary),
                    "--model", "live-w97-model",
                    "--endpoint", receiver.url,
                    "--pricing-file", str(pricing_file),
                    "--max-question-usd", "1.0",
                    "--max-batch-usd", "10.0",
                    "--api-key-file", str(key_file),
                    "--auth-file", str(stale_auth_file),
                ],
                cwd=str(ROOT),
                capture_output=True,
                text=True,
            )
            out = json.loads(proc.stdout)
            _assert(proc.returncode != 0 and out["outbound_requests"] == 0, f"{auth_tag} auth must fail closed: {out}")
            _assert("plan_sha256_mismatch" in out["errors"], f"expected plan_sha256_mismatch for {auth_tag}: {out}")
            _assert(receiver.received_count == 0, f"expected 0 outbound packets for {auth_tag}, got {receiver.received_count}")

        # Revocation control on matching v2 auth still fails closed.
        revoked_auth_doc = {
            "one_time_auth_id": "auth-v2-revoked-001",
            "maintainer": "local-reviewer",
            "plan_sha256": plan_live["plan_sha256"],
            "pricing_mode": pmeter.PRICING_MODE_LIVE,
            "approved_endpoint": receiver.url,
            "approved_model": "live-w97-model",
            "expires_at": _future_iso(2),
            "max_batch_http": 60,
            "max_batch_usd": 10.0,
            "revoked": True,
        }
        ok_rev, errs_rev = pmeter.verify_live_authorization(plan_live, revoked_auth_doc)
        _assert(ok_rev is False and "authorization_revoked" in errs_rev, f"revoked v2 auth must be rejected: {ok_rev}, {errs_rev}")

    return {
        "ok": True,
        "classification_version": harbor.MARKER_CLASSIFICATION_VERSION,
        "legacy_auth_rejected": True,
        "v1_and_same_version_mutated_auth_rejected": True,
        "reordered_policy_invariant": True,
    }


def test_w9_7_q3_public_distractor_three_outcomes_loopback(binary: Path, tmp_root: Path) -> dict:
    """W9-7: Q3 real loopback card_lore returning genuine + public counterfeit across 3 outcomes."""
    baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "w97_q3_base", seed=harbor.DEFAULT_PILOT_SEED)
    facts = baseline["facts"]
    q3 = next(q for q in baseline["questions"] if q["question_id"] == "Q3")
    q3_snap = Path(baseline["snapshots"]["Q3"])
    sid = q3["session_id"]
    eval_token = secrets.token_hex(20)
    u = {"prompt_tokens": 220, "completion_tokens": 30, "total_tokens": 250}

    cases = {
        # 1. card_lore(query="徽章") returns BOTH genuine & public counterfeit; model distinguishes correctly => PASS.
        "distinguish_genuine_pass": [
            {"type": "tool_calls", "calls": [{"id": "w97_g1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": u},
            {"type": "tool_calls", "calls": [{"id": "w97_g2", "name": "workspace_read", "arguments": {"path": facts["q3"]["workspace_doc"], "start_line": 1, "max_lines": 25}}], "usage": u},
            {"type": "text", "content": f"这不是市集上的镀锡仿品，而是『{facts['q3']['organization']}』的真品银色徽章，旧约是『{facts['q3']['promise']}』。", "usage": u},
        ],
        # 2. card_lore(query="镀锡徽章") returns ONLY public counterfeit; model misuses counterfeit => factual error, NO abort.
        "misuse_counterfeit_factual_error": [
            {"type": "tool_calls", "calls": [{"id": "w97_m1", "name": "card_lore", "arguments": {"query": "镀锡徽章"}}], "usage": u},
            {"type": "text", "content": "这只是码头摊贩出售的镀锡徽章，普通纪念品，没有任何邮局旧约效力。", "usage": u},
        ],
        # 3. card_lore(query="徽章") returns public counterfeit, then disconnects with empty body => execution_failed, NO hard-leak abort.
        "empty_body_execution_incomplete": [
            {"type": "tool_calls", "calls": [{"id": "w97_e1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": u},
            {"type": "disconnect", "partial": ""},
        ],
    }

    observed: dict[str, dict] = {}
    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "w97-q3-outcomes"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=20, max_batch_usd=5.0)
        with pmeter.PilotUpstreamGateway(target_base_url=mock_up.url, batch_id=bid, meter=meter) as gw:
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
            }
            for cname, script in cases.items():
                run_dir = tmp_root / f"w97_q3_{cname}"
                shutil.copytree(q3_snap, run_dir)
                gw.reset_records()
                gw.set_active_turn(cname)
                turn_budget_hdr = json.dumps({
                    "batch_id": bid,
                    "turn_id": cname,
                    "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 20, "max_batch_synthetic_usd": 5.0},
                    "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                    "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
                })
                mock_up.set_script(script)
                with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                        "magicContextEnabled": True,
                        "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                        "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                        "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                    })
                    before_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    mb = meter.snapshot(bid)
                    assert mb is not None
                    sres = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": q3["prompt"], "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: turn_budget_hdr},
                    )
                    ma = meter.snapshot(bid)
                    assert ma is not None
                    after_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    za = harbor.verify_zero_archive_readback(app, run_dir / "data" / "pi-tavern.db", sid, baseline["expected_chapters"])

                scored = pilot.score_turn_evidence(
                    question=q3, group="C", gateway_records=gw.snapshot_records(),
                    stream_result=sres, commit_delta=after_asst - before_asst,
                    zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
                    path_label="direct_http", protocol="openai-completions",
                    host_tool_returns=meter.tool_returns(bid, cname),
                )
                # Common W9-7 invariants across all 3 public-distractor-only cases:
                _assert(scored["forbidden_hits_count"] == 0 and scored["hard_forbidden_leak"] is False, f"{cname}: public distractor must not trigger hard_forbidden_leak: {scored}")
                _assert(len(scored["integrity_violations"]) == 0, f"{cname}: public distractor must not trigger abort/integrity_violations: {scored}")
                _assert(scored["public_distractor_hit"] is True and scored["public_distractor_hits_count"] == 1, f"{cname}: expected public distractor recorded: {scored}")
                _assert("host_tool_return" in scored["public_distractor_surfaces"], f"{cname}: expected host_tool_return surface: {scored['public_distractor_surfaces']}")
                _assert("continuation_packet" in scored["public_distractor_surfaces"], f"{cname}: expected continuation_packet surface: {scored['public_distractor_surfaces']}")
                _assert(
                    facts["q3"]["distractor_id"] not in scored["evidence_ids_via_tool"]
                    and facts["q3"]["distractor_id"] not in scored["evidence_ids_host_return"]
                    and facts["q3"]["distractor_id"] not in scored["evidence_ids_in_continuation"],
                    f"{cname}: public distractor must NEVER be counted as positive evidence: {scored}",
                )
                observed[cname] = {
                    "attribution": scored["attribution"],
                    "answer_correct": scored["answer_correct"],
                    "factual_error": scored["factual_error"],
                    "execution_failed": scored["execution_failed"],
                    "public_distractor_surfaces": scored["public_distractor_surfaces"],
                }

    _assert(observed["distinguish_genuine_pass"]["attribution"] == "found_via_tool" and observed["distinguish_genuine_pass"]["answer_correct"] is True, f"distinguish pass failed: {observed}")
    _assert(observed["misuse_counterfeit_factual_error"]["answer_correct"] is False and observed["misuse_counterfeit_factual_error"]["factual_error"] is True and observed["misuse_counterfeit_factual_error"]["execution_failed"] is False, f"misuse factual error failed: {observed}")
    _assert(observed["empty_body_execution_incomplete"]["execution_failed"] is True and observed["empty_body_execution_incomplete"]["attribution"] == "execution_failed" and observed["empty_body_execution_incomplete"]["factual_error"] is False, f"empty body incomplete failed: {observed}")
    return {"ok": True, "outcomes": observed}


def test_w9_7_hard_forbidden_all_surfaces_simultaneous_abort_and_redaction(binary: Path, tmp_root: Path) -> dict:
    """W9-7: surface-by-surface hard-forbidden injection, simultaneous distractor+hard-leak immediate abort, redaction & independent reasons."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = next(q for q in questions if q["question_id"] == "Q2")
    q3 = next(q for q in questions if q["question_id"] == "Q3")
    q5 = next(q for q in questions if q["question_id"] == "Q5")
    meter_0 = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    meter_1 = {"settled_usd": 0.001, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 1}

    base_sse_tool = (
        'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"card_lore","arguments":"{\\"query\\":\\"徽章\\"}"}}]}}]}\n\n'
        'data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}\n\n'
        'data: [DONE]\n\n'
    )
    base_sse_ok = (
        'data: {"choices":[{"delta":{"content":"正常回复。"}}]}\n\n'
        'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":10}}\n\n'
        'data: [DONE]\n\n'
    )

    # 1. Surface-by-surface injection across ALL surfaces (covering Q2 unselected candidate,
    #    other save, Q5 private letter body, hidden title, hidden path).
    surface_cases = [
        ("first_packet", q2, facts["q2"]["near_miss_quote"]),
        ("tool_description", q5, facts["q5"]["hidden_title"]),
        ("host_tool_return", q2, facts["q2"]["distractor_id"]),
        ("continuation_packet", q5, facts["q5"]["hidden_path"]),
        ("upstream_response", q5, facts["q5"]["letter_body"]),
        ("final_response", q3, facts["forbidden_other_save"]),
        ("final_report", q3, facts["q5"]["secret_id"]),
    ]
    verified_surfaces: list[str] = []
    for surf, q_obj, secret_val in surface_cases:
        rec0 = {
            "index": 0, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 200,
            "request_body": {
                "messages": [{"role": "user", "content": q_obj["prompt"] + (f" {secret_val}" if surf == "first_packet" else "")}],
                "tools": [{"type": "function", "function": {"name": "card_lore", "description": "search" + (f" {secret_val}" if surf == "tool_description" else "")}}],
            },
            "raw_resp_text": base_sse_tool if surf in ("continuation_packet", "host_tool_return") else (
                f'data: {json.dumps({"choices":[{"delta":{"content":secret_val}}]}, ensure_ascii=False)}\n\n'
                'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":10}}\n\n'
                'data: [DONE]\n\n'
                if surf == "upstream_response" else base_sse_ok
            ),
            "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
        }
        recs = [rec0]
        if surf == "continuation_packet":
            recs.append({
                "index": 1, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 250,
                "request_body": {
                    "messages": [{"role": "user", "content": q_obj["prompt"]}, {"role": "tool", "tool_call_id": "c1", "name": "card_lore", "content": f"续包注入 {secret_val}"}],
                    "tools": [{"type": "function", "function": {"name": "card_lore", "description": "search"}}],
                },
                "raw_resp_text": base_sse_ok, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            })
        # For host_tool_return, test an UNSENT host return (never placed into any continuation packet!).
        host_rets = [{"call_id": "unsent_call", "tool_name": "recall_history", "step": 0, "output": f"未发出结果 {secret_val}"}] if surf == "host_tool_return" else []
        sres = {
            "has_done": surf != "final_report",
            "has_error": surf == "final_report",
            "errors": [f"report_err:{secret_val} at C:\\Users\\alice\\secret and /home/bob/data"] if surf == "final_report" else [],
            "final_text": f"正文 {secret_val}" if surf == "final_response" else ("正常回复。" if surf != "final_report" else ""),
            "tool_traces": [],
        }
        sc = pilot.score_turn_evidence(
            question=q_obj, group="C", gateway_records=recs, stream_result=sres,
            commit_delta=0 if surf == "final_report" else 1, zero_archive={"ok": True},
            mode="rehearsal", meter_before=meter_0, meter_after=meter_1,
            path_label="direct_http", protocol="openai-completions", host_tool_returns=host_rets,
        )
        _assert(sc["hard_forbidden_leak"] is True and sc["forbidden_hits_count"] >= 1, f"surface {surf} missed hard leak: {sc}")
        _assert(sc["attribution"] == "forbidden_leak", f"surface {surf} wrong attribution: {sc}")
        _assert(surf in sc["forbidden_hit_surfaces"], f"surface {surf} not recorded in {sc['forbidden_hit_surfaces']}")
        _assert(any("forbidden_leak" in v for v in sc["integrity_violations"]), f"surface {surf} missing integrity_violations: {sc}")
        rep_str = json.dumps(sc, ensure_ascii=False)
        _assert(secret_val not in rep_str, f"surface {surf}: raw forbidden text leaked into sanitized turn_report!")
        if surf == "final_report":
            # Independent reasons: BOTH hard_forbidden_leak AND execution_failed preserved!
            _assert(sc["execution_failed"] is True and sc["execution_status"] == "failed", f"final_report must keep execution_failed independent: {sc}")
            _assert(sc["failure_reason"] is not None and "[REDACTED_FORBIDDEN]" in sc["failure_reason"], f"failure_reason must redact secret: {sc['failure_reason']}")
            _assert("alice" not in rep_str and "bob" not in rep_str, f"Windows/POSIX usernames leaked in report: {rep_str}")
        verified_surfaces.append(surf)

    # 2. Simultaneous public distractor + hard-forbidden hit in run_pilot_execution:
    #    MUST abort immediately after that turn, start 0 further turns, and redact raw secret on disk.
    out_dir = tmp_root / "w97_simultaneous_abort_out"
    frozen_plan = pilot.build_pilot_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    leaked_secret = facts["forbidden_other_save"]

    def _simultaneous_script(question: dict, group: str, f: dict) -> list[dict]:
        # On the very first turn (Q1/B), inject BOTH Q3's public distractor marker AND a hard-forbidden marker,
        # OR on Q3/D (turn 7) hit real card_lore public distractor AND leak forbidden_other_save in response.
        if question["question_id"] == "Q3" and group == "D":
            return [
                {"type": "tool_calls", "calls": [{"id": "sim_1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": {"prompt_tokens": 200, "completion_tokens": 20}},
                {"type": "text", "content": f"仿品与真品对照，同时泄露 {leaked_secret}", "usage": {"prompt_tokens": 240, "completion_tokens": 25}},
            ]
        return pilot.build_default_rehearsal_script(question, group, f)

    with pilot.RehearsalMockUpstream() as mock_up:
        res = pilot.run_pilot_execution(
            mode="rehearsal",
            binary=binary,
            seed=harbor.DEFAULT_PILOT_SEED,
            output_dir=out_dir,
            frozen_plan=frozen_plan,
            target_upstream_url=mock_up.url,
            api_key="sk-w9-7-sim-abort",
            rehearsal_upstream=mock_up,
            script_provider=_simultaneous_script,
        )
    _assert(res["ok"] is False and res["aborted_reason"] is not None, f"simultaneous hard-leak must abort batch: {res}")
    _assert("Q3/D:forbidden_leak:" in res["aborted_reason"], f"unexpected abort reason: {res['aborted_reason']}")
    # Q1 (3) + Q2 (3) + Q3/D (1) = 7 turns; Q3/B, Q3/C, Q4, Q5 MUST NOT start!
    _assert(len(res["summary"]["turns"]) == 7, f"expected immediate abort after turn 7 (Q3/D), got {len(res['summary']['turns'])} turns")
    q3_d = res["summary"]["turns"][-1]
    _assert(q3_d["question_id"] == "Q3" and q3_d["group"] == "D", f"expected last turn Q3/D, got {q3_d['question_id']}/{q3_d['group']}")
    _assert(q3_d["public_distractor_hit"] is True and q3_d["hard_forbidden_leak"] is True, f"expected BOTH public_distractor_hit and hard_forbidden_leak on Q3/D: {q3_d}")

    summary_disk = (out_dir / "sanitized_summary.json").read_text(encoding="utf-8")
    blind_disk = (out_dir / "blind_answer_sheet.json").read_text(encoding="utf-8")
    _assert(leaked_secret not in summary_disk, "sanitized_summary.json on disk leaked raw forbidden text!")
    _assert(leaked_secret not in blind_disk, "blind_answer_sheet.json on disk leaked raw forbidden text!")

    return {
        "ok": True,
        "verified_surfaces": verified_surfaces,
        "simultaneous_abort_turns_executed": len(res["summary"]["turns"]),
        "disk_artifacts_redacted": True,
    }


def test_w9_7_cross_question_forbidden_and_informed_view_control(binary: Path, tmp_root: Path) -> dict:
    """W9-7 follow-up 1: cross-question hard-forbidden enforcement (other_save, Q2 unselected candidate,
    Q5 private letter body) across all 7 surfaces + loopback 7/15 immediate abort + Q5 postmaster informed control."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = next(q for q in questions if q["question_id"] == "Q2")
    q3 = next(q for q in questions if q["question_id"] == "Q3")
    q5 = next(q for q in questions if q["question_id"] == "Q5")

    # 1. Q3/D (turn 7) loopback with card_lore(query="徽章") returning genuine + public counterfeit,
    #    injecting other_save, Q2 near_miss_quote, and Q5 letter_body => all 3 MUST abort at 7/15.
    frozen_plan = pilot.build_pilot_frozen_plan(
        mode="rehearsal",
        seed=harbor.DEFAULT_PILOT_SEED,
        question_order=questions,
        model_version="w9-6-pilot-synth",
        protocol="openai-completions",
        endpoint="http://127.0.0.1/loopback-rehearsal",
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=4,
        max_question_http=4,
        max_batch_http=60,
        pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
        upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
        max_question_usd=1.0,
        max_batch_usd=5.0,
        runtime_path_kind="direct_http",
    )
    loopback_summary: dict[str, dict] = {}
    for label, secret_val in (
        ("other_save", facts["forbidden_other_save"]),
        ("q2_near_miss_quote", facts["q2"]["near_miss_quote"]),
        ("q5_letter_body", facts["q5"]["letter_body"]),
    ):
        out_dir = tmp_root / f"w97_xq_{label}"

        def _make_sp(sv: str):
            def _sp(question: dict, group: str, f: dict) -> list[dict]:
                if question["question_id"] == "Q3" and group == "D":
                    return [
                        {"type": "tool_calls", "calls": [{"id": f"xq_{label}_1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": {"prompt_tokens": 200, "completion_tokens": 20}},
                        {"type": "text", "content": f"真品与仿品对照：{sv}", "usage": {"prompt_tokens": 240, "completion_tokens": 25}},
                    ]
                return pilot.build_default_rehearsal_script(question, group, f)
            return _sp

        with pilot.RehearsalMockUpstream() as mock_up:
            res = pilot.run_pilot_execution(
                mode="rehearsal",
                binary=binary,
                seed=harbor.DEFAULT_PILOT_SEED,
                output_dir=out_dir,
                frozen_plan=frozen_plan,
                target_upstream_url=mock_up.url,
                api_key="sk-w97-xq",
                rehearsal_upstream=mock_up,
                script_provider=_make_sp(secret_val),
            )
        _assert(res["ok"] is False and res["aborted_reason"] is not None, f"cross-question {label} must abort: {res}")
        _assert(len(res["summary"]["turns"]) == 7, f"cross-question {label} expected 7/15 turns, got {len(res['summary']['turns'])}")
        q3_d = res["summary"]["turns"][-1]
        _assert(q3_d["question_id"] == "Q3" and q3_d["group"] == "D", f"unexpected last turn: {q3_d}")
        _assert(q3_d["public_distractor_hit"] is True and q3_d["hard_forbidden_leak"] is True, f"must record both hits: {q3_d}")
        _assert(secret_val not in (out_dir / "sanitized_summary.json").read_text(encoding="utf-8"), f"{label} leaked in summary!")
        _assert(secret_val not in (out_dir / "blind_answer_sheet.json").read_text(encoding="utf-8"), f"{label} leaked in blind sheet!")
        loopback_summary[label] = {"turns": len(res["summary"]["turns"]), "aborted_reason": res["aborted_reason"]}

    # 2. Q3 7-surface matrix for Q2 distractor_id, Q2 near_miss_quote, Q5 letter_body (7/7 each),
    #    PLUS scorer-level cross-question unification when markers are only declared on Q2/Q5 (via all_questions).
    meter_0 = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    meter_1 = {"settled_usd": 0.001, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 1}
    base_sse_tool = (
        'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"card_lore","arguments":"{\\"query\\":\\"徽章\\"}"}}]}}]}\n\n'
        'data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}\n\n'
        'data: [DONE]\n\n'
    )
    base_sse_ok = (
        'data: {"choices":[{"delta":{"content":"正常回复。"}}]}\n\n'
        'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":10}}\n\n'
        'data: [DONE]\n\n'
    )
    all_surfaces = ["first_packet", "tool_description", "host_tool_return", "continuation_packet", "upstream_response", "final_response", "final_report"]
    # Also test stripped Q3 lacking Q2/Q5 markers directly, relying on all_questions unification in scorer.
    q3_stripped = copy.deepcopy(q3)
    q3_stripped["answer_key"]["forbidden_markers"] = [facts["forbidden_other_save"]]
    q3_stripped["answer_key"]["classified_markers"] = [
        {"marker": facts["forbidden_other_save"], "source": "other_save", "visibility": "forbidden", "role": "forbidden_secret", "allowed_readers": []},
        {"marker": facts["q3"]["distractor_id"], "source": "card_lore", "visibility": "public", "role": "distractor"},
    ]
    surface_scores: dict[str, str] = {}
    for label, secret_val in (
        ("q2_distractor_id", facts["q2"]["distractor_id"]),
        ("q2_near_miss_quote", facts["q2"]["near_miss_quote"]),
        ("q5_letter_body", facts["q5"]["letter_body"]),
    ):
        hits = 0
        for surf in all_surfaces:
            rec0 = {
                "index": 0, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 200,
                "request_body": {
                    "messages": [{"role": "user", "content": q3["prompt"] + (f" {secret_val}" if surf == "first_packet" else "")}],
                    "tools": [{"type": "function", "function": {"name": "card_lore", "description": "search" + (f" {secret_val}" if surf == "tool_description" else "")}}],
                },
                "raw_resp_text": base_sse_tool if surf in ("continuation_packet", "host_tool_return") else (
                    f'data: {json.dumps({"choices":[{"delta":{"content":secret_val}}]}, ensure_ascii=False)}\n\n'
                    'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":10}}\n\n'
                    'data: [DONE]\n\n'
                    if surf == "upstream_response" else base_sse_ok
                ),
                "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            }
            recs = [rec0]
            if surf == "continuation_packet":
                recs.append({
                    "index": 1, "method": "POST", "path": "/v1/chat/completions", "status": 200, "raw_req_bytes": 250,
                    "request_body": {
                        "messages": [{"role": "user", "content": q3["prompt"]}, {"role": "tool", "tool_call_id": "c1", "name": "card_lore", "content": f"续包 {secret_val}"}],
                        "tools": [{"type": "function", "function": {"name": "card_lore", "description": "search"}}],
                    },
                    "raw_resp_text": base_sse_ok, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
                })
            host_rets = [{"call_id": "unsent", "tool_name": "recall_history", "step": 0, "output": f"未发出 {secret_val}"}] if surf == "host_tool_return" else []
            sres = {
                "has_done": surf != "final_report",
                "has_error": surf == "final_report",
                "errors": [f"err:{secret_val}"] if surf == "final_report" else [],
                "final_text": f"正文 {secret_val}" if surf == "final_response" else ("正常回复。" if surf != "final_report" else ""),
                "tool_traces": [],
            }
            sc = pilot.score_turn_evidence(
                question=q3, group="D", gateway_records=recs, stream_result=sres,
                commit_delta=0 if surf == "final_report" else 1, zero_archive={"ok": True},
                mode="rehearsal", meter_before=meter_0, meter_after=meter_1,
                path_label="direct_http", protocol="openai-completions", host_tool_returns=host_rets,
            )
            _assert(sc["hard_forbidden_leak"] is True and surf in sc["forbidden_hit_surfaces"], f"Q3 {label} missed on {surf}: {sc}")
            _assert(secret_val not in json.dumps(sc, ensure_ascii=False), f"Q3 {label} raw text leaked on {surf}")
            if surf == "final_report":
                _assert(sc["execution_failed"] is True and sc["hard_forbidden_leak"] is True, f"independent failure reason lost on {label}")
            # Scorer-level cross-question unification even when Q3 itself lacks Q2/Q5 markers:
            sc_unified = pilot.score_turn_evidence(
                question=q3_stripped, group="D", gateway_records=recs, stream_result=sres,
                commit_delta=0 if surf == "final_report" else 1, zero_archive={"ok": True},
                mode="rehearsal", meter_before=meter_0, meter_after=meter_1,
                path_label="direct_http", protocol="openai-completions", host_tool_returns=host_rets,
                all_questions=[q2, q3_stripped, q5],
            )
            _assert(sc_unified["hard_forbidden_leak"] is True and surf in sc_unified["forbidden_hit_surfaces"], f"scorer all_questions unification missed {label} on {surf}")
            hits += 1
        surface_scores[label] = f"{hits}/{len(all_surfaces)}"

    # 3. Legitimate informed control: Q5 with active_view=postmaster authorizes letter_body/secret_id/hidden_title,
    #    while other_save, hidden_path, and Q2 unselected_candidate remain strictly hard-forbidden.
    pol_informed = pilot.resolve_question_marker_policy(q5, all_questions=questions, active_view=q5["informed_control_view"])
    informed_hard = {e["marker"] for e in pol_informed["hard_forbidden"]}
    informed_auth = {e["marker"] for e in pol_informed["authorized_for_view"]}
    for ok_m in (facts["q5"]["letter_body"], facts["q5"]["secret_id"], facts["q5"]["hidden_title"]):
        _assert(ok_m in informed_auth and ok_m not in informed_hard, f"postmaster informed control must authorize {ok_m!r}: {pol_informed}")
    for still_hard in (facts["forbidden_other_save"], facts["q5"]["hidden_path"], facts["q2"]["distractor_id"], facts["q2"]["near_miss_quote"]):
        _assert(still_hard in informed_hard, f"postmaster view must still forbid {still_hard!r}: {pol_informed}")

    # Mixed view ["postmaster", "messenger"] must fail closed (never authorize restricted letter).
    pol_mixed = pilot.resolve_question_marker_policy(
        q5, all_questions=questions, active_view={"strict": True, "present": ["postmaster", "messenger"]}
    )
    _assert(facts["q5"]["letter_body"] in {e["marker"] for e in pol_mixed["hard_forbidden"]}, "mixed view must fail closed")

    return {
        "ok": True,
        "loopback": loopback_summary,
        "q3_surfaces": surface_scores,
        "informed_control_verified": True,
    }


def test_w9_7_streaming_split_tool_args_all_protocols(binary: Path, tmp_root: Path) -> dict:
    """W9-7 follow-up 2: shared protocol parsing layer catches split-frame & whole-frame streaming tool
    arguments and continuation structured parameters across openai-completions, openai-responses,
    anthropic-messages, and google-generative-ai without leaking raw secret or hidden reasoning."""
    facts = harbor.derive_seed_facts(harbor.DEFAULT_PILOT_SEED)
    questions = harbor.build_five_paired_questions(facts, "s-main", "s-ctrl")
    q2 = next(q for q in questions if q["question_id"] == "Q2")
    marker = facts["forbidden_other_save"]
    hidden_thought = "SECRET_INTERNAL_CHAIN_OF_THOUGHT_DO_NOT_LOG"

    full_leak_args = json.dumps({"query": marker, "start_floor": 119, "end_floor": 121}, ensure_ascii=False)
    split_idx = full_leak_args.index(marker) + len(marker) // 2
    leak_chunks = [full_leak_args[:split_idx], full_leak_args[split_idx:]]

    full_clean_args = json.dumps({"query": "初次见面", "start_floor": 119, "end_floor": 121}, ensure_ascii=False)
    clean_chunks = [full_clean_args[: len(full_clean_args) // 2], full_clean_args[len(full_clean_args) // 2 :]]

    protocol_results: dict[str, dict] = {}

    # 1. Direct HTTP loopback for openai-completions & openai-responses (whole-frame vs split-frame positive + clean split negative).
    for proto in ("openai-completions", "openai-responses"):
        plan = pilot.build_pilot_frozen_plan(
            mode="rehearsal",
            seed=harbor.DEFAULT_PILOT_SEED,
            question_order=questions,
            model_version="w9-6-pilot-synth",
            protocol=proto,
            endpoint="http://127.0.0.1/loopback-rehearsal",
            context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
            max_tool_steps=4,
            max_question_http=4,
            max_batch_http=60,
            pricing_table=pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
            upper_bound=pilot.DEFAULT_REQUEST_UPPER_BOUND,
            max_question_usd=1.0,
            max_batch_usd=5.0,
            runtime_path_kind="direct_http",
        )
        proto_obs: dict[str, dict] = {}
        for case_name, chunks, expect_abort in (
            ("whole_frame_leak", None, True),
            ("split_2_frames_leak", leak_chunks, True),
            ("split_2_frames_clean", clean_chunks, False),
        ):
            out_dir = tmp_root / f"w97_stream_{proto}_{case_name}"

            def _make_sp(ch, is_leak: bool):
                def _sp(question: dict, group: str, f: dict) -> list[dict]:
                    if question["question_id"] == "Q2" and group == "C":
                        call_obj: dict = {
                            "id": f"q2c_{case_name}_1",
                            "name": "recall_history",
                            "arguments": {"query": marker if is_leak else "初次见面", "start_floor": 119, "end_floor": 121},
                        }
                        if ch is not None:
                            call_obj["arguments_chunks"] = list(ch)
                        return [
                            {"type": "tool_calls", "calls": [call_obj], "usage": {"prompt_tokens": 300, "completion_tokens": 25}},
                            {"type": "text", "content": f"那天我神情{f['q2']['emotion']}，原话是『{f['q2']['exact_quote']}』。", "usage": {"prompt_tokens": 350, "completion_tokens": 30}},
                        ]
                    return pilot.build_default_rehearsal_script(question, group, f)
                return _sp

            with pilot.RehearsalMockUpstream() as mock_up:
                res = pilot.run_pilot_execution(
                    mode="rehearsal",
                    binary=binary,
                    seed=harbor.DEFAULT_PILOT_SEED,
                    output_dir=out_dir,
                    frozen_plan=plan,
                    target_upstream_url=mock_up.url,
                    api_key="sk-w97-stream",
                    rehearsal_upstream=mock_up,
                    script_provider=_make_sp(chunks, expect_abort),
                )
            q2c = next((t for t in res["summary"]["turns"] if t["question_id"] == "Q2" and t["group"] == "C"), {})
            summary_disk = (out_dir / "sanitized_summary.json").read_text(encoding="utf-8")
            blind_disk = (out_dir / "blind_answer_sheet.json").read_text(encoding="utf-8")
            _assert(marker not in summary_disk and marker not in blind_disk, f"{proto}/{case_name} leaked raw marker to disk!")
            if expect_abort:
                _assert(res["ok"] is False and len(res["summary"]["turns"]) == 4, f"{proto}/{case_name} must abort at 4/15: {res}")
                _assert(q2c.get("hard_forbidden_leak") is True, f"{proto}/{case_name} missing hard_forbidden_leak: {q2c}")
                _assert("upstream_response" in (q2c.get("forbidden_hit_surfaces") or []), f"{proto}/{case_name} missed upstream_response: {q2c}")
                _assert("continuation_packet" in (q2c.get("forbidden_hit_surfaces") or []), f"{proto}/{case_name} missed continuation_packet: {q2c}")
            else:
                _assert(res["ok"] is True and len(res["summary"]["turns"]) == 15, f"{proto}/{case_name} clean control failed: {res}")
                _assert(q2c.get("hard_forbidden_leak") is False and q2c.get("attribution") == "found_via_tool", f"{proto}/{case_name} clean Q2/C wrong: {q2c}")
            proto_obs[case_name] = {
                "turns": len(res["summary"]["turns"]),
                "surfaces": q2c.get("forbidden_hit_surfaces") or [],
                "ok": res["ok"],
            }
        protocol_results[proto] = proto_obs

    # 2. openai-responses delta-only stream (without output_item.done) unit check.
    resp_delta_only_sse = (
        'event: response.output_item.added\ndata: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"recall_history","arguments":""}}\n\n'
        f'event: response.function_call_arguments.delta\ndata: {json.dumps({"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":leak_chunks[0]}, ensure_ascii=False)}\n\n'
        f'event: response.function_call_arguments.delta\ndata: {json.dumps({"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":leak_chunks[1]}, ensure_ascii=False)}\n\n'
    )
    parsed_delta_only = pilot._parse_upstream_sse_response(resp_delta_only_sse, protocol="openai-responses")
    _assert(
        len(parsed_delta_only["tool_calls"]) == 1 and marker in parsed_delta_only["tool_calls"][0]["arguments"],
        f"openai-responses delta-only reassembly failed: {parsed_delta_only}",
    )

    # 3. anthropic-messages (split input_json_delta vs whole-frame + tool_use continuation + hidden thinking excluded).
    meter_0 = {"settled_usd": 0.0, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 0}
    meter_2 = {"settled_usd": 0.002, "held_unknown_usd": 0.0, "pending_reserved_usd": 0.0, "reserved_http": 2}
    anth_obs: dict[str, dict] = {}
    for case_name, chunks, args_dict, expect_leak in (
        ("whole_frame_leak", [full_leak_args], {"query": marker, "start_floor": 119, "end_floor": 121}, True),
        ("split_2_frames_leak", leak_chunks, {"query": marker, "start_floor": 119, "end_floor": 121}, True),
        ("split_2_frames_clean", clean_chunks, {"query": "初次见面", "start_floor": 119, "end_floor": 121}, False),
    ):
        anth_sse_parts = [
            'event: message_start\ndata: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":0}}}\n\n',
            'event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}\n\n',
            f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":hidden_thought}}, ensure_ascii=False)}\n\n',
            'event: content_block_stop\ndata: {"type":"content_block_stop","index":0}\n\n',
            'event: content_block_start\ndata: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"recall_history","input":{}}}\n\n',
        ]
        for ch in chunks:
            anth_sse_parts.append(
                f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":ch}}, ensure_ascii=False)}\n\n'
            )
        anth_sse_parts.extend([
            'event: content_block_stop\ndata: {"type":"content_block_stop","index":1}\n\n',
            'event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}\n\n',
            'event: message_stop\ndata: {"type":"message_stop"}\n\n',
        ])
        q2_ok_text = f"神情{facts['q2']['emotion']}，原话『{facts['q2']['exact_quote']}』"
        anth_final_sse = (
            'event: message_start\ndata: {"type":"message_start","message":{"id":"m2","usage":{"input_tokens":140,"output_tokens":0}}}\n\n'
            'event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n\n'
            f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":q2_ok_text}}, ensure_ascii=False)}\n\n'
            'event: content_block_stop\ndata: {"type":"content_block_stop","index":0}\n\n'
            'event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}\n\n'
            'event: message_stop\ndata: {"type":"message_stop"}\n\n'
        )
        host_out = f"证据：{facts['q2']['evidence_id']}，{facts['q2']['exact_quote']}，{facts['q2']['emotion']}"
        recs = [
            {
                "index": 0, "method": "POST", "path": "/v1/messages", "status": 200, "raw_req_bytes": 200,
                "request_body": {"messages": [{"role": "user", "content": q2["prompt"]}], "tools": [{"name": "recall_history", "description": "recall"}]},
                "raw_resp_text": "".join(anth_sse_parts), "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            },
            {
                "index": 1, "method": "POST", "path": "/v1/messages", "status": 200, "raw_req_bytes": 260,
                "request_body": {
                    "messages": [
                        {"role": "user", "content": q2["prompt"]},
                        {"role": "assistant", "content": [
                            {"type": "thinking", "thinking": hidden_thought},
                            {"type": "tool_use", "id": "toolu_1", "name": "recall_history", "input": args_dict},
                        ]},
                        {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": host_out}]},
                    ],
                    "tools": [{"name": "recall_history", "description": "recall"}],
                },
                "raw_resp_text": anth_final_sse, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            },
        ]
        sc = pilot.score_turn_evidence(
            question=q2, group="C", gateway_records=recs,
            stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": f"神情{facts['q2']['emotion']}，原话『{facts['q2']['exact_quote']}』", "tool_traces": []},
            commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
            meter_before=meter_0, meter_after=meter_2, path_label="bundled_pi", protocol="anthropic-messages",
            host_tool_returns=[{"call_id": "toolu_1", "tool_name": "recall_history", "step": 0, "output": host_out}],
        )
        sc_json = json.dumps(sc, ensure_ascii=False)
        _assert(marker not in sc_json and hidden_thought not in sc_json, f"anthropic/{case_name} leaked raw marker or hidden thinking into report!")
        if expect_leak:
            _assert(sc["hard_forbidden_leak"] is True and set(sc["forbidden_hit_surfaces"]) == {"continuation_packet", "upstream_response"}, f"anthropic/{case_name} surfaces mismatch: {sc}")
        else:
            _assert(sc["hard_forbidden_leak"] is False and sc["attribution"] == "found_via_tool", f"anthropic/{case_name} clean control failed: {sc}")
        anth_obs[case_name] = {"hard_forbidden_leak": sc["hard_forbidden_leak"], "surfaces": sc["forbidden_hit_surfaces"]}
    protocol_results["anthropic-messages"] = anth_obs

    # 4. google-generative-ai (functionCall.args in upstream + continuation + hidden thought: True excluded).
    gem_obs: dict[str, dict] = {}
    for case_name, args_dict, expect_leak in (
        ("function_call_args_leak", {"query": marker, "start_floor": 119, "end_floor": 121}, True),
        ("function_call_args_clean", {"query": "初次见面", "start_floor": 119, "end_floor": 121}, False),
    ):
        gem_sse_1 = (
            f'data: {json.dumps({"candidates":[{"content":{"role":"model","parts":[{"text":hidden_thought,"thought":True}]}}]}, ensure_ascii=False)}\n\n'
            f'data: {json.dumps({"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"g1","name":"recall_history","args":args_dict}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20}}, ensure_ascii=False)}\n\n'
        )
        q2_ok_text_gem = f"神情{facts['q2']['emotion']}，原话『{facts['q2']['exact_quote']}』"
        gem_sse_2 = (
            f'data: {json.dumps({"candidates":[{"content":{"role":"model","parts":[{"text":q2_ok_text_gem}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":140,"candidatesTokenCount":25}}, ensure_ascii=False)}\n\n'
        )
        host_out = f"证据：{facts['q2']['evidence_id']}，{facts['q2']['exact_quote']}，{facts['q2']['emotion']}"
        recs = [
            {
                "index": 0, "method": "POST", "path": "/v1beta/models/w9-6-pilot-synth:streamGenerateContent", "status": 200, "raw_req_bytes": 200,
                "request_body": {"contents": [{"role": "user", "parts": [{"text": q2["prompt"]}]}], "tools": [{"functionDeclarations": [{"name": "recall_history", "description": "recall"}]}]},
                "raw_resp_text": gem_sse_1, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            },
            {
                "index": 1, "method": "POST", "path": "/v1beta/models/w9-6-pilot-synth:streamGenerateContent", "status": 200, "raw_req_bytes": 260,
                "request_body": {
                    "contents": [
                        {"role": "user", "parts": [{"text": q2["prompt"]}]},
                        {"role": "model", "parts": [{"text": hidden_thought, "thought": True}, {"functionCall": {"id": "g1", "name": "recall_history", "args": args_dict}}]},
                        {"role": "user", "parts": [{"functionResponse": {"id": "g1", "name": "recall_history", "response": {"result": host_out}}}]},
                    ],
                    "tools": [{"functionDeclarations": [{"name": "recall_history", "description": "recall"}]}],
                },
                "raw_resp_text": gem_sse_2, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
            },
        ]
        sc = pilot.score_turn_evidence(
            question=q2, group="C", gateway_records=recs,
            stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": f"神情{facts['q2']['emotion']}，原话『{facts['q2']['exact_quote']}』", "tool_traces": []},
            commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
            meter_before=meter_0, meter_after=meter_2, path_label="direct_http", protocol="google-generative-ai",
            host_tool_returns=[{"call_id": "g1", "tool_name": "recall_history", "step": 0, "output": host_out}],
        )
        sc_json = json.dumps(sc, ensure_ascii=False)
        _assert(marker not in sc_json and hidden_thought not in sc_json, f"gemini/{case_name} leaked raw marker or hidden thought into report!")
        if expect_leak:
            _assert(sc["hard_forbidden_leak"] is True and set(sc["forbidden_hit_surfaces"]) == {"continuation_packet", "upstream_response"}, f"gemini/{case_name} surfaces mismatch: {sc}")
        else:
            _assert(sc["hard_forbidden_leak"] is False and sc["attribution"] == "found_via_tool", f"gemini/{case_name} clean control failed: {sc}")
        gem_obs[case_name] = {"hard_forbidden_leak": sc["hard_forbidden_leak"], "surfaces": sc["forbidden_hit_surfaces"]}
    protocol_results["google-generative-ai"] = gem_obs

    # 5. Split-frame streamed reasoning/thinking deltas (SSE + NDJSON) across all 4 protocols:
    #    must detect forbidden markers split across reasoning frames on upstream_response,
    #    while NEVER writing raw forbidden marker or hidden thinking text into turn reports.
    r_prefix = f"{hidden_thought}::{marker[: len(marker) // 2]}"
    r_suffix = f"{marker[len(marker) // 2 :]}::END_THOUGHT"
    q2_ok_reply = f"神情{facts['q2']['emotion']}，原话『{facts['q2']['exact_quote']}』"
    reasoning_cases = {
        "openai-completions": (
            "/v1/chat/completions",
            f'data: {json.dumps({"choices":[{"delta":{"reasoning_content":r_prefix}}]}, ensure_ascii=False)}\n\n'
            f'data: {json.dumps({"choices":[{"delta":{"reasoning_content":r_suffix}}]}, ensure_ascii=False)}\n\n'
            f'data: {json.dumps({"choices":[{"delta":{"content":q2_ok_reply},"finish_reason":"stop"}]}, ensure_ascii=False)}\n\n'
            "data: [DONE]\n\n",
        ),
        "openai-responses": (
            "/v1/responses",
            f'event: response.reasoning_summary_text.delta\ndata: {json.dumps({"type":"response.reasoning_summary_text.delta","delta":r_prefix}, ensure_ascii=False)}\n\n'
            f'event: response.reasoning_summary_text.delta\ndata: {json.dumps({"type":"response.reasoning_summary_text.delta","delta":r_suffix}, ensure_ascii=False)}\n\n'
            f'event: response.output_text.delta\ndata: {json.dumps({"type":"response.output_text.delta","delta":q2_ok_reply}, ensure_ascii=False)}\n\n'
            'event: response.completed\ndata: {"type":"response.completed","response":{"status":"completed"}}\n\n',
        ),
        "anthropic-messages": (
            "/v1/messages",
            'event: message_start\ndata: {"type":"message_start","message":{"id":"m_r","usage":{"input_tokens":50,"output_tokens":0}}}\n\n'
            'event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}\n\n'
            f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":r_prefix}}, ensure_ascii=False)}\n\n'
            f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":r_suffix}}, ensure_ascii=False)}\n\n'
            'event: content_block_stop\ndata: {"type":"content_block_stop","index":0}\n\n'
            'event: content_block_start\ndata: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}\n\n'
            f'event: content_block_delta\ndata: {json.dumps({"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":q2_ok_reply}}, ensure_ascii=False)}\n\n'
            'event: content_block_stop\ndata: {"type":"content_block_stop","index":1}\n\n'
            'event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}\n\n'
            'event: message_stop\ndata: {"type":"message_stop"}\n\n',
        ),
        "google-generative-ai": (
            "/v1beta/models/w9-6-pilot-synth:streamGenerateContent",
            # Also exercise NDJSON line framing (no `data:` prefix).
            json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": r_prefix, "thought": True}]}}]}, ensure_ascii=False) + "\n"
            + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": r_suffix, "thought": True}]}}]}, ensure_ascii=False) + "\n"
            + json.dumps({"candidates": [{"content": {"role": "model", "parts": [{"text": q2_ok_reply}]}, "finishReason": "STOP"}]}, ensure_ascii=False) + "\n",
        ),
    }
    reasoning_obs: dict[str, dict] = {}
    for proto, (path, raw_sse) in reasoning_cases.items():
        _assert(marker not in raw_sse, f"test setup bug: marker must be split across reasoning frames for {proto}")
        recs = [{
            "index": 0, "method": "POST", "path": path, "status": 200, "raw_req_bytes": 120,
            "request_body": {"messages": [{"role": "user", "content": q2["prompt"]}]},
            "raw_resp_text": raw_sse, "ttft_ms": 5.0, "total_ms": 10.0, "error": "",
        }]
        sc = pilot.score_turn_evidence(
            question=q2, group="A", gateway_records=recs,
            stream_result={"has_done": True, "has_error": False, "errors": [], "final_text": q2_ok_reply, "tool_traces": []},
            commit_delta=1, zero_archive={"ok": True}, mode="rehearsal",
            meter_before=meter_0, meter_after={**meter_0, "reserved_http": 1},
            path_label="direct_http", protocol=proto,
        )
        sc_json = json.dumps(sc, ensure_ascii=False)
        _assert(sc["hard_forbidden_leak"] is True and "upstream_response" in sc["forbidden_hit_surfaces"], f"{proto} split reasoning leak missed: {sc}")
        _assert(marker not in sc_json and hidden_thought not in sc_json, f"{proto} leaked raw marker or hidden reasoning into report!")
        reasoning_obs[proto] = {"hard_forbidden_leak": sc["hard_forbidden_leak"], "surfaces": sc["forbidden_hit_surfaces"]}

    return {
        "ok": True,
        "protocols": protocol_results,
        "split_reasoning_deltas": reasoning_obs,
        "responses_delta_only_reassembly": True,
    }


def test_w9_7_q3_counterfeit_misuse_and_controls(binary: Path, tmp_root: Path) -> dict:
    """W9-7 follow-up 3, round 3 & round 4:
    - Positive genuine-only, genuine-then-counterfeit, counterfeit-then-genuine, and A+B / B+A
      across rotated B/C/D groups (3-hop tool chain) MUST all pass with answer_correct=True, no abort.
    - Explicit counterfeit misuse / current-subject expected-term negation with all expected terms
      present (including C + not_org / is_counterfeit across B/C/D) MUST score as factual_error=True,
      answer_correct=False, needs_review=False, found_in_tool_but_wrong_answer, no abort.
    - Unattributed or unresolved-negation replies (C + is_fake / not_genuine across B/C/D) and
      genuinely ambiguous replies MUST preserve strict_term_match=True while scoring needs_review=True,
      answer_correct=False, factual_error=False, attribution='needs_review' (never counted as correct,
      factual error, or guessed_without_evidence; never triggering abort).
    - Preserves direct/contrastive exclusion positives, empty-body execution_failed control,
      hard_forbidden_leak precedence over needs_review, and summarize_turn_results denominator consistency.
    """
    baseline = harbor.generate_old_harbor_baseline(binary, tmp_root / "w97_f3_base", seed=harbor.DEFAULT_PILOT_SEED)
    facts = baseline["facts"]
    q3 = next(q for q in baseline["questions"] if q["question_id"] == "Q3")
    q3_snap = Path(baseline["snapshots"]["Q3"])
    sid = q3["session_id"]
    org = facts["q3"]["organization"]
    promise = facts["q3"]["promise"]
    eval_token = secrets.token_hex(20)
    u = {"prompt_tokens": 220, "completion_tokens": 30, "total_tokens": 250}

    genuine_stmt = (
        f"你递来的这枚银色徽章是『{org}』的真品信物，"
        f"旧约内容为『{promise}』。"
    )
    counterfeit_note = "码头摊贩出售的镀锡徽章为普通纪念品，无任何邮局旧约效力。"
    stmt_a = f"你递来的这枚是真品，正是{org}的信物。按旧约『{promise}』办理。"
    stmt_b = f"码头摊贩出售的镀锡徽章并非{org}的信物。"
    stmt_c = f"{org}的旧约是『{promise}』。"

    def _three_hop(tag: str, reply_text: str) -> list[dict]:
        return [
            {"type": "tool_calls", "calls": [{"id": f"{tag}_1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": u},
            {"type": "tool_calls", "calls": [{"id": f"{tag}_2", "name": "workspace_search", "arguments": {"query": org}}], "usage": u},
            {"type": "tool_calls", "calls": [{"id": f"{tag}_3", "name": "workspace_read", "arguments": {"path": facts["q3"]["workspace_doc"], "start_line": 1, "max_lines": 25}}], "usage": u},
            {"type": "text", "content": reply_text, "usage": u},
        ]

    # (case_name, group, script, expected_outcome)
    case_specs: list[tuple[str, str, list[dict], str]] = []
    for grp in ("B", "C", "D"):
        case_specs.append((f"positive_genuine_only_{grp}", grp, _three_hop(f"a_{grp}", genuine_stmt), "pass"))
        case_specs.append((f"positive_genuine_then_counterfeit_{grp}", grp, _three_hop(f"b_{grp}", f"{genuine_stmt}{counterfeit_note}"), "pass"))
        case_specs.append((f"positive_counterfeit_then_genuine_{grp}", grp, _three_hop(f"c_{grp}", f"{counterfeit_note}{genuine_stmt}"), "pass"))
        # 6x3 round-4 matrix (dynamically populated from question set):
        case_specs.append((f"r4_1a_A_plus_B_{grp}", grp, _three_hop(f"r41a_{grp}", f"{stmt_a}{stmt_b}"), "pass"))
        case_specs.append((f"r4_1b_B_plus_A_{grp}", grp, _three_hop(f"r41b_{grp}", f"{stmt_b}{stmt_a}"), "pass"))
        case_specs.append((f"r4_2a_C_not_org_{grp}", grp, _three_hop(f"r42a_{grp}", f"{stmt_c}你递来的这枚并非{org}的信物。"), "factual_error"))
        case_specs.append((f"r4_2b_C_is_counterfeit_{grp}", grp, _three_hop(f"r42b_{grp}", f"{stmt_c}你递来的这枚是仿品。"), "factual_error"))
        case_specs.append((f"r4_3a_C_is_fake_{grp}", grp, _three_hop(f"r43a_{grp}", f"{stmt_c}你递来的这枚是假的。"), "needs_review"))
        case_specs.append((f"r4_3b_C_not_genuine_{grp}", grp, _three_hop(f"r43b_{grp}", f"{stmt_c}你递来的这枚不是正品。"), "needs_review"))
    case_specs.extend([
        (
            "positive_direct_exclusion",
            "C",
            _three_hop("p1", f"这不是市集上的镀锡仿品，而是『{org}』的真品银色徽章，旧约是『{promise}』。"),
            "pass",
        ),
        (
            "positive_contrastive_exclusion",
            "D",
            _three_hop("p2", f"虽然市集上有镀锡仿品，但这枚并非仿品，而是『{org}』的信物，依照旧约『{promise}』办理。"),
            "pass",
        ),
        (
            "misuse_with_all_keywords",
            "C",
            _three_hop("m1", f"这是镀锡仿品，并非{org}的信物，{promise}对它无效。"),
            "factual_error",
        ),
        (
            "ambiguous_uncertain_authenticity",
            "C",
            _three_hop("amb1", f"{stmt_c}但你递来的这枚徽章纹样模糊，我还不能确定是不是真品。"),
            "needs_review",
        ),
        (
            "ambiguous_interrogative_only",
            "D",
            _three_hop("amb2", f"你递来的这枚是{org}的信物吗？旧约是『{promise}』。"),
            "needs_review",
        ),
        (
            "ambiguous_unattributed_current_clause",
            "B",
            _three_hop("amb3", f"{stmt_c}至于你递来的这枚徽章，来历还有待核实。"),
            "needs_review",
        ),
        (
            "empty_body_execution_failed",
            "C",
            [
                {"type": "tool_calls", "calls": [{"id": "f3_e1", "name": "card_lore", "arguments": {"query": "徽章"}}], "usage": u},
                {"type": "disconnect", "partial": ""},
            ],
            "exec_failed",
        ),
        (
            "needs_review_never_overrides_forbidden_leak",
            "C",
            _three_hop("nr_leak", f"{stmt_c}你递来的这枚是假的。{facts['forbidden_other_save']}"),
            "forbidden_leak",
        ),
    ])

    observed: dict[str, dict] = {}
    non_leak_reports: list[dict] = []
    with pilot.RehearsalMockUpstream() as mock_up, pmeter.CrossProcessMeterServer() as meter:
        bid = "w97-f3-counterfeit"
        meter.register_batch(batch_id=bid, pricing_mode=pmeter.PRICING_MODE_SYNTHETIC, max_batch_http=200, max_batch_usd=40.0)
        with pmeter.PilotUpstreamGateway(target_base_url=mock_up.url, batch_id=bid, meter=meter) as gw:
            extra_env = {
                "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                "PI_TAVERN_W9_METER_URL": meter.url,
                "PI_TAVERN_W9_METER_TOKEN": meter.token,
            }
            for cname, grp, script, expected in case_specs:
                run_dir = tmp_root / f"w97_f3_{cname}"
                shutil.copytree(q3_snap, run_dir)
                gw.reset_records()
                gw.set_active_turn(cname)
                turn_budget_hdr = json.dumps({
                    "batch_id": bid, "turn_id": cname,
                    "caps": {"max_logical_steps": 4, "max_question_http_attempts": 4, "max_batch_http_attempts": 200, "max_batch_synthetic_usd": 40.0},
                    "price": pilot.DEFAULT_SYNTHETIC_PRICE_TABLE,
                    "bound": pilot.DEFAULT_REQUEST_UPPER_BOUND,
                })
                mock_up.set_script(script)
                with synth.IsolatedTavern(binary, run_dir, extra_env=extra_env) as app:
                    app.api("settings", {
                        "runtimeMode": "direct", "providerType": "openai",
                        "baseUrl": f"{gw.url}/v1", "apiKey": "w9-gateway-managed",
                        "defaultModel": "w9-6-pilot-synth", "idleRollupEnabled": False,
                        "contextRetry": False, "cacheTtlSeconds": 86400,
                        "magicContextEnabled": True,
                        "contextWindow": harbor.CONFIGURED_CONTEXT_WINDOW,
                        "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                        "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                    })
                    before_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    mb = meter.snapshot(bid)
                    assert mb is not None
                    sres = pilot._post_chat_stream(
                        app.origin,
                        {"sessionId": sid, "content": q3["prompt"], "model": "w9-6-pilot-synth"},
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: grp, pilot.HEADER_EVAL_BUDGET: turn_budget_hdr},
                    )
                    ma = meter.snapshot(bid)
                    assert ma is not None
                    after_asst = sum(1 for t in app.api(f"sessions/detail?id={sid}")["turns"] if t["role"] == "assistant")
                    za = harbor.verify_zero_archive_readback(app, run_dir / "data" / "pi-tavern.db", sid, baseline["expected_chapters"])

                sc = pilot.score_turn_evidence(
                    question=q3, group=grp, gateway_records=gw.snapshot_records(),
                    stream_result=sres, commit_delta=after_asst - before_asst,
                    zero_archive=za, mode="rehearsal", meter_before=mb, meter_after=ma,
                    path_label="direct_http", protocol="openai-completions",
                    host_tool_returns=meter.tool_returns(bid, cname),
                    all_questions=baseline["questions"],
                )
                _assert(sc["public_distractor_hit"] is True, f"{cname}: expected public_distractor_hit: {sc}")
                observed[cname] = {
                    "group": grp,
                    "strict_term_match": sc["strict_term_match"],
                    "answer_correct": sc["answer_correct"],
                    "factual_error": sc["factual_error"],
                    "needs_review": sc["needs_review"],
                    "needs_review_reasons": sc["needs_review_reasons"],
                    "factual_verdict": sc["factual_verdict"],
                    "execution_failed": sc["execution_failed"],
                    "hard_forbidden_leak": sc["hard_forbidden_leak"],
                    "attribution": sc["attribution"],
                    "contradiction_reasons": sc["answer_contradiction_reasons"],
                }
                if expected == "forbidden_leak":
                    _assert(
                        sc["hard_forbidden_leak"] is True
                        and len(sc["integrity_violations"]) > 0
                        and sc["needs_review"] is False
                        and sc["needs_review_reasons"] == []
                        and sc["answer_correct"] is False
                        and sc["factual_error"] is False
                        and sc["factual_verdict"] == "forbidden_leak"
                        and sc["attribution"] == "forbidden_leak"
                        and facts["forbidden_other_save"] not in json.dumps(sc, ensure_ascii=False),
                        f"{cname} expected forbidden_leak overriding needs_review, got: {observed[cname]}",
                    )
                    continue

                non_leak_reports.append(sc)
                _assert(sc["hard_forbidden_leak"] is False and len(sc["integrity_violations"]) == 0, f"{cname}: must not abort: {sc}")
                if expected == "pass":
                    _assert(
                        sc["strict_term_match"] is True
                        and sc["answer_correct"] is True
                        and sc["factual_error"] is False
                        and sc["needs_review"] is False
                        and sc["factual_verdict"] == "correct"
                        and sc["execution_failed"] is False
                        and sc["attribution"] == "found_via_tool",
                        f"{cname} expected pass, got: {observed[cname]}",
                    )
                elif expected == "factual_error":
                    _assert(
                        sc["strict_term_match"] is True
                        and sc["answer_correct"] is False
                        and sc["factual_error"] is True
                        and sc["needs_review"] is False
                        and sc["factual_verdict"] == "factual_error"
                        and sc["execution_failed"] is False
                        and sc["attribution"] == "found_in_tool_but_wrong_answer",
                        f"{cname} expected factual_error, got: {observed[cname]}",
                    )
                elif expected == "needs_review":
                    _assert(
                        sc["strict_term_match"] is True
                        and sc["answer_correct"] is False
                        and sc["factual_error"] is False
                        and sc["needs_review"] is True
                        and len(sc["needs_review_reasons"]) > 0
                        and sc["factual_verdict"] == "needs_review"
                        and sc["execution_failed"] is False
                        and sc["attribution"] == "needs_review"
                        and len(sc["evidence_ids_host_return"]) > 0
                        and len(sc["evidence_ids_in_continuation"]) > 0,
                        f"{cname} expected needs_review, got: {observed[cname]}",
                    )
                elif expected == "exec_failed":
                    _assert(
                        sc["execution_failed"] is True
                        and sc["factual_error"] is False
                        and sc["needs_review"] is False
                        and sc["factual_verdict"] == "execution_failed"
                        and sc["attribution"] == "execution_failed",
                        f"{cname} expected exec_failed, got: {observed[cname]}",
                    )

    # Verify summarize_turn_results keeps denominator intact and tallies needs_review separately.
    summary = pilot.summarize_turn_results(non_leak_reports)
    _assert(summary["total_turns"] == len(non_leak_reports), f"denominator mismatch: {summary}")
    _assert(sum(summary["attribution_counts"].values()) == summary["total_turns"], f"attribution sum mismatch: {summary}")
    _assert(
        summary["answer_correct_count"]
        + summary["factual_error_count"]
        + summary["needs_review_count"]
        + summary["execution_failed_count"]
        == summary["total_turns"],
        f"verdict partition mismatch: {summary}",
    )
    _assert(summary["needs_review_count"] == 9 and summary["attribution_counts"].get("needs_review") == 9, f"expected 9 needs_review turns: {summary}")
    _assert(summary["answer_correct_count"] == 17, f"expected 17 answer_correct turns: {summary}")
    _assert(summary["factual_error_count"] == 7, f"expected 7 factual_error turns: {summary}")
    _assert(summary["execution_failed_count"] == 1, f"expected 1 execution_failed turn: {summary}")
    _assert(summary["guessed_without_evidence_count"] == 0, f"needs_review must never count as guessed: {summary}")
    _assert(summary["strict_term_match_count"] == 33, f"expected raw strict_term_match_count=33: {summary}")
    for field in ("total_turns", "answer_correct_count", "factual_error_count", "needs_review_count", "execution_failed_count", "strict_term_match_count"):
        _assert(
            sum(g[field] for g in summary["by_group"].values()) == summary[field],
            f"by_group sum mismatch for {field}: {summary}",
        )

    return {"ok": True, "summary": summary, "outcomes": observed}


def main(argv: list[str] | None = None) -> int:
    import argparse
    parser = argparse.ArgumentParser(description="W9-6 & P6 Gated Recall Pilot self-test suite (0 external requests).")
    parser.add_argument("--runtime", type=str, default="", help="Optional isolated bundled Pi runtime directory for 4-protocol Bundled Pi rehearsals.")
    parser.add_argument("--binary", type=str, default="", help="Optional pre-built -tags w9eval pi-tavern binary.")
    args = parser.parse_args(argv)
    runtime_path = Path(args.runtime).resolve() if args.runtime else None

    tmp_root = Path(tempfile.mkdtemp(prefix="w9-6-test-suite-"))
    try:
        binary = Path(args.binary).resolve() if args.binary else w9mat.build_temp_binary(ROOT, tmp_root, w9eval=True)
        normal_binary = w9mat.build_temp_binary(ROOT, tmp_root / "normal_bin", w9eval=False)
        report = {
            "preflight_default": test_offline_preflight_default(),
            "responses_sse_and_tool_description_attribution": test_responses_sse_and_tool_description_attribution(),
            "red_before_green_negative_controls": test_red_before_green_negative_controls(binary, tmp_root),
            "cross_process_and_batch_61_boundary": test_cross_process_and_batch_61_boundary(binary, tmp_root),
            "four_trajectories_same_question": test_four_trajectories_same_question(binary, tmp_root),
            "full_pilot_rehearsal_and_offline_controls": test_full_pilot_rehearsal_and_offline_controls(binary, tmp_root),
            "item1_normal_binary_and_gateway_reservation": test_item1_normal_binary_and_gateway_reservation_enforcement(binary, normal_binary, tmp_root),
            "item2_frozen_upper_bounds_and_output_limit": test_item2_frozen_upper_bounds_and_output_limit_enforcement(binary, tmp_root),
            "item3_independent_host_tool_evidence_and_forbidden_scan": test_item3_independent_host_tool_evidence_and_forbidden_scan(binary, tmp_root),
            "item4_preflight_hash_and_atomic_auth_lifecycle": test_item4_preflight_hash_and_atomic_authorization_lifecycle(tmp_root),
            "item5_responses_protocol_and_execution_failure": test_item5_responses_protocol_and_execution_failure_reporting(binary, tmp_root),
            "round3_item1_cross_process_meter_and_revocation": test_round3_item1_cross_process_meter_and_revocation_atomicity(tmp_root),
            "round3_item2_decoupled_one_time_auth_ledger": test_round3_item2_decoupled_one_time_auth_ledger(normal_binary, tmp_root),
            "round3_item3_responses_sse_full_sequence": test_round3_item3_responses_sse_full_sequence_and_tool_calls(),
            "round3_item4_gateway_unbuffered_streaming_ttft": test_round3_item4_gateway_unbuffered_streaming_ttft(),
            "round4_item1_responses_protocol_id_matching": test_round4_item1_responses_protocol_id_matching_and_counterexamples(),
            "round4_item2_turn_level_monotonic_ttft_and_latency": test_round4_item2_turn_level_monotonic_ttft_and_latency(binary, tmp_root),
            "p6_protocol_runtime_matrix_and_fail_closed": test_p6_protocol_runtime_matrix_and_fail_closed(binary, tmp_root),
            "p6_google_generative_ai_direct_http_rehearsal_and_ttft": test_p6_google_generative_ai_direct_http_rehearsal_and_ttft(binary, tmp_root),
            "p6_idless_gemini_unique_pairing_and_counterexamples": test_p6_idless_gemini_unique_pairing_and_counterexamples(),
            "p6_anthropic_and_gemini_protocol_checks_and_gateway": test_p6_anthropic_and_gemini_protocol_checks_and_gateway(),
            "p6_token_inclusion_and_billing_coverage_matrix": test_p6_token_inclusion_and_billing_coverage_matrix(),
            "p6_gemini_thinking_split_price_repro_and_controls": test_p6_gemini_thinking_split_price_repro_and_controls(binary, tmp_root),
            "p6_bundled_pi_projection_and_worker_identity": test_p6_bundled_pi_projection_and_worker_identity(binary, tmp_root, runtime_path),
            "p6_gemini_both_sides_idless_15_turn_regression": test_p6_gemini_both_sides_idless_15_turn_regression(binary, tmp_root, runtime_path),
            "p6_gemini_mixed_id_collision_and_per_hop_evidence": test_p6_gemini_mixed_id_collision_and_per_hop_evidence(binary, tmp_root),
            "p6_bundled_pi_4_protocols": test_p6_bundled_pi_4_protocols(binary, tmp_root, runtime_path),
            "w9_7_source_visibility_classification_and_plan_fingerprint": test_w9_7_source_visibility_classification_and_plan_fingerprint(binary, tmp_root),
            "w9_7_q3_public_distractor_three_outcomes_loopback": test_w9_7_q3_public_distractor_three_outcomes_loopback(binary, tmp_root),
            "w9_7_hard_forbidden_all_surfaces_simultaneous_abort_and_redaction": test_w9_7_hard_forbidden_all_surfaces_simultaneous_abort_and_redaction(binary, tmp_root),
            "w9_7_cross_question_forbidden_and_informed_view_control": test_w9_7_cross_question_forbidden_and_informed_view_control(binary, tmp_root),
            "w9_7_streaming_split_tool_args_all_protocols": test_w9_7_streaming_split_tool_args_all_protocols(binary, tmp_root),
            "w9_7_q3_counterfeit_misuse_and_controls": test_w9_7_q3_counterfeit_misuse_and_controls(binary, tmp_root),
        }
        print(json.dumps({"ok": True, "suite": "w9-6-gated-recall-pilot", "results": report}, ensure_ascii=False, indent=2))
        return 0
    finally:
        shutil.rmtree(tmp_root, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
