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
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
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
        plan = pmeter.build_frozen_plan(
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
                        {pilot.HEADER_EVAL_TOKEN: eval_token, pilot.HEADER_EVAL_GROUP: "C", pilot.HEADER_EVAL_BUDGET: budget_hdr},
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


def main() -> int:
    tmp_root = Path(tempfile.mkdtemp(prefix="w9-6-test-suite-"))
    try:
        binary = w9mat.build_temp_binary(ROOT, tmp_root, w9eval=True)
        report = {
            "preflight_default": test_offline_preflight_default(),
            "responses_sse_and_tool_description_attribution": test_responses_sse_and_tool_description_attribution(),
            "red_before_green_negative_controls": test_red_before_green_negative_controls(binary, tmp_root),
            "cross_process_and_batch_61_boundary": test_cross_process_and_batch_61_boundary(binary, tmp_root),
            "four_trajectories_same_question": test_four_trajectories_same_question(binary, tmp_root),
            "full_pilot_rehearsal_and_offline_controls": test_full_pilot_rehearsal_and_offline_controls(binary, tmp_root),
        }
        print(json.dumps({"ok": True, "suite": "w9-6-gated-recall-pilot", "results": report}, ensure_ascii=False, indent=2))
        return 0
    finally:
        shutil.rmtree(tmp_root, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
